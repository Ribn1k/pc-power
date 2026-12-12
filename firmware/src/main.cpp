#include <Arduino.h>

/*
  PC Power — удалённое включение ПК через сайт (pc.ribnik.net) и HTTP API.
  Версия прошивки одна для всех устройств: никаких ключей при прошивке
  вшивать не нужно, каждое устройство регистрируется на сервере само.

  Первый запуск:
    1. Покупатель на сайте нажимает «Добавить» и получает 6-значный код.
    2. ESP32 поднимает точку доступа "PCPower-XXXXXX".
    3. Покупатель выбирает домашний Wi-Fi и вводит код.
    4. ESP32 отправляет код на сервер (HTTPS), получает свои логин/пароль MQTT
       и сохраняет их во флеш. Устройство привязано к аккаунту.

  Обновление по воздуху (OTA):
    - раз в сутки и по команде OTA устройство читает
      <SERVER_URL>/fw/<чип>/manifest.json (адрес задаётся в разделе "Сервер");
    - если там версия новее, скачивает прошивку, сверяет MD5 и перезагружается;
    - новая прошивка должна подключиться к серверу за 5 минут и 3 перезагрузки,
      иначе устройство само откатывается на предыдущую версию.

  Кнопка BOOT:
    - короткое нажатие (1–4 с) — портал смены Wi-Fi, привязка к аккаунту сохраняется;
    - удержание 5 с — полный сброс: стираются Wi-Fi и привязка.
  Если роутер недоступен, портал сам не открывается: устройство повторяет
  подключение каждые 20 с, пока сеть не появится.

  Сборка: VS Code + расширение pioarduino, все настройки в platformio.ini
  (плата, схема разделов, версии ядра и библиотек).

  Схема (ESP32 / ESP32-C3):
         GPIO23 / GPIO4 -> R1 2.2k -> база 2N5551 (NPN), R5 10k база-GND
         GPIO14 / GPIO1 <- делитель от +5 В ПК или PLED+ (C3: 10k/20k)
         GPIO2  / GPIO8 -> светодиод (на C3 SuperMini — встроенный)
*/

#include <WiFi.h>
#include <WiFiClientSecure.h>
#include <HTTPClient.h>
#include <Preferences.h>
#include <PubSubClient.h>
#include <WiFiManager.h>
#include <ArduinoJson.h>
#include <Ticker.h>
#include <Update.h>
#include <esp_ota_ops.h>
#include <esp_random.h>
#include <esp_wifi.h>

// Встроенный набор корней (useBuiltinCACertBundle) есть в ядре arduino-esp32
// 3.3.12 и новее. На более старых ядрах, включая 2.x и текущий pioarduino,
// используются два корня Let's Encrypt, вшитые ниже.
#include <esp_arduino_version.h>
#if defined(ESP_ARDUINO_VERSION_VAL)
#if ESP_ARDUINO_VERSION >= ESP_ARDUINO_VERSION_VAL(3, 3, 12)
#define USE_BUILTIN_CA_BUNDLE 1
#endif
#endif

// Версию повышать при каждом выпуске. Сервер читает её прямо из .bin по метке FW_TAG.
#define FW_VERSION "2.4.0"
const char FW_TAG[] = "PCPWR_FW=" FW_VERSION ";";

// ================= Сервер =================
// Адрес и порты сервера меняются только здесь.
// HTTPS_PORT — регистрация и обновления (nginx перед сервером PC Power).
// MQTT_PORT — брокер Mosquitto (TLS).
// После начала продаж эти значения не меняйте: они зашиты в проданные устройства.
#define SERVER_HOST "pc.ribnik.net"
#define HTTPS_PORT  "443"
#define MQTT_PORT   8883

#define SERVER_URL "https://" SERVER_HOST ":" HTTPS_PORT
static const char*    PROVISION_URL     = SERVER_URL "/api/provision";
// CONFIG_IDF_TARGET — тип чипа ("esp32", "esp32c3", ...): у каждого своя прошивка
#define CHIP_NAME CONFIG_IDF_TARGET
static const char*    OTA_MANIFEST_URL  = SERVER_URL "/fw/" CHIP_NAME "/manifest.json";
static const char*    DEFAULT_MQTT_HOST = SERVER_HOST;
static const uint16_t DEFAULT_MQTT_PORT = MQTT_PORT;
static const char*    TOPIC_ROOT        = "pcpower";
static const char*    SITE_URL          = "https://" SERVER_HOST;

// ================= Пины =================
// Задаются для каждой платы в platformio.ini (build_flags -DPWR_PIN=...).
// Ниже значения по умолчанию.
#if defined(CONFIG_IDF_TARGET_ESP32C3)
// ESP32-C3 (SuperMini, DevKitM): GPIO2/8/9 — strapping, на них ничего не вешаем,
// кроме встроенного светодиода (GPIO8) и кнопки BOOT (GPIO9)
#ifndef PWR_PIN
#define PWR_PIN 4          // NPN: HIGH = "нажать" кнопку питания
#endif
#ifndef STATUS_PIN
#define STATUS_PIN 1       // HIGH = ПК включён (PLED+ через делитель 10k/20k)
#endif
#ifndef LED_PIN
#define LED_PIN 8          // встроенный светодиод SuperMini
#endif
#ifndef LED_ACTIVE_LOW
#define LED_ACTIVE_LOW 1   // на SuperMini светодиод горит при LOW
#endif
#ifndef BUTTON_PIN
#define BUTTON_PIN 9       // кнопка BOOT
#endif
#else
// ESP32 (WROOM, DevKit)
#ifndef PWR_PIN
#define PWR_PIN 23
#endif
#ifndef STATUS_PIN
#define STATUS_PIN 14
#endif
#ifndef LED_PIN
#define LED_PIN 2
#endif
#ifndef LED_ACTIVE_LOW
#define LED_ACTIVE_LOW 0
#endif
#ifndef BUTTON_PIN
#define BUTTON_PIN 0
#endif
#endif

