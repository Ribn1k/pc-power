#include <WiFi.h> // или <WiFi.h> для ESP32

const char* ssid = "Netcraze";
const char* password = "ВАШ_ПАРОЛЬ";
int attempts = 0;

void setup() {
  Serial.begin(115200);
  WiFi.begin(ssid, password); // Запуск подключения
  
  // Ожидание соединения
  while (WiFi.status() != WL_CONNECTED) {
    delay(500);
    Serial.println(attempts);
    attempts++;
  }
  Serial.println("\nWiFiconnected!");
}

void loop() {
  // Основной код программы
}
 