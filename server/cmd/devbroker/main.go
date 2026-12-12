// devbroker — MQTT-брокер для локальной разработки (вместо Mosquitto).
// Пускает всех без пароля и отвечает «успешно» на команды dynamic security,
// чтобы регистрация устройств работала без настоящего Mosquitto.
//
//	go run ./cmd/devbroker            # слушает :1883
package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

const dynsecTopic = "$CONTROL/dynamic-security/v1"

func main() {
	addr := ":1883"
	if len(os.Args) > 1 {
		addr = os.Args[1]
	}
	s := mqtt.New(&mqtt.Options{InlineClient: true})
	_ = s.AddHook(new(auth.AllowHook), nil) // без проверки логинов
	if err := s.AddListener(listeners.NewTCP(listeners.Config{ID: "tcp", Address: addr})); err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}

	// Эмуляция dynsec: на каждую команду отвечаем без ошибки.
	err := s.Subscribe(dynsecTopic, 1, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
		var req struct {
			Commands []map[string]any `json:"commands"`
		}
		if json.Unmarshal(pk.Payload, &req) != nil {
			return
		}
		var resp []map[string]any
		for _, c := range req.Commands {
			slog.Info("dynsec", "command", c["command"], "user", c["username"])
			resp = append(resp, map[string]any{"command": c["command"], "correlationData": c["correlationData"]})
		}
		b, _ := json.Marshal(map[string]any{"responses": resp})
		_ = s.Publish(dynsecTopic+"/response", b, false, 1)
	})
	if err != nil {
		slog.Error("subscribe", "err", err)
		os.Exit(1)
	}

	go func() {
		if err := s.Serve(); err != nil {
			slog.Error("serve", "err", err)
		}
	}()
	slog.Info("dev MQTT broker", "addr", addr)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	s.Close()
}