// ================= Тайминги =================
static const uint32_t PRESS_MS           = 700;    // обычное нажатие
static const uint32_t FORCE_OFF_MS       = 6000;   // принудительное выключение
static const uint32_t RESET_HOLD_MS      = 5000;
static const uint32_t PORTAL_TIMEOUT_S   = 600;
static const uint32_t MQTT_RETRY_MS      = 5000;
static const uint32_t STATUS_DEBOUNCE    = 300;
static const uint32_t OFFLINE_REBOOT_MS  = 15UL * 60UL * 1000UL;   // без сервера дольше — перезагрузка
static const uint32_t WIFI_RETRY_MS      = 60UL * 1000UL;           // нет Wi-Fi дольше — переподключаемся сами
static const uint32_t WIFI_BOOT_WAIT_MS  = 30UL * 1000UL;           // сколько ждать Wi-Fi при запуске
static const uint32_t WIFI_PORTAL_S      = 180;                     // портал смены Wi-Fi (короткое нажатие BOOT)
static const int      AUTH_FAIL_LIMIT    = 5;      // столько отказов логина подряд = устройство удалено на сервере

static const uint32_t OTA_FIRST_CHECK_MS = 2UL * 60UL * 1000UL;        // первая проверка через 2 мин после старта
static const uint32_t OTA_INTERVAL_MS    = 24UL * 60UL * 60UL * 1000UL; // потом раз в сутки
static const uint32_t OTA_CONFIRM_MS     = 5UL * 60UL * 1000UL;        // новая прошивка должна выйти на связь за 5 мин
static const uint8_t  OTA_MAX_BOOTS      = 3;                          // ...и не больше чем за 3 перезагрузки

// Проверка сервера. Сервер использует сертификат Let's Encrypt на SERVER_HOST.
#if defined(USE_BUILTIN_CA_BUNDLE)
// Набор корневых сертификатов из ядра ESP32 (те же центры, что в браузерах)
void secureClient(WiFiClientSecure& c) {
  c.useBuiltinCACertBundle();
}
#else
// Публичные корни Let's Encrypt: ISRG Root X1 (RSA, до 2035) и X2 (ECDSA, до 2040).
// Новые корни Let's Encrypt (YR/YE) подписаны ими, поэтому цепочки сходятся сюда.
static const char* LE_ROOTS = R"EOF(
-----BEGIN CERTIFICATE-----
MIIFazCCA1OgAwIBAgIRAIIQz7DSQONZRGPgu2OCiwAwDQYJKoZIhvcNAQELBQAw
TzELMAkGA1UEBhMCVVMxKTAnBgNVBAoTIEludGVybmV0IFNlY3VyaXR5IFJlc2Vh
cmNoIEdyb3VwMRUwEwYDVQQDEwxJU1JHIFJvb3QgWDEwHhcNMTUwNjA0MTEwNDM4
WhcNMzUwNjA0MTEwNDM4WjBPMQswCQYDVQQGEwJVUzEpMCcGA1UEChMgSW50ZXJu
ZXQgU2VjdXJpdHkgUmVzZWFyY2ggR3JvdXAxFTATBgNVBAMTDElTUkcgUm9vdCBY
MTCCAiIwDQYJKoZIhvcNAQEBBQADggIPADCCAgoCggIBAK3oJHP0FDfzm54rVygc
h77ct984kIxuPOZXoHj3dcKi/vVqbvYATyjb3miGbESTtrFj/RQSa78f0uoxmyF+
0TM8ukj13Xnfs7j/EvEhmkvBioZxaUpmZmyPfjxwv60pIgbz5MDmgK7iS4+3mX6U
A5/TR5d8mUgjU+g4rk8Kb4Mu0UlXjIB0ttov0DiNewNwIRt18jA8+o+u3dpjq+sW
T8KOEUt+zwvo/7V3LvSye0rgTBIlDHCNAymg4VMk7BPZ7hm/ELNKjD+Jo2FR3qyH
B5T0Y3HsLuJvW5iB4YlcNHlsdu87kGJ55tukmi8mxdAQ4Q7e2RCOFvu396j3x+UC
B5iPNgiV5+I3lg02dZ77DnKxHZu8A/lJBdiB3QW0KtZB6awBdpUKD9jf1b0SHzUv
KBds0pjBqAlkd25HN7rOrFleaJ1/ctaJxQZBKT5ZPt0m9STJEadao0xAH0ahmbWn
OlFuhjuefXKnEgV4We0+UXgVCwOPjdAvBbI+e0ocS3MFEvzG6uBQE3xDk3SzynTn
jh8BCNAw1FtxNrQHusEwMFxIt4I7mKZ9YIqioymCzLq9gwQbooMDQaHWBfEbwrbw
qHyGO0aoSCqI3Haadr8faqU9GY/rOPNk3sgrDQoo//fb4hVC1CLQJ13hef4Y53CI
rU7m2Ys6xt0nUW7/vGT1M0NPAgMBAAGjQjBAMA4GA1UdDwEB/wQEAwIBBjAPBgNV
HRMBAf8EBTADAQH/MB0GA1UdDgQWBBR5tFnme7bl5AFzgAiIyBpY9umbbjANBgkq
hkiG9w0BAQsFAAOCAgEAVR9YqbyyqFDQDLHYGmkgJykIrGF1XIpu+ILlaS/V9lZL
ubhzEFnTIZd+50xx+7LSYK05qAvqFyFWhfFQDlnrzuBZ6brJFe+GnY+EgPbk6ZGQ
3BebYhtF8GaV0nxvwuo77x/Py9auJ/GpsMiu/X1+mvoiBOv/2X/qkSsisRcOj/KK
NFtY2PwByVS5uCbMiogziUwthDyC3+6WVwW6LLv3xLfHTjuCvjHIInNzktHCgKQ5
ORAzI4JMPJ+GslWYHb4phowim57iaztXOoJwTdwJx4nLCgdNbOhdjsnvzqvHu7Ur
TkXWStAmzOVyyghqpZXjFaH3pO3JLF+l+/+sKAIuvtd7u+Nxe5AW0wdeRlN8NwdC
jNPElpzVmbUq4JUagEiuTDkHzsxHpFKVK7q4+63SM1N95R1NbdWhscdCb+ZAJzVc
oyi3B43njTOQ5yOf+1CceWxG1bQVs5ZufpsMljq4Ui0/1lvh+wjChP4kqKOJ2qxq
4RgqsahDYVvTH9w7jXbyLeiNdd8XM2w9U/t7y0Ff/9yi0GE44Za4rF2LN9d11TPA
mRGunUHBcnWEvgJBQl9nJEiU0Zsnvgc/ubhPgXRR4Xq37Z0j4r7g1SgEEzwxA57d
emyPxgcYxn/eR44/KJ4EBs+lVDR3veyJm+kXQ99b21/+jh5Xos1AnX5iItreGCc=
-----END CERTIFICATE-----
-----BEGIN CERTIFICATE-----
MIICGzCCAaGgAwIBAgIQQdKd0XLq7qeAwSxs6S+HUjAKBggqhkjOPQQDAzBPMQsw
CQYDVQQGEwJVUzEpMCcGA1UEChMgSW50ZXJuZXQgU2VjdXJpdHkgUmVzZWFyY2gg
R3JvdXAxFTATBgNVBAMTDElTUkcgUm9vdCBYMjAeFw0yMDA5MDQwMDAwMDBaFw00
MDA5MTcxNjAwMDBaME8xCzAJBgNVBAYTAlVTMSkwJwYDVQQKEyBJbnRlcm5ldCBT
ZWN1cml0eSBSZXNlYXJjaCBHcm91cDEVMBMGA1UEAxMMSVNSRyBSb290IFgyMHYw
EAYHKoZIzj0CAQYFK4EEACIDYgAEzZvVn4CDCuwJSvMWSj5cz3es3mcFDR0HttwW
+1qLFNvicWDEukWVEYmO6gbf9yoWHKS5xcUy4APgHoIYOIvXRdgKam7mAHf7AlF9
ItgKbppbd9/w+kHsOdx1ymgHDB/qo0IwQDAOBgNVHQ8BAf8EBAMCAQYwDwYDVR0T
AQH/BAUwAwEB/zAdBgNVHQ4EFgQUfEKWrt5LSDv6kviejM9ti6lyN5UwCgYIKoZI
zj0EAwMDaAAwZQIwe3lORlCEwkSHRhtFcP9Ymd70/aTSVaYgLXTWNLxBo1BfASdW
tL4ndQavEi51mI38AjEAi/V3bNTIZargCyzuFJ0nN6T5U6VR5CmD1/iQMVtCnwr1
/q4AaOeMSQ+2b1tbFfLn
-----END CERTIFICATE-----
)EOF";

