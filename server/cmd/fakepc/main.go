// fakepc — эмулятор платы PC Power для проверки сервера без железа.
// Регистрируется по коду из кабинета, как настоящая ESP32, и отвечает на команды.
//
//	go run ./cmd/fakepc -code 123456
//	go run ./cmd/fakepc -id pc-00000000aa01 -code 123456   # второе «устройство»
package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func main() {
	server := flag.String("server", "http://localhost:8080", "адрес сервера PC Power")
	id := flag.String("id", "pc-00000000aa00", "ID устройства (pc- и 12 hex)")
	key := flag.String("key", "0123456789abcdef0123456789abcdef", "секретный ключ устройства (32 hex)")
	code := flag.String("code", "", "6-значный код из кабинета")
	broker := flag.String("broker", "", "MQTT вместо выданного сервером: tcp://localhost:1883 или ssl://localhost:8883")
	insecure := flag.Bool("insecure", false, "не проверять сертификат брокера (самоподписанный при локальной проверке)")
	flag.Parse()
	if *code == "" {
		fmt.Println("нужен -code: получите его в кабинете на странице «Добавить»")
		os.Exit(2)
	}

	// 1. Регистрация — тот же запрос, что делает прошивка (docs/API.md).
	body, _ := json.Marshal(map[string]string{
		"device_id": *id, "device_key": *key, "pair_code": *code, "fw": "9.9.9-fake",
	})
	resp, err := http.Post(*server+"/api/provision", "application/json", bytes.NewReader(body))
	if err != nil {
		slog.Error("provision", "err", err)
		os.Exit(1)
	}
	var cred struct {
		User  string `json:"mqtt_user"`
		Pass  string `json:"mqtt_pass"`
		Host  string `json:"mqtt_host"`
		Port  int    `json:"mqtt_port"`
		Error string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&cred)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		slog.Error("provision failed", "status", resp.StatusCode, "error", cred.Error)
		os.Exit(1)
	}
	slog.Info("provisioned", "user", cred.User, "host", cred.Host, "port", cred.Port)

	// 2. MQTT, как в прошивке: LWT online=0, затем online=1, state, info.
	url := *broker
	if url == "" {
		// как прошивка: порт 8883 — это MQTT поверх TLS
		scheme := "tcp"
		if cred.Port == 8883 {
			scheme = "ssl"
		}
		url = fmt.Sprintf("%s://%s:%d", scheme, cred.Host, cred.Port)
	}
	base := "pcpower/" + *id
	var mu sync.Mutex
	pcOn := false

	opts := mqtt.NewClientOptions().AddBroker(url).SetClientID(*id).
		SetUsername(cred.User).SetPassword(cred.Pass).
		SetKeepAlive(30*time.Second).SetWill(base+"/online", "0", 1, true).
		SetTLSConfig(&tls.Config{InsecureSkipVerify: *insecure})
	var c mqtt.Client
	pubState := func() {
		mu.Lock()
		s := map[bool]string{true: "on", false: "off"}[pcOn]
		mu.Unlock()
		c.Publish(base+"/state", 0, true, s)
	}
	pubInfo := func() {
		c.Publish(base+"/info", 0, true, `{"fw":"9.9.9-fake","ip":"192.168.1.99","rssi":-58}`)
	}
	press := func(d time.Duration, on bool) {
		go func() {
			time.Sleep(d) // «ПК загружается / выключается»
			mu.Lock()
			pcOn = on
			mu.Unlock()
			pubState()
		}()
	}
	opts.SetOnConnectHandler(func(cl mqtt.Client) {
		cl.Publish(base+"/online", 0, true, "1")
		cl.Subscribe(base+"/cmd", 1, func(_ mqtt.Client, m mqtt.Message) {
			cmd := strings.ToUpper(strings.TrimSpace(string(m.Payload())))
			slog.Info("command", "cmd", cmd)
			mu.Lock()
			on := pcOn
			mu.Unlock()
			switch {
			case cmd == "ON" && !on:
				press(2*time.Second, true)
			case cmd == "OFF" && on:
				press(2*time.Second, false)
			case cmd == "FORCE_OFF" && on:
				press(6*time.Second, false)
			case cmd == "PING":
				pubState()
				pubInfo()
			default:
				pubState()
			}
		})
		pubState()
		pubInfo()
	})
	c = mqtt.NewClient(opts)
	if t := c.Connect(); t.Wait() && t.Error() != nil {
		slog.Error("mqtt", "err", t.Error())
		os.Exit(1)
	}
	slog.Info("fake PC is running; Ctrl+C to stop (сервер увидит «потеряло связь»)")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	// Выходим без DISCONNECT: брокер сам опубликует LWT online=0,
	// как если бы у платы пропало питание.
	os.Exit(0)
}
