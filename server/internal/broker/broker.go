// Package broker — связь с Mosquitto: состояние устройств, команды им и
// управление учётками устройств через плагин dynamic security.
//
// Топики устройства (протокол не меняется, см. docs/API.md):
//
//	pcpower/<id>/cmd     <- ON | OFF | FORCE_OFF | PING | OTA
//	pcpower/<id>/state   -> on | off                   (retained)
//	pcpower/<id>/online  -> 1 | 0 (LWT)                (retained)
//	pcpower/<id>/info    -> {"fw","ip","rssi","ota"}   (retained)
package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

const (
	Root           = "pcpower"
	dynsecTopic    = "$CONTROL/dynamic-security/v1"
	dynsecResponse = dynsecTopic + "/response"
	timeout        = 10 * time.Second
)

// Info — то, что устройство публикует в pcpower/<id>/info.
type Info struct {
	FW   string `json:"fw"`
	IP   string `json:"ip"`
	RSSI int    `json:"rssi"`
	OTA  string `json:"ota"`
}

// Status — последнее известное состояние устройства.
type Status struct {
	Online bool   // плата на связи с брокером
	State  string // "on", "off" или "" (неизвестно)
	Info   Info
}

// Change — новое сообщение от устройства.
type Change struct {
	DeviceID string
	Kind     string // "state", "online", "info"
	Old, New string // для info — поле ota
	Info     Info
	// Live — настоящее изменение: не retained-копия при подключении и
	// значение действительно поменялось. Только такие пишем в журнал.
	Live bool
}

type Client struct {
	c mqtt.Client

	mu      sync.RWMutex
	status  map[string]*Status
	pending map[string]chan dynsecResult

	role string

	// OnChange вызывается на каждое сообщение state/online/info. Задаётся до Connect.
	OnChange func(Change)
}

type Config struct {
	URL, User, Pass, ClientID string
	// Role — роль учётки сервера в dynamic security. Если задана, сервер при
	// подключении сам выдаёт ей права на топики pcpower/... (команда
	// "mosquitto_ctrl dynsec init" создаёт админа без них). Пусто — не трогать.
	Role string
}

func New(cfg Config) *Client {
	b := &Client{
		status:  map[string]*Status{},
		pending: map[string]chan dynsecResult{},
		role:    cfg.Role,
	}
	opts := mqtt.NewClientOptions().
		AddBroker(cfg.URL).
		SetClientID(cfg.ClientID).
		SetUsername(cfg.User).
		SetPassword(cfg.Pass).
		SetAutoReconnect(true).
		SetConnectRetry(true). // если брокер недоступен при старте — пробовать снова
		SetConnectRetryInterval(5 * time.Second).
		SetMaxReconnectInterval(30 * time.Second).
		SetOnConnectHandler(b.onConnect).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			slog.Warn("MQTT disconnected", "err", err)
		})
	b.c = mqtt.NewClient(opts)
	return b
}

// Connect запускает подключение в фоне и сразу возвращается.
func (b *Client) Connect() { b.c.Connect() }

func (b *Client) Close() { b.c.Disconnect(500) }

func (b *Client) Connected() bool { return b.c.IsConnectionOpen() }

// onConnect подписывается заново после каждого (пере)подключения.
// Брокер сразу пришлёт retained-сообщения — так мы узнаём текущее состояние.
//
// paho вызывает его в отдельной горутине, поэтому здесь можно ждать ответы dynsec.
func (b *Client) onConnect(c mqtt.Client) {
	slog.Info("MQTT connected")
	// Сначала ответы dynsec: они нужны, чтобы выдать себе права.
	if t := c.Subscribe(dynsecResponse, 1, b.onMessage); t.WaitTimeout(timeout) && t.Error() != nil {
		slog.Error("MQTT subscribe failed", "topic", dynsecResponse, "err", t.Error())
	}
	if b.role != "" {
		b.ensureServerACLs()
	}
	subs := map[string]byte{
		Root + "/+/state":  1,
		Root + "/+/online": 1,
		Root + "/+/info":   1,
	}
	if t := c.SubscribeMultiple(subs, b.onMessage); t.WaitTimeout(timeout) && t.Error() != nil {
		slog.Error("MQTT subscribe failed", "err", t.Error())
	}
}

// ensureServerACLs добавляет роли сервера права: слать команды устройствам и
// читать их состояние. Если право уже есть, Mosquitto ответит ошибкой — это нормально.
// Когда права действительно добавились (самый первый запуск), Mosquitto один раз
// отключит нас («administrative action») — paho сразу переподключится уже с ними.
func (b *Client) ensureServerACLs() {
	acls := []struct{ typ, topic string }{
		{"publishClientSend", Root + "/+/cmd"},
		{"subscribePattern", Root + "/#"},
		{"publishClientReceive", Root + "/#"},
	}
	cmds := make([]map[string]any, len(acls))
	for i, a := range acls {
		cmds[i] = map[string]any{"command": "addRoleACL", "rolename": b.role,
			"acltype": a.typ, "topic": a.topic, "allow": true, "priority": 0}
	}
	res, err := b.dynsec(cmds)
	if err != nil {
		slog.Error("MQTT: could not grant server ACLs", "role", b.role, "err", err)
		return
	}
	for _, r := range res {
		if r.Error != "" && !strings.Contains(strings.ToLower(r.Error), "already exists") {
			slog.Warn("MQTT: addRoleACL", "role", b.role, "err", r.Error)
		}
	}
}