void secureClient(WiFiClientSecure& c) {
  c.setCACert(LE_ROOTS);
}
#endif

// ================= Состояние =================
Preferences      prefs;
WiFiClientSecure mqttTls;
PubSubClient     mqtt(mqttTls);
Ticker           ledTicker;
Ticker           pulseTicker;

String   deviceId;     // pc-xxxxxxxxxxxx (из MAC)
String   deviceKey;    // секрет устройства, генерируется один раз и не стирается сбросом
String   mqttHost, mqttUser, mqttPass;
uint16_t mqttPort = DEFAULT_MQTT_PORT;
String   tCmd, tState, tOnline, tInfo;

bool          pcOn          = false;
bool          rawPcOn       = false;
uint32_t      rawChangedAt  = 0;
volatile bool pulseActive   = false;
uint32_t      ledFlashUntil = 0;
int           authFailures  = 0;

bool     otaPending   = false;  // работаем на новой прошивке, которая ещё не подтверждена
bool     otaRequested = false;  // пришла команда OTA
bool     otaChecked   = false;  // первая плановая проверка уже была
uint32_t lastOtaCheck = 0;
String   otaStatus;             // итог последнего обновления, уходит в топик info

enum ProvResult { PROV_OK, PROV_REJECTED, PROV_NETWORK };

// ================= Светодиод =================
// быстрое мигание — режим настройки, медленное — нет связи,
// очень быстрое — идёт обновление, не горит — всё в порядке
volatile bool ledLevel = false;
// Яркость светодиода в процентах: -DLED_BRIGHTNESS=15 в platformio.ini.
// 100 — обычный digitalWrite, меньше — ШИМ (с поправкой на восприятие глаза).
#ifndef LED_BRIGHTNESS
#define LED_BRIGHTNESS 100
#endif
#if LED_BRIGHTNESS < 100
static const uint8_t LED_DUTY = (uint8_t)max(1, (int)(255L * LED_BRIGHTNESS * LED_BRIGHTNESS / 10000L));
void ledWrite(bool on) {
  uint8_t d = on ? LED_DUTY : 0;
  analogWrite(LED_PIN, LED_ACTIVE_LOW ? 255 - d : d);
}
#else
void ledWrite(bool on) { digitalWrite(LED_PIN, (on ^ LED_ACTIVE_LOW) ? HIGH : LOW); }
#endif
void ledToggle() { ledLevel = !ledLevel; ledWrite(ledLevel); }
void ledBlink(float periodS) { ledTicker.detach(); ledTicker.attach(periodS, ledToggle); }
void ledOff() { ledTicker.detach(); ledLevel = false; ledWrite(false); }

void ledFlash() {
  if (ledTicker.active()) return;
  ledWrite(true);
  ledFlashUntil = millis() + 80;
}

void handleLedFlash() {
  if (ledFlashUntil && (int32_t)(millis() - ledFlashUntil) >= 0) {
    ledFlashUntil = 0;
    if (!ledTicker.active()) ledWrite(false);
  }
}

// Многие платы ESP32-C3 SuperMini не могут подключиться к роутеру на полной
// мощности передатчика (ошибка Wi-Fi reason 2): антенна слишком близко к чипу.
// Включается флагом -DWIFI_TX_POWER_FIX в platformio.ini.
// Мощность можно задать точно: -DWIFI_TX_POWER=WIFI_POWER_11dBm (8_5, 11, 13, 15,
// 17, 19_5 dBm). Меньше мощность — стабильнее у плохих плат, но меньше дальность.
void applyTxPower() {
#if defined(WIFI_TX_POWER)
  WiFi.setTxPower(WIFI_TX_POWER);
#elif defined(WIFI_TX_POWER_FIX)
  WiFi.setTxPower(WIFI_POWER_8_5dBm);
#endif
}

