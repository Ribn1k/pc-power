// Старая прошивка hswebtls.ino — только для проверки Wi-Fi на этой плате.
// Собирается конфигурацией legacy-hswebtls, в основную прошивку не входит.
#include <Arduino.h>

void PowerSwitch();
void Blink();

#include <WiFi.h>
#include <PubSubClient.h>
#include <WiFiClientSecure.h>
#include <WiFiManager.h>      // → https://github.com/tzapu/WiFiManager

// MQTT Broker settings
const char *mqtt_broker = "91.204.74.53";
const char *mqtt_topic = "rrr";
const char *mqtt_topic_status = "rrr/status";
const char *mqtt_username = "esp32home";
const char *mqtt_password = "";
const int mqtt_port = 8883;

// WiFi and MQTT client initialization
WiFiClientSecure esp_client;
PubSubClient mqtt_client(esp_client);

// Root CA Certificate
// Load DigiCert Global Root G2, which is used by EMQX Public Broker: broker.emqx.io
const char *ca_cert = R"EOF(
-----BEGIN CERTIFICATE-----
MIIDCTCCAfGgAwIBAgIUENpYGnnBqZiw9byCVT3haDEHVSMwDQYJKoZIhvcNAQEL
BQAwFDESMBAGA1UEAwwJTXlNUVRULUNBMB4XDTI2MDIwMTIwNTg0MloXDTM2MDEz
MDIwNTg0MlowFDESMBAGA1UEAwwJTXlNUVRULUNBMIIBIjANBgkqhkiG9w0BAQEF
AAOCAQ8AMIIBCgKCAQEAzge2QL476YnCtejX0w+74odqbBxHS6QtzFD1M2ce2Vd7
cPB3JRKqStlKIpEiXzYwcG2PpmrFf2l+MXoveVU0CixIksfsAUOBJKJNPK1cPH7k
xMG6HOnRcTehcp/gwkbBX2ES1dIKN9KnSejiM6F+2Ylv/bQlotrPEsHm9sP4id5w
+ZJdo6bfMATIlaac4BbW7QhvkqqLKyJD5nSRxlxPZh+6oHXpm2uCDhchZBdCXWO2
suWYBHLdDkcx/iIJDfq5Es8y2USFMBiwjLqr7A6P2xhZmECjbe0rGiUpEKfdCODF
gbcY9AZcyBHB4N8NxM9+ku16r5ChwoDyJU4+YTL6YQIDAQABo1MwUTAdBgNVHQ4E
FgQU+TwAAJQ6WMMrascCKxSy/LHxmPUwHwYDVR0jBBgwFoAU+TwAAJQ6WMMrascC
KxSy/LHxmPUwDwYDVR0TAQH/BAUwAwEB/zANBgkqhkiG9w0BAQsFAAOCAQEAXbPI
UCNPRFL7XGgyXYVeiXye9L1HSk/iJrX1VyGkE9EdgIKNc9TG5T/vLEZdwbbXXD0A
jlWxBtZpBh1WPXRut5yQHXeW+r/0Wvz9F0zHUlfapjw2Mt5XUMm4sgOBkTAlmasQ
WfpNqgHueQFmkq5GGFCTHQzgvNJC6N9lM8a/7EhmGwvDGi3qp+UtfGfRplq8TAcA
qB0sEzF6ESuQJoRj6Huf3S7r5EJWnZg05ITSxcXsnC5koRDIxprYLXal53T050qw
ERvscOJvvbMNhrdSdgrkeHVJaCnymYotGbPGA7w6KjMZB8DNms5v7ouNV1Xcx6Vz
xaMZnj4w3dcDatz7Xg==
-----END CERTIFICATE-----
)EOF";

// phisical output
bool last_PC_STATUS = LOW;
const int PC_STATUS = 23; //INPUT PIN
const int LED_PIN = 2; //LED PIN 
const int LED_PW = 4; //POWER PIN or transistor base pin

bool InputPinStatus = false;
bool Device_Started = true;


void connectToMQTT();


void mqttCallback(char *topic, byte *payload, unsigned int length);


void setup() {

    Serial.begin(115200);
    delay(100);

    // иницилизация светодиода
    pinMode(PC_STATUS, INPUT);
    pinMode(LED_PIN, OUTPUT);
    pinMode(LED_PW, OUTPUT);

    // светодиод по умолчанию включен
    digitalWrite(LED_PIN, LOW);
    digitalWrite(LED_PW, HIGH);
    WiFiManager wifiManager;

    // Optional: reset settings for testing
    //wifiManager.resetSettings();

    // Custom AP name
    wifiManager.setAPStaticIPConfig(IPAddress(192,168,4,1), IPAddress(192,168,4,1), IPAddress(255,255,255,0));
    wifiManager.setConfigPortalTimeout(180);     // 3 minutes
    if (!wifiManager.autoConnect("MyESP32-Setup", "12345678")) {
        Serial.println("Failed to connect → timeout → rebooting...");
        ESP.restart();
    }
    Serial.println("Connected! IP address: " + WiFi.localIP().toString());

    // Set Root CA certificate
    esp_client.setCACert(ca_cert);
    esp_client.setTimeout(15000);

    mqtt_client.setSocketTimeout(15);
    mqtt_client.setServer(mqtt_broker, mqtt_port);
    mqtt_client.setKeepAlive(60);
    mqtt_client.setCallback(mqttCallback);

    connectToMQTT();
}