func (b *Client) onMessage(_ mqtt.Client, m mqtt.Message) {
	topic, payload := m.Topic(), string(m.Payload())
	if topic == dynsecResponse {
		b.onDynsec(m.Payload())
		return
	}
	parts := strings.Split(topic, "/")
	if len(parts) != 3 || parts[0] != Root {
		return
	}
	id, kind := parts[1], parts[2]

	b.mu.Lock()
	st := b.status[id]
	if st == nil {
		st = &Status{}
		b.status[id] = st
	}
	ch := Change{DeviceID: id, Kind: kind}
	known := true // было ли у нас значение до этого сообщения
	switch kind {
	case "state":
		ch.Old, ch.New = st.State, payload
		known = st.State != ""
		st.State = payload
	case "online":
		ch.Old, ch.New = boolStr(st.Online), payload
		st.Online = payload == "1"
	case "info":
		var info Info
		if json.Unmarshal(m.Payload(), &info) != nil {
			b.mu.Unlock()
			return
		}
		ch.Old, ch.New = st.Info.OTA, info.OTA
		known = st.Info.FW != ""
		ch.Info = info
		st.Info = info
	}
	b.mu.Unlock()

	// retained-сообщения приходят при каждом подключении — это не событие
	ch.Live = !m.Retained() && known && ch.Old != ch.New
	if b.OnChange != nil {
		b.OnChange(ch)
	}
}

func boolStr(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// Status возвращает копию состояния устройства.
func (b *Client) Status(id string) Status {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if st := b.status[id]; st != nil {
		return *st
	}
	return Status{}
}

func (b *Client) OnlineCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	n := 0
	for _, st := range b.status {
		if st.Online {
			n++
		}
	}
	return n
}

// Forget убирает устройство из кэша (после удаления).
func (b *Client) Forget(id string) {
	b.mu.Lock()
	delete(b.status, id)
	b.mu.Unlock()
}

var ErrNotConnected = errors.New("mqtt is not connected")

func (b *Client) publish(topic, payload string) error {
	if !b.Connected() {
		return ErrNotConnected
	}
	t := b.c.Publish(topic, 1, false, payload)
	if !t.WaitTimeout(timeout) {
		return errors.New("mqtt publish timeout")
	}
	return t.Error()
}

// Command отправляет команду устройству: ON, OFF, FORCE_OFF, PING, OTA.
func (b *Client) Command(id, cmd string) error {
	return b.publish(fmt.Sprintf("%s/%s/cmd", Root, id), cmd)
}

// ================= Dynamic security =================
//
// Плагину Mosquitto отправляется JSON с командами в $CONTROL/dynamic-security/v1,
// ответ приходит в .../response. Ответы сопоставляем по correlationData.

type dynsecResult struct {
	Command string `json:"command"`
	Error   string `json:"error"`
	Corr    string `json:"correlationData"`
}

func (b *Client) onDynsec(payload []byte) {
	var resp struct {
		Responses []dynsecResult `json:"responses"`
	}
	if json.Unmarshal(payload, &resp) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range resp.Responses {
		if ch, ok := b.pending[r.Corr]; ok {
			ch <- r // канал буферизован, не заблокирует
			delete(b.pending, r.Corr)
		}
	}
}

var corrSeq struct {
	sync.Mutex
	n int64
}

func nextCorr() string {
	corrSeq.Lock()
	defer corrSeq.Unlock()
	corrSeq.n++
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), corrSeq.n)
}

func (b *Client) dynsec(cmds []map[string]any) ([]dynsecResult, error) {
	chans := make([]chan dynsecResult, len(cmds))
	b.mu.Lock()
	for i, c := range cmds {
		corr := nextCorr()
		c["correlationData"] = corr
		chans[i] = make(chan dynsecResult, 1)
		b.pending[corr] = chans[i]
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		for _, c := range cmds {
			delete(b.pending, c["correlationData"].(string))
		}
		b.mu.Unlock()
	}()

	body, _ := json.Marshal(map[string]any{"commands": cmds})
	if err := b.publish(dynsecTopic, string(body)); err != nil {
		return nil, err
	}
	results := make([]dynsecResult, len(cmds))
	deadline := time.After(timeout)
	for i, ch := range chans {
		select {
		case results[i] = <-ch:
		case <-deadline:
			return nil, errors.New("dynsec timeout")
		}
	}
	return results, nil
}

func deviceACLs(id string) []map[string]any {
	base := Root + "/" + id
	return []map[string]any{
		{"acltype": "publishClientSend", "topic": base + "/state", "allow": true},
		{"acltype": "publishClientSend", "topic": base + "/online", "allow": true},
		{"acltype": "publishClientSend", "topic": base + "/info", "allow": true},
		{"acltype": "subscribePattern", "topic": base + "/cmd", "allow": true},
	}
}

// CreateDeviceAccount пересоздаёт учётку и роль устройства с доступом только к своим топикам.
func (b *Client) CreateDeviceAccount(id, password string) error {
	role := "dev_" + id
	res, err := b.dynsec([]map[string]any{
		{"command": "deleteClient", "username": id}, // нет такого — не страшно
		{"command": "deleteRole", "rolename": role}, // нет такой — не страшно
		{"command": "createRole", "rolename": role, "acls": deviceACLs(id)},
		{"command": "createClient", "username": id, "password": password,
			"roles": []map[string]any{{"rolename": role}}},
	})
	if err != nil {
		return err
	}
	for _, r := range res[2:] {
		if r.Error != "" {
			return fmt.Errorf("%s failed: %s", r.Command, r.Error)
		}
	}
	return nil
}

// DeleteDeviceAccount удаляет учётку: устройство не сможет войти и само уйдёт в портал настройки.
func (b *Client) DeleteDeviceAccount(id string) error {
	_, err := b.dynsec([]map[string]any{
		{"command": "deleteClient", "username": id},
		{"command": "deleteRole", "rolename": "dev_" + id},
	})
	return err
}