// Страна для Wi-Fi — только если задана флагом -DWIFI_COUNTRY=\"RU\".
// По умолчанию не трогаем: настройки ядра по умолчанию подключаются к роутерам
// надёжнее всего (проверено на Netcraze).
void applyWifiRegion() {
#if defined(WIFI_COUNTRY) && defined(ESP_ARDUINO_VERSION_MAJOR) && ESP_ARDUINO_VERSION_MAJOR >= 3
  esp_wifi_set_country_code(WIFI_COUNTRY, true);
#endif
  applyTxPower();
}

// ================= Идентификатор и ключи =================
void loadIdentity() {
  char buf[20];
  snprintf(buf, sizeof(buf), "pc-%012llx", (unsigned long long)ESP.getEfuseMac());
  deviceId = buf;

  prefs.begin("dev", false);
  deviceKey = prefs.getString("key", "");
  if (deviceKey.length() != 32) {
    uint8_t raw[16];
    esp_fill_random(raw, sizeof(raw));
    char hex[33];
    for (int i = 0; i < 16; i++) sprintf(hex + i * 2, "%02x", raw[i]);
    deviceKey = hex;
    prefs.putString("key", deviceKey);
  }
  prefs.end();
}

String shortId() {
  String s = deviceId.substring(deviceId.length() - 6);
  s.toUpperCase();
  return s;
}

bool loadCreds() {
  prefs.begin("mqtt", false);
  mqttUser = prefs.getString("user", "");
  mqttPass = prefs.getString("pass", "");
  mqttHost = prefs.getString("host", DEFAULT_MQTT_HOST);
  mqttPort = prefs.getUShort("port", DEFAULT_MQTT_PORT);
  prefs.end();
  return mqttUser.length() > 0 && mqttPass.length() > 0;
}

void saveCreds() {
  prefs.begin("mqtt", false);
  prefs.putString("user", mqttUser);
  prefs.putString("pass", mqttPass);
  prefs.putString("host", mqttHost);
  prefs.putUShort("port", mqttPort);
  prefs.end();
}

void clearCreds() {
  prefs.begin("mqtt", false);
  prefs.clear();
  prefs.end();
}

// Строковое значение из раздела dev, которое читается один раз и удаляется
String takeDevString(const char* key) {
  prefs.begin("dev", false);
  String v = prefs.getString(key, "");
  if (v.length()) prefs.remove(key);
  prefs.end();
  return v;
}

void putDevString(const char* key, const String& value) {
  prefs.begin("dev", false);
  prefs.putString(key, value);
  prefs.end();
}

void factoryReset() {
  Serial.println("Factory reset");
  ledBlink(0.05);
  clearCreds();
  WiFi.disconnect(true, true);  // стереть сохранённую сеть Wi-Fi
  delay(1000);
  ESP.restart();
}

// Кнопка BOOT: короткое нажатие (1–4 с) — портал смены Wi-Fi,
// удержание 5 с — полный сброс
volatile bool wifiPortalRequested = false;

void checkResetButton() {
  static uint32_t pressedAt = 0;
  if (digitalRead(BUTTON_PIN) == LOW) {
    if (pressedAt == 0) pressedAt = millis();
    else if (millis() - pressedAt > RESET_HOLD_MS) factoryReset();
  } else if (pressedAt) {
    if (millis() - pressedAt >= 1000) wifiPortalRequested = true;
    pressedAt = 0;
  }
}

// ================= Регистрация на сервере =================
ProvResult provision(const String& pairCode) {
  WiFiClientSecure tls;
  secureClient(tls);
  HTTPClient http;
  http.setTimeout(15000);
  if (!http.begin(tls, PROVISION_URL)) return PROV_NETWORK;
  http.addHeader("Content-Type", "application/json");

  JsonDocument req;
  req["device_id"]  = deviceId;
  req["device_key"] = deviceKey;
  req["pair_code"]  = pairCode;
  req["fw"]         = FW_VERSION;
  String body;
  serializeJson(req, body);

  int code = http.POST(body);
  String resp = http.getString();
  http.end();
  // тело ответа не печатаем: при успехе в нём пароль MQTT
  Serial.printf("Provision HTTP %d\n", code);

  if (code == 403 || code == 400) {
    putDevString("perr", resp.indexOf("key_mismatch") >= 0
                           ? "Устройство уже привязано. Обратитесь в поддержку."
                           : "Код не подошёл или устарел. Получите новый на сайте.");
    return PROV_REJECTED;
  }
  if (code != 200) {
    putDevString("perr", "Сервер недоступен. Попробуйте ещё раз через пару минут.");
    return PROV_NETWORK;
  }

  JsonDocument doc;
  if (deserializeJson(doc, resp)) return PROV_NETWORK;
  mqttUser = doc["mqtt_user"] | "";
  mqttPass = doc["mqtt_pass"] | "";
  mqttHost = doc["mqtt_host"] | DEFAULT_MQTT_HOST;
  mqttPort = doc["mqtt_port"] | DEFAULT_MQTT_PORT;
  if (!mqttUser.length() || !mqttPass.length()) return PROV_NETWORK;

  saveCreds();
  return PROV_OK;
}

// Подключение к точке доступа со своими настройками вместо WiFi.begin():
// ядро Arduino не задаёт способ рукопожатия WPA3 (sae_pwe_h2e), и ESP32 пробует
// только старый вариант (hunt-and-peck). Роутеры в режиме WPA2/WPA3, которые ждут
// H2E, на такую попытку молча не отвечают — плата получает reason 2.
void connectStation(const char* ssid, const char* pass, int32_t channel, const uint8_t* bssid) {
  wifi_config_t c = {};
  strncpy((char*)c.sta.ssid, ssid, sizeof(c.sta.ssid));
  strncpy((char*)c.sta.password, pass, sizeof(c.sta.password));
  c.sta.scan_method = WIFI_ALL_CHANNEL_SCAN;
  c.sta.sort_method = WIFI_CONNECT_AP_BY_SIGNAL;
  c.sta.threshold.rssi = -127;
  c.sta.threshold.authmode = pass[0] ? WIFI_AUTH_WPA2_PSK : WIFI_AUTH_OPEN;
  c.sta.pmf_cfg.capable = true;
  c.sta.pmf_cfg.required = false;
  if (channel > 0) c.sta.channel = channel;
  if (bssid) {
    c.sta.bssid_set = 1;
    memcpy(c.sta.bssid, bssid, 6);
  }
#if defined(ESP_ARDUINO_VERSION_MAJOR) && ESP_ARDUINO_VERSION_MAJOR >= 3
  c.sta.sae_pwe_h2e = WPA3_SAE_PWE_BOTH;  // оба варианта рукопожатия WPA3
  c.sta.failure_retry_cnt = 2;            // повторить внутри драйвера при сбое
#endif
  esp_wifi_disconnect();
  esp_wifi_set_config(WIFI_IF_STA, &c);
  esp_wifi_connect();
}

