// Тест Wi-Fi: голое подключение, всё печатается по кругу каждые 5 с.
// Только для отладки, в основную прошивку не входит.
#include <Arduino.h>
#include <WiFi.h>
#include <esp_wifi.h>

#ifndef TEST_SSID
#define TEST_SSID "ВАШ_WIFI"
#endif
#ifndef TEST_PASS
#define TEST_PASS "ВАШ_ПАРОЛЬ"
#endif

volatile int lastReason = -1;
volatile int disconnects = 0;
uint32_t startedAt = 0;
bool connectedOnce = false;

void setup() {
  Serial.begin(115200);
  delay(500);
  WiFi.onEvent([](WiFiEvent_t, WiFiEventInfo_t info) {
    lastReason = info.wifi_sta_disconnected.reason;
    disconnects++;
  }, ARDUINO_EVENT_WIFI_STA_DISCONNECTED);
  WiFi.mode(WIFI_STA);
#ifdef TEST_FAKE_MAC
  // Временный MAC (локально администрируемый): проверка, не блокирует ли
  // роутер настоящий MAC платы
  uint8_t mac[6] = {0x02, 0x50, 0x43, 0x50, 0x57, 0x01};
  esp_err_t e = esp_wifi_set_mac(WIFI_IF_STA, mac);
  Serial.printf("set fake MAC: %d\n", (int)e);
#endif
  WiFi.begin(TEST_SSID, TEST_PASS);
  startedAt = millis();
}

void loop() {
  static uint32_t last = 0;
  if (millis() - last < 5000) return;
  last = millis();
  wifi_config_t c = {};
  esp_wifi_get_config(WIFI_IF_STA, &c);
  bool ok = WiFi.status() == WL_CONNECTED;
  if (ok) connectedOnce = true;
  Serial.printf("[WIFITEST core %d.%d.%d mac %s] t=%lus status=%d %s ip=%s rssi=%d ch=%d disc=%d lastReason=%d cfg_ssid=\"%s\" cfg_passlen=%u bssid_set=%d cfg_ch=%d auth=%d pmf=%d/%d everConnected=%d\n",
                ESP_ARDUINO_VERSION_MAJOR, ESP_ARDUINO_VERSION_MINOR, ESP_ARDUINO_VERSION_PATCH, WiFi.macAddress().c_str(),
                (millis() - startedAt) / 1000, WiFi.status(), ok ? "CONNECTED" : "not connected",
                WiFi.localIP().toString().c_str(), ok ? WiFi.RSSI() : 0, WiFi.channel(),
                disconnects, lastReason, (char*)c.sta.ssid, (unsigned)strlen((char*)c.sta.password),
                c.sta.bssid_set, c.sta.channel, (int)c.sta.threshold.authmode,
                c.sta.pmf_cfg.capable, c.sta.pmf_cfg.required, connectedOnce);
}
