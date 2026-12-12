package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"pcpower/internal/broker"
	"pcpower/internal/store"
)

// deviceView — всё, что нужно шаблону и JSON про одно устройство:
// данные из базы + живое состояние из MQTT.
type deviceView struct {
	ID     string `json:"id"`
	Short  string `json:"short"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	State  string `json:"state"` // on / off / ""
	FW     string `json:"fw"`
	IP     string `json:"ip"`
	RSSI   int    `json:"rssi"`
	OTA    string `json:"ota"`
}

func (s *Server) view(d *store.Device) deviceView {
	st := s.mq.Status(d.ID)
	fw := st.Info.FW
	if fw == "" {
		fw = d.FW
	}
	return deviceView{
		ID: d.ID, Short: strings.ToUpper(d.ID[len(d.ID)-6:]), Name: d.Name,
		Online: st.Online, State: st.State, FW: fw, IP: st.Info.IP, RSSI: st.Info.RSSI, OTA: st.Info.OTA,
	}
}

func (s *Server) userViews(u *store.User) ([]deviceView, error) {
	list, err := s.st.UserDevices(u.ID)
	if err != nil {
		return nil, err
	}
	views := make([]deviceView, len(list))
	for i, d := range list {
		views[i] = s.view(d)
	}
	return views, nil
}

// ================= Дашборд =================

type dashboardData struct {
	Devices           []deviceView
	Total, Online, On int
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	views, err := s.userViews(userFrom(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	data := dashboardData{Devices: views, Total: len(views)}
	for _, v := range views {
		if v.Online {
			data.Online++
		}
		if v.Online && v.State == "on" {
			data.On++
		}
	}
	s.render(w, r, "dashboard", page{Title: "Устройства", Active: "devices", Data: data})
}

// handleUIDevices — JSON для живого обновления статусов на странице (app.js).
func (s *Server) handleUIDevices(w http.ResponseWriter, r *http.Request) {
	views, err := s.userViews(userFrom(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	if views == nil {
		views = []deviceView{} // чтобы в JSON был [], а не null
	}
	writeJSON(w, http.StatusOK, views)
}

// ================= Страница устройства =================

type devicePageData struct {
	Dev    deviceView
	Events []store.Event
}

func (s *Server) handleDevicePage(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	events, err := s.st.Events(d.ID, 200)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "device", page{Title: d.Name, Active: "devices",
		Data: devicePageData{Dev: s.view(d), Events: events}})
}

// ================= Команды =================

type action struct{ cmd, label string }

var actions = map[string]action{
	"on":        {"ON", "Включить"},
	"off":       {"OFF", "Выключить"},
	"force-off": {"FORCE_OFF", "Принудительно выключить"},
	"ping":      {"PING", "Проверить связь"},
}

// runCommand — общая логика для сайта и API. Возвращает HTTP-код и текст для человека.
func (s *Server) runCommand(d *store.Device, name, source string) (int, string) {
	a, ok := actions[name]
	if !ok {
		return http.StatusBadRequest, "Неизвестная команда"
	}
	st := s.mq.Status(d.ID)
	if !st.Online {
		return http.StatusConflict, "Устройство не в сети"
	}
	// Как в боте: не жмём кнопку, если ПК уже в нужном состоянии —
	// иначе «Включить» на включённом ПК его бы выключило.
	if name == "on" && st.State == "on" {
		return http.StatusOK, "ПК уже включён"
	}
	if (name == "off" || name == "force-off") && st.State == "off" {
		return http.StatusOK, "ПК уже выключен"
	}
	if err := s.mq.Command(d.ID, a.cmd); err != nil {
		slog.Error("command", "device", d.ID, "err", err)
		return http.StatusServiceUnavailable, "Сервер временно недоступен"
	}
	if name != "ping" {
		s.st.AddEvent(d.ID, store.EvCommand, fmt.Sprintf("Команда «%s» (%s)", a.label, source))
	}
	return http.StatusAccepted, "Команда «" + a.label + "» отправлена"
}

func (s *Server) handleDeviceCmd(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	code, msg := s.runCommand(d, r.FormValue("action"), "сайт")
	kind := "ok"
	if code >= 400 {
		kind = "error"
	}
	back := r.FormValue("back")
	if back != "/" {
		back = "/devices/" + d.ID
	}
	s.redirect(w, r, back, kind, msg)
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > 40 {
		s.redirect(w, r, "/devices/"+d.ID, "error", "Название: от 1 до 40 символов")
		return
	}
	if err := s.st.Rename(d.ID, name); err != nil {
		s.serverError(w, err)
		return
	}
	s.redirect(w, r, "/devices/"+d.ID, "ok", "Переименовано")
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.mq.DeleteDeviceAccount(d.ID); err != nil {
		slog.Error("delete account", "device", d.ID, "err", err)
		s.redirect(w, r, "/devices/"+d.ID, "error", "Сервер временно недоступен, попробуйте позже")
		return
	}
	if err := s.st.DeleteDevice(d.ID); err != nil {
		s.serverError(w, err)
		return
	}
	s.mq.Forget(d.ID)
	s.redirect(w, r, "/", "ok", "Устройство «"+d.Name+"» удалено. Оно само перейдёт в режим настройки.")
}

// ================= Добавление =================

type addData struct {
	Code    string
	Expires time.Time
	Minutes int
	Known   []string // ID уже имеющихся устройств: по ним JS поймёт, что появилось новое
}

func (s *Server) handleAddPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "add", page{Title: "Добавить устройство", Active: "add",
		Data: addData{Minutes: int(store.PairCodeTTL.Minutes())}})
}

func (s *Server) handleAddCode(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	code, exp, err := s.st.NewPairCode(u.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	list, _ := s.st.UserDevices(u.ID)
	known := make([]string, len(list))
	for i, d := range list {
		known[i] = d.ID
	}
	s.render(w, r, "add", page{Title: "Добавить устройство", Active: "add",
		Data: addData{Code: code, Expires: exp, Minutes: int(store.PairCodeTTL.Minutes()), Known: known}})
}

// ================= События от устройств =================

// onDeviceChange вызывается из MQTT-клиента: пишет журнал и обновляет версию прошивки.
// Сюда же позже добавятся уведомления в Telegram — по видам событий, которые
// пользователь сам выберет в настройках.
func (s *Server) onDeviceChange(c broker.Change) {
	d, err := s.st.Device(c.DeviceID)
	if errors.Is(err, store.ErrNotFound) {
		return // чужое или удалённое устройство
	}
	if err != nil {
		slog.Error("device change", "err", err)
		return
	}
	if c.Kind == "info" && c.Info.FW != "" && c.Info.FW != d.FW {
		fw := c.Info.FW
		if len(fw) > 16 {
			fw = fw[:16]
		}
		s.st.SetFW(d.ID, fw)
	}
	if !c.Live {
		return
	}
	var kind, text string
	switch {
	case c.Kind == "state" && c.New == "on":
		kind, text = store.EvPCOn, "ПК включился"
	case c.Kind == "state" && c.New == "off":
		kind, text = store.EvPCOff, "ПК выключился"
	case c.Kind == "online" && c.New == "1":
		kind, text = store.EvOnline, "Устройство на связи"
	case c.Kind == "online":
		kind, text = store.EvOffline, "Устройство потеряло связь"
	case c.Kind == "info" && c.New != "":
		kind, text = store.EvOTA, "Обновление: "+c.New
	default:
		return
	}
	if err := s.st.AddEvent(d.ID, kind, text); err != nil {
		slog.Error("add event", "err", err)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}