// Подключиться к сохранённой сети (её записал портал). Сначала поиск: все точки
// с этим именем и подключение к самой сильной напрямую (по BSSID и каналу).
// Заодно в мониторе порта видно, что слышит плата.
// Защита: 3 = WPA2, 4 = WPA/WPA2, 6 = WPA3, 7 = WPA2/WPA3.
// false — сеть не сохранена.
bool wifiBeginSaved() {
  wifi_config_t conf = {};
  if (esp_wifi_get_config(WIFI_IF_STA, &conf) != ESP_OK || conf.sta.ssid[0] == 0) return false;
  char ssid[33] = {0}, pass[65] = {0};
  memcpy(ssid, conf.sta.ssid, 32);
  memcpy(pass, conf.sta.password, 64);

#if !defined(WIFI_ADVANCED_CONNECT) && !defined(WIFI_DIAG_SCAN)
  // Что сохранено в памяти Wi-Fi (пароль скрыт): для диагностики
  size_t plen = strlen(pass);
  Serial.printf("Wi-Fi saved: \"%s\", password %u chars (%c...%c), bssid_set %d, channel %d, authmode %d\n",
                ssid, (unsigned)plen, plen ? pass[0] : '-', plen ? pass[plen - 1] : '-',
                conf.sta.bssid_set, conf.sta.channel, (int)conf.sta.threshold.authmode);

  // Прошивки 2.3.2–2.3.3 сохраняли привязку к конкретной точке и каналу.
  // Если роутер сменил канал, по такой записи подключиться нельзя — убираем её.
  if (conf.sta.bssid_set || conf.sta.channel) {
    conf.sta.bssid_set = 0;
    memset(conf.sta.bssid, 0, sizeof(conf.sta.bssid));
    conf.sta.channel = 0;
    conf.sta.threshold.authmode = WIFI_AUTH_OPEN;
    esp_wifi_disconnect();
    esp_wifi_set_config(WIFI_IF_STA, &conf);
    Serial.println("Wi-Fi saved: removed old access point / channel lock");
  }

  // Подключение ровно как в первой прошивке: WiFiManager.autoConnect() по
  // сохранённой сети (портал при этом не открывается)
  {
    WiFiManager wm;
    wm.setEnableConfigPortal(false);
    wm.setConnectTimeout(20);
    wm.setConnectRetries(1);
    wm.autoConnect();
  }
  return true;
#endif
  WiFi.disconnect(false, false);

  // -DWIFI_DIAG_SCAN — показать в мониторе порта все точки с этим именем;
  // -DWIFI_ADVANCED_CONNECT — подключаться к самой сильной напрямую (connectStation)
  int n = WiFi.scanNetworks(false, true);
  int best = -1;
  for (int i = 0; i < n; i++) {
    if (WiFi.SSID(i) != ssid) continue;
    Serial.printf("  \"%s\" %s channel %d RSSI %d dBm auth %d\n", ssid,
                  WiFi.BSSIDstr(i).c_str(), WiFi.channel(i), WiFi.RSSI(i), (int)WiFi.encryptionType(i));
    if (best < 0 || WiFi.RSSI(i) > WiFi.RSSI(best)) best = i;
  }
  if (best >= 0) {
    uint8_t bssid[6];
    memcpy(bssid, WiFi.BSSID(best), 6);
    int32_t channel = WiFi.channel(best);
    WiFi.scanDelete();
#ifdef WIFI_ADVANCED_CONNECT
    connectStation(ssid, pass, channel, bssid);
#else
    (void)channel;
    WiFi.begin(ssid, pass);
#endif
  } else {
    Serial.printf("Wi-Fi: \"%s\" not found (scan: %d networks)\n", ssid, n);
    WiFi.scanDelete();
    WiFi.begin(ssid, pass);
  }
  return true;
}

// Ждать подключения к Wi-Fi не дольше ms, кнопка при этом работает
bool waitWifi(uint32_t ms) {
  uint32_t start = millis();
  while (WiFi.status() != WL_CONNECTED && millis() - start < ms) {
    checkResetButton();
    delay(100);
  }
  return WiFi.status() == WL_CONNECTED;
}

// Портал WiFiManager подключается через WiFi.begin() и с некоторыми роутерами
// не может (см. connectStation). Поэтому портал только сохраняет сеть и
// закрывается, а подключаемся мы сами.
bool savedFlag = false;
void preparePortal(WiFiManager& wm, uint32_t timeoutS) {
  std::vector<const char*> menu = {"wifi", "info", "restart"};
  wm.setMenu(menu);
  wm.setTitle("PC Power");
  wm.setConnectTimeout(30);
  wm.setConnectRetries(1);
  wm.setBreakAfterConfig(true);  // выйти после «Сохранить», даже если подключение портала не удалось
  wm.setConfigPortalTimeout(timeoutS);
  wm.setAPCallback([](WiFiManager*) { applyWifiRegion(); });
  savedFlag = false;
  wm.setSaveConfigCallback([]() { savedFlag = true; });
}

// После портала: подключиться к только что сохранённой сети
bool connectAfterPortal(bool portalConnected) {
  WiFi.mode(WIFI_STA);
  applyWifiRegion();
  if (portalConnected || WiFi.status() == WL_CONNECTED) return true;
  if (!wifiBeginSaved()) return false;
  return waitWifi(WIFI_BOOT_WAIT_MS);
}