void connectToMQTT() {
    while (!mqtt_client.connected()) {
        String client_id = "esp32-client-" + String(WiFi.macAddress());
        Serial.printf("Connecting to MQTT Broker as %s...\n", client_id.c_str());
        if (mqtt_client.connect(client_id.c_str(), mqtt_username, mqtt_password)) {
            Serial.println("Connected to MQTT broker");
            mqtt_client.subscribe(mqtt_topic);
            mqtt_client.publish(mqtt_topic_status, "ESP32 connected");  // Publish message upon connection
            digitalWrite(LED_PIN, HIGH);
            delay(1000);
            digitalWrite(LED_PIN, LOW);
            delay(20);

        } else {
            Serial.print("Failed to connect to MQTT broker, rc=");
            Serial.print(mqtt_client.state());
            Serial.println(" Retrying in 5 seconds.");
            delay(5000);
            digitalWrite(LED_PIN, HIGH);
        }
    }
}


void mqttCallback(char *topic, byte *payload, unsigned int length) {
    Blink();
    Serial.print("Message received on topic: ");
    Serial.println(topic);
    Serial.print("Message: ");
    for (unsigned int i = 0; i < length; i++) {
        Serial.print((char) payload[i]);
    }
    Serial.println("\n-----------------------");
    //создание переменной message и дальнейщее присвоение ей символов
        String message = "";
    for (int i = 0; i < length; i++) {
        message += (char)payload[i];
    }
    Serial.println(message);
        // Приводим к верхнему регистру для надёжности
        message.toUpperCase();
    if (message == "ON") {
        if (InputPinStatus) {
            Serial.println("PC is already ON");           
            mqtt_client.publish(mqtt_topic_status, "PC is already ON", true);
        } else {

            PowerSwitch();
            Serial.println("PC started");
            mqtt_client.publish(mqtt_topic_status, "PC started", true);
            
        }
    }
    else if (message == "OFF") {
        if (!InputPinStatus) {
            Serial.println("PC is already turned off");           
            mqtt_client.publish(mqtt_topic_status, "PC is already turned off", true);
        } else {
            // InputPinStatus = false;
            PowerSwitch();
            Serial.println("PC was turned off");
            mqtt_client.publish(mqtt_topic_status, "PC was turned off", true);
        }
    }
    else if (message == "PING") {
        if (InputPinStatus){
            mqtt_client.publish(mqtt_topic_status, "PC is ON", true);
        }
        if (!InputPinStatus){
            mqtt_client.publish(mqtt_topic_status, "PC is OFF", true);
        }
    }
}


void PowerSwitch(){
    digitalWrite(LED_PW, LOW);   // turn the LED off by making the voltage LOW
    delay(700);                      // wait for a second
    digitalWrite(LED_PW, HIGH);  // turn the LED on (HIGH is the voltage level)
}

void Blink(){
    digitalWrite(LED_PIN, HIGH);
    delay(20);
    digitalWrite(LED_PIN, LOW);
    delay(20);
    digitalWrite(LED_PIN, HIGH);
    delay(20);
    digitalWrite(LED_PIN, LOW);
    delay(20);
}

void reconnectMQTT() {
    if (mqtt_client.connected()) return;

    static unsigned long lastAttempt = 0;

    if (millis() - lastAttempt > 5000) {
        lastAttempt = millis();

        String client_id = "esp32-" + String(WiFi.macAddress());

        if (mqtt_client.connect(client_id.c_str(), mqtt_username, mqtt_password)) {
            mqtt_client.subscribe(mqtt_topic);
            mqtt_client.publish(mqtt_topic_status, "ESP32 reconnected", true);
        }
    }
}

void loop() {
    if (WiFi.status() != WL_CONNECTED) {
        static unsigned long lastReconnectAttempt = 0;

        if (millis() - lastReconnectAttempt > 10000) {
            lastReconnectAttempt = millis();
            Serial.println("WiFi lost → reconnecting...");
            WiFi.reconnect();
        }
        return;
    }
    if (!mqtt_client.connected()) {
    reconnectMQTT();
    }
    mqtt_client.loop();

    static unsigned long mqttLostTime = 0;
    if (!mqtt_client.connected()) {
        if (mqttLostTime == 0) {
            mqttLostTime = millis();
        }

        if (millis() - mqttLostTime > 300000) { // 5 минут
            Serial.println("MQTT dead too long → restarting...");
            ESP.restart();
        }
    } else {
        mqttLostTime = 0;
    }
    

    bool current_PC_STATUS = digitalRead(PC_STATUS);

    InputPinStatus = (current_PC_STATUS == HIGH);    

    if (current_PC_STATUS  != last_PC_STATUS || Device_Started == true){
        // mqtt_client.publish(mqtt_topic_status, "changed");   
        Serial.println("changed");
        last_PC_STATUS = current_PC_STATUS ;
        Device_Started = false;
    }


}