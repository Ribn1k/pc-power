// Измеритель сигнала Wi-Fi: раз в 2 секунды сканирует эфир и печатает
// уровень сигнала (RSSI, dBm) каждой сети. Пароль не нужен.
// Сеть TARGET_SSID выделяется и для неё считается мин/средн/макс.
//
// Как читать dBm:  -30..-55 отлично | -56..-67 хорошо | -68..-75 слабо
//                  -76..-85 очень слабо, связь рвётся | ниже -85 нет связи
// Это то, как ПЛАТА слышит роутер. Как РОУТЕР слышит плату — смотрите
// в Keenetic: «Список устройств» → устройство → уровень сигнала.

#include <Arduino.h>
#include <WiFi.h>

#ifndef TARGET_SSID
#define TARGET_SSID "ВАШ_WIFI"
#endif

static const char* quality(int rssi) {
  if (rssi >= -55) return "отлично";
  if (rssi >= -67) return "хорошо";
  if (rssi >= -75) return "слабо";
  if (rssi >= -85) return "очень слабо";
  return "нет связи";
}

static void bar(int rssi, char* out) {
  // -100 dBm = 0 делений, -30 dBm = 20 делений
  int n = constrain((rssi + 100) * 20 / 70, 0, 20);
  for (int i = 0; i < 20; i++) out[i] = i < n ? '#' : '.';
  out[20] = 0;
}

int tMin = 0, tMax = -127, tCount = 0;
long tSum = 0;

void setup() {
  Serial.begin(115200);
  delay(1500);  // время открыть монитор порта (у C3 USB)
  WiFi.mode(WIFI_STA);
  WiFi.disconnect();
  Serial.println("\n=== Измеритель сигнала Wi-Fi ===");
  Serial.printf("Ищу сеть \"%s\". Переносите плату и смотрите, как меняются цифры.\n",
                TARGET_SSID);
}

void loop() {
  int n = WiFi.scanNetworks(false, true);
  Serial.println("\n------------------------------------------------------------");
  if (n <= 0) {
    Serial.println("Сетей не найдено");
  }
  bool found = false;
  int tNow = 0;
  char b[21];
  // сети в порядке убывания сигнала (сканер уже сортирует)
  for (int i = 0; i < n; i++) {
    String ssid = WiFi.SSID(i);
    int rssi = WiFi.RSSI(i);
    bool target = ssid == TARGET_SSID;
    bar(rssi, b);
    Serial.printf("%s %-20.20s %4d dBm  [%s] %-11s ch%-2d %s\n",
                  target ? ">>" : "  ",
                  ssid.length() ? ssid.c_str() : "(скрытая)",
                  rssi, b, quality(rssi), WiFi.channel(i),
                  WiFi.BSSIDstr(i).c_str());
    if (target && !found) {  // самая сильная точка с этим именем
      found = true;
      tNow = rssi;
      if (tCount == 0 || rssi < tMin) tMin = rssi;
      if (rssi > tMax) tMax = rssi;
      tSum += rssi;
      tCount++;
    }
  }
  if (found) {
    Serial.printf("%s: сейчас %d dBm | мин %d  средн %ld  макс %d  (замеров: %d)\n",
                  TARGET_SSID, tNow, tMin,
                  tSum / tCount, tMax, tCount);
  } else {
    Serial.printf("Сеть \"%s\" не видна!\n", TARGET_SSID);
  }
  WiFi.scanDelete();
  delay(2000);
}