// Портал первой настройки: Wi-Fi + код с сайта
void runPairingPortal() {
  WiFiManager wm;
  String apName = "PCPower-" + shortId();

  String hint = "<p>1. На сайте <b>" + String(SITE_URL) + "</b> нажмите «Добавить» и получите код.<br>"
                "2. Выберите вашу сеть Wi-Fi, введите пароль и код с сайта.</p>";
  String err = takeDevString("perr");
  if (err.length()) hint = "<p style='color:#c00'>" + err + "</p>" + hint;

  WiFiManagerParameter hintParam(hint.c_str());
  WiFiManagerParameter codeParam("pair", "Код с сайта (6 цифр)", "", 6,
                                 "inputmode='numeric' pattern='[0-9]{6}' required");
  wm.addParameter(&hintParam);
  wm.addParameter(&codeParam);

  preparePortal(wm, PORTAL_TIMEOUT_S);

  Serial.printf("Pairing portal: %s\n", apName.c_str());
  ledBlink(0.15);
  bool portalOk = wm.startConfigPortal(apName.c_str());
  if (!portalOk && !savedFlag) {
    Serial.println("Portal timeout, restarting");
    ESP.restart();
  }

  String code = codeParam.getValue();
  code.trim();
  ledBlink(0.5);
  if (!connectAfterPortal(portalOk)) {
    Serial.println("Wi-Fi: cannot connect to the saved network");
    putDevString("perr", "Не удалось подключиться к Wi-Fi. Проверьте пароль и что сеть 2,4 ГГц.");
    ESP.restart();
  }
  Serial.printf("Wi-Fi OK, IP %s, RSSI %d dBm, pairing...\n", WiFi.localIP().toString().c_str(), WiFi.RSSI());

  for (int attempt = 0; attempt < 3; attempt++) {
    ProvResult r = provision(code);
    if (r == PROV_OK) {
      takeDevString("perr");  // очистить текст ошибки неудачной попытки
      Serial.println("Paired!");
      return;
    }
    if (r == PROV_REJECTED) break;
    delay(3000);
  }

  // Не получилось — снова открываем портал с текстом ошибки
  ESP.restart();
}

// Портал смены Wi-Fi без перепривязки: короткое нажатие BOOT или нет сохранённой сети
void runWifiPortal() {
  WiFiManager wm;
  preparePortal(wm, WIFI_PORTAL_S);
  String apName = "PCPower-" + shortId();
  Serial.printf("Wi-Fi portal: %s\n", apName.c_str());
  mqtt.disconnect();
  ledBlink(0.15);
  bool ok = wm.startConfigPortal(apName.c_str());
  Serial.println(ok || savedFlag ? "Wi-Fi portal: network saved" : "Wi-Fi portal: timeout, using saved network");
  ledBlink(0.5);
  connectAfterPortal(ok);  // не вышло — сторож в loop() продолжит попытки
}

// Обычный запуск. Портал сам НЕ открывается: если роутер временно недоступен,
// устройство просто пробует подключиться снова каждые 20 с (см. loop).
void connectWifi() {
  ledBlink(0.5);
  if (!wifiBeginSaved()) {
    runWifiPortal();  // сеть не сохранена — без портала не обойтись
    return;
  }
  if (waitWifi(WIFI_BOOT_WAIT_MS))
    Serial.printf("Wi-Fi OK, IP %s, RSSI %d dBm\n", WiFi.localIP().toString().c_str(), WiFi.RSSI());
  else
    Serial.println("Wi-Fi not connected yet, will keep trying");
}

// ================= Управление ПК =================
void endPulse() {
  digitalWrite(PWR_PIN, LOW);
  pulseActive = false;
}

// Импульс отрабатывается таймером, поэтому не затянется,
// даже если loop() надолго заблокируется переподключением или обновлением
void startPulse(uint32_t ms) {
  if (pulseActive) return;
  pulseActive = true;
  digitalWrite(PWR_PIN, HIGH);
  pulseTicker.once_ms(ms, endPulse);
}

void publishState() {
  if (mqtt.connected()) mqtt.publish(tState.c_str(), pcOn ? "on" : "off", true);
}

// Сведения об устройстве: версия, IP, уровень сигнала, итог обновления
void publishInfo(const char* ota = nullptr) {
  if (!mqtt.connected()) return;
  JsonDocument d;
  d["fw"]   = FW_VERSION;
  d["chip"] = CHIP_NAME;
  d["ip"]   = WiFi.localIP().toString();
  d["rssi"] = WiFi.RSSI();
  if (ota && *ota) d["ota"] = ota;
  else if (otaStatus.length()) d["ota"] = otaStatus;
  String s;
  serializeJson(d, s);
  mqtt.publish(tInfo.c_str(), s.c_str(), true);
}

void handleCommand(String cmd) {
  cmd.trim();
  cmd.toUpperCase();
  Serial.printf("Command: %s\n", cmd.c_str());
  ledFlash();

  if (cmd == "ON") {
    if (!pcOn) startPulse(PRESS_MS); else publishState();
  } else if (cmd == "OFF") {
    if (pcOn) startPulse(PRESS_MS); else publishState();
  } else if (cmd == "FORCE_OFF") {
    if (pcOn) startPulse(FORCE_OFF_MS); else publishState();
  } else if (cmd == "PING") {
    publishState();
    publishInfo();
  } else if (cmd == "OTA") {
    otaRequested = true;  // выполняется в loop(), не внутри обработчика MQTT
  }
}

void onMqttMessage(char* topic, byte* payload, unsigned int len) {
  String cmd;
  cmd.reserve(len);
  for (unsigned int i = 0; i < len; i++) cmd += (char)payload[i];
  handleCommand(cmd);
}

void updatePcStatus() {
  bool raw = digitalRead(STATUS_PIN) == HIGH;
  if (raw != rawPcOn) {
    rawPcOn = raw;
    rawChangedAt = millis();
  }
  if (raw != pcOn && millis() - rawChangedAt > STATUS_DEBOUNCE) {
    pcOn = raw;
    Serial.printf("PC is now %s\n", pcOn ? "ON" : "OFF");
    publishState();
  }
}

// ================= OTA: откат и подтверждение =================
void rollbackFirmware(const char* reason) {
  Serial.printf("Rolling back firmware: %s\n", reason);
  prefs.begin("dev", false);
  prefs.putString("ota_bad", FW_VERSION);  // эту версию автоматически больше не ставить
  prefs.putBool("ota_pend", false);
  prefs.putUChar("ota_boots", 0);
  prefs.putString("ota_res", String("rolled back from ") + FW_VERSION);
  prefs.end();
  esp_ota_mark_app_invalid_rollback_and_reboot();  // при успехе сюда уже не вернёмся
  Serial.println("Rollback impossible, staying on this firmware");
  otaPending = false;
}

// Вызывается в самом начале setup(): считает перезагрузки новой прошивки
void checkOtaPendingAtBoot() {
  prefs.begin("dev", false);
  otaPending = prefs.getBool("ota_pend", false);
  uint8_t boots = 0;
  if (otaPending) {
    boots = prefs.getUChar("ota_boots", 0) + 1;
    prefs.putUChar("ota_boots", boots);
  }
  prefs.end();

  if (otaPending) {
    Serial.printf("New firmware not confirmed yet, boot %u/%u\n", boots, OTA_MAX_BOOTS);
    if (boots > OTA_MAX_BOOTS) rollbackFirmware("too many reboots");
  }
}

// Новая прошивка вышла на связь с сервером — считаем её рабочей
void confirmFirmware() {
  if (!otaPending) return;
  otaPending = false;
  prefs.begin("dev", false);
  prefs.putBool("ota_pend", false);
  prefs.putUChar("ota_boots", 0);
  prefs.end();
  esp_ota_mark_app_valid_cancel_rollback();
  otaStatus = String("updated to ") + FW_VERSION;
  Serial.println("Firmware confirmed");
}

// ================= OTA: загрузка =================
int compareVersions(const String& a, const String& b) {
  int pa[3] = {0, 0, 0}, pb[3] = {0, 0, 0};
  sscanf(a.c_str(), "%d.%d.%d", &pa[0], &pa[1], &pa[2]);
  sscanf(b.c_str(), "%d.%d.%d", &pb[0], &pb[1], &pb[2]);
  for (int i = 0; i < 3; i++)
    if (pa[i] != pb[i]) return pa[i] < pb[i] ? -1 : 1;
  return 0;
}

bool fetchManifest(String& ver, String& url, String& md5, int& size) {
  WiFiClientSecure tls;
  secureClient(tls);
  HTTPClient http;
  http.setTimeout(15000);
  if (!http.begin(tls, OTA_MANIFEST_URL)) return false;
  int code = http.GET();
  if (code != 200) {
    Serial.printf("OTA: manifest HTTP %d\n", code);
    http.end();
    return false;
  }
  JsonDocument d;
  DeserializationError e = deserializeJson(d, http.getString());
  http.end();
  if (e) return false;

  ver  = d["version"] | "";
  url  = d["url"] | "";
  md5  = d["md5"] | "";
  size = d["size"] | 0;
  return ver.length() && url.startsWith("https://") && md5.length() == 32 && size > 0;
}

// Возвращает пустую строку при успехе или текст ошибки
String downloadAndFlash(const String& url, const String& md5, int size) {
  WiFiClientSecure tls;
  secureClient(tls);  // качаем только с сервера с действующим сертификатом
  HTTPClient http;
  http.setTimeout(20000);
  if (!http.begin(tls, url)) return "bad url";

  int code = http.GET();
  if (code != 200) {
    http.end();
    return "HTTP " + String(code);
  }
  int len = http.getSize();
  if (len != size) {
    http.end();
    return "size mismatch";
  }
  if (!Update.begin(len)) {
    http.end();
    return String("no space: ") + Update.errorString();
  }
  Update.setMD5(md5.c_str());  // Update.end() проверит контрольную сумму

  auto* stream = http.getStreamPtr();
  uint8_t buf[1024];
  int written = 0;
  uint32_t lastData = millis();
  while (written < len) {
    int avail = stream->available();
    if (avail > 0) {
      int n = stream->readBytes(buf, min(avail, (int)sizeof(buf)));
      if (n > 0) {
        if (Update.write(buf, n) != (size_t)n) {
          Update.abort();
          http.end();
          return String("write: ") + Update.errorString();
        }
        written += n;
        lastData = millis();
      }
    } else {
      if (!stream->connected()) break;
      if (millis() - lastData > 20000) break;
      delay(1);
    }
  }
  http.end();

  if (written != len) {
    Update.abort();
    return "download interrupted";
  }
  if (!Update.end()) return String("verify: ") + Update.errorString();
  return "";
}

// force = true: команда OTA с сайта, ставим даже версию, которая раньше откатывалась
void runOta(bool force) {
  lastOtaCheck = millis();
  if (pulseActive || otaPending) return;

  String ver, url, md5;
  int size = 0;
  if (!fetchManifest(ver, url, md5, size)) {
    Serial.println("OTA: manifest unavailable");
    if (force) publishInfo("manifest unavailable");
    return;
  }
  if (compareVersions(ver, FW_VERSION) <= 0) {
    Serial.println("OTA: up to date");
    if (force) publishInfo("up to date");
    return;
  }
  prefs.begin("dev", true);
  String bad = prefs.getString("ota_bad", "");
  prefs.end();
  if (!force && ver == bad) {
    Serial.printf("OTA: %s was rolled back before, skipping\n", ver.c_str());
    return;
  }

  Serial.printf("OTA: %s -> %s (%d bytes)\n", FW_VERSION, ver.c_str(), size);
  String st = "updating to " + ver;
  publishInfo(st.c_str());
  mqtt.loop();
  delay(200);
  mqtt.disconnect();  // освобождаем память под второе TLS-соединение
  ledBlink(0.07);

  String err = downloadAndFlash(url, md5, size);
  if (err.length() == 0) {
    prefs.begin("dev", false);
    prefs.putBool("ota_pend", true);   // новая прошивка должна подтвердить себя
    prefs.putUChar("ota_boots", 0);
    prefs.remove("ota_bad");
    prefs.end();
    Serial.println("OTA: done, rebooting");
    delay(500);
    ESP.restart();
  }

  Serial.printf("OTA failed: %s\n", err.c_str());
  otaStatus = "failed: " + err;  // уйдёт в info после переподключения
  ledOff();
}

// ================= MQTT =================
bool mqttConnect() {
  Serial.printf("MQTT %s:%u as %s... ", mqttHost.c_str(), mqttPort, mqttUser.c_str());
  if (mqtt.connect(deviceId.c_str(), mqttUser.c_str(), mqttPass.c_str(),
                   tOnline.c_str(), 1, true, "0")) {
    Serial.println("OK");
    authFailures = 0;
    confirmFirmware();
    mqtt.publish(tOnline.c_str(), "1", true);
    mqtt.subscribe(tCmd.c_str(), 1);
    publishState();
    publishInfo();
    ledOff();
    return true;
  }

  int st = mqtt.state();
  Serial.printf("failed, rc=%d\n", st);
  if (st == MQTT_CONNECT_BAD_CREDENTIALS || st == MQTT_CONNECT_UNAUTHORIZED) {
    if (++authFailures >= AUTH_FAIL_LIMIT) {
      if (otaPending) {
        // Новая прошивка не может войти — сначала откатываемся, учётку не трогаем
        rollbackFirmware("auth rejected");
      }
      // Устройство удалили на сайте — возвращаемся в режим привязки (Wi-Fi сохраняется)
      Serial.println("Credentials rejected, back to pairing mode");
      clearCreds();
      ESP.restart();
    }
  }
  return false;
}

// ================= setup / loop =================
void setup() {
  pinMode(PWR_PIN, OUTPUT);
  digitalWrite(PWR_PIN, LOW);
  pinMode(LED_PIN, OUTPUT);
  ledWrite(false);
  // подтяжка к земле: если вход не подключён, ПК считается выключенным
  // (иначе "висящий" пин может читаться как "включён", и команда ON игнорируется)
  pinMode(STATUS_PIN, INPUT_PULLDOWN);
  pinMode(BUTTON_PIN, INPUT_PULLUP);

  Serial.begin(115200);
#if defined(ARDUINO_USB_CDC_ON_BOOT) && ARDUINO_USB_CDC_ON_BOOT
  delay(1500);  // порт через встроенный USB (C3) появляется не сразу
#else
  delay(100);
#endif
  Serial.printf("\nPC Power v%s (%s)\n", FW_VERSION, CHIP_NAME);
  Serial.println(FW_TAG);  // метка нужна в .bin, по ней сервер узнаёт версию

  checkOtaPendingAtBoot();
  otaStatus = takeDevString("ota_res");

  loadIdentity();
  Serial.printf("Device ID: %s\n", deviceId.c_str());

  // Причина каждого обрыва Wi-Fi в мониторе порта: 2/15/204 — неверный пароль
  // или WPA3, 201 — сеть не найдена (5 ГГц, далеко), 202/203 — отказ роутера
  WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t info) {
    Serial.printf("Wi-Fi disconnected, reason %u\n", info.wifi_sta_disconnected.reason);
  }, ARDUINO_EVENT_WIFI_STA_DISCONNECTED);

  // Wi-Fi с настройками ядра по умолчанию — как в первой прошивке, которая
  // стабильно подключалась к роутеру. Энергосбережение, поиск и страна не трогаем.
  WiFi.mode(WIFI_STA);
  applyTxPower();
  if (!loadCreds()) {
    runPairingPortal();
    loadCreds();
  } else {
    connectWifi();
  }
  // Переподключается само ядро; сторож в loop() вмешивается, только если сети
  // нет дольше минуты
  WiFi.setAutoReconnect(true);

  String base = String(TOPIC_ROOT) + "/" + deviceId + "/";
  tCmd    = base + "cmd";
  tState  = base + "state";
  tOnline = base + "online";
  tInfo   = base + "info";

  pcOn = rawPcOn = digitalRead(STATUS_PIN) == HIGH;

  secureClient(mqttTls);
  mqtt.setServer(mqttHost.c_str(), mqttPort);
  mqtt.setCallback(onMqttMessage);
  mqtt.setBufferSize(512);
  mqtt.setKeepAlive(30);
  mqtt.setSocketTimeout(10);
}

void loop() {
  static uint32_t lastOnline = millis();
  static uint32_t lastTry = 0;

  checkResetButton();
  updatePcStatus();
  handleLedFlash();

  if (wifiPortalRequested) {
    wifiPortalRequested = false;
    runWifiPortal();
    lastOnline = millis();
  }

  // Сторож Wi-Fi: автопереподключение ядра после некоторых ошибок сдаётся,
  // поэтому, пока сети нет, сами повторяем попытку каждые 20 с
  static uint32_t lastWifiTry = 0;
  static bool wifiWasUp = false;
  if (WiFi.status() == WL_CONNECTED) {
    if (!wifiWasUp) {
      wifiWasUp = true;
      Serial.printf("Wi-Fi OK, IP %s, RSSI %d dBm\n", WiFi.localIP().toString().c_str(), WiFi.RSSI());
    }
  } else {
    if (wifiWasUp) {
      wifiWasUp = false;
      lastWifiTry = millis();  // сначала даём ядру переподключиться самому
    }
    if (millis() - lastWifiTry > WIFI_RETRY_MS) {
      lastWifiTry = millis();
      Serial.println("Wi-Fi: reconnecting");
      wifiBeginSaved();
    }
  }

  if (mqtt.connected()) {
    mqtt.loop();
    lastOnline = millis();

    if (otaRequested) {
      otaRequested = false;
      otaChecked = true;
      runOta(true);
    } else if (millis() - lastOtaCheck > (otaChecked ? OTA_INTERVAL_MS : OTA_FIRST_CHECK_MS)) {
      otaChecked = true;
      runOta(false);
    }
    return;
  }

  if (!ledTicker.active()) ledBlink(0.5);

  // Новая прошивка за 5 минут так и не вышла на связь — откат
  if (otaPending && millis() > OTA_CONFIRM_MS) rollbackFirmware("no connection to server");

  if (millis() - lastOnline > OFFLINE_REBOOT_MS) {
    Serial.println("Offline too long, restarting");
    ESP.restart();
  }

  if (WiFi.status() == WL_CONNECTED && !pulseActive && millis() - lastTry > MQTT_RETRY_MS) {
    lastTry = millis();
    mqttConnect();
  }
}
