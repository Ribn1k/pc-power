package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"pcpower/internal/store"
)

// ================= Мониторинг =================

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ok := s.mq.Connected()
	code := http.StatusOK
	if !ok {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"ok": ok, "mqtt": ok, "devices_online": s.mq.OnlineCount()})
}

// ================= Регистрация устройства =================
// Формат запроса и ответов тот же, что у старого bot.py (docs/API.md),
// поэтому прошивку менять не нужно.

var (
	deviceIDRe  = regexp.MustCompile(`^pc-[0-9a-f]{12}$`)
	deviceKeyRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	pairCodeRe  = regexp.MustCompile(`^\d{6}$`)
)

func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	fail := func(code int, e string) {
		writeJSON(w, code, map[string]string{"error": e})
	}
	if s.limit.blocked(ip) {
		fail(http.StatusTooManyRequests, "too_many_attempts")
		return
	}

	var req struct {
		DeviceID  string `json:"device_id"`
		DeviceKey string `json:"device_key"`
		PairCode  string `json:"pair_code"`
		FW        string `json:"fw"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.limit.fail(ip)
		fail(http.StatusBadRequest, "bad_request")
		return
	}
	req.PairCode = strings.TrimSpace(req.PairCode)
	if len(req.FW) > 16 {
		req.FW = req.FW[:16]
	}
	if !deviceIDRe.MatchString(req.DeviceID) || !deviceKeyRe.MatchString(req.DeviceKey) || !pairCodeRe.MatchString(req.PairCode) {
		s.limit.fail(ip)
		fail(http.StatusBadRequest, "bad_request")
		return
	}

	owner, err := s.st.TakePairCode(req.PairCode)
	if errors.Is(err, store.ErrNotFound) {
		s.limit.fail(ip)
		slog.Info("provision: bad code", "device", req.DeviceID, "ip", ip)
		fail(http.StatusForbidden, "bad_code")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}

	keyHash := store.HashToken(req.DeviceKey)
	existing, err := s.st.Device(req.DeviceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, err)
		return
	}
	// ConstantTimeCompare — сравнение без утечки по времени ответа
	if existing != nil && subtle.ConstantTimeCompare([]byte(existing.KeyHash), []byte(keyHash)) != 1 {
		s.limit.fail(ip)
		slog.Warn("provision: key mismatch", "device", req.DeviceID, "ip", ip)
		fail(http.StatusForbidden, "key_mismatch")
		return
	}

	password := store.RandomToken(24)
	if err := s.mq.CreateDeviceAccount(req.DeviceID, password); err != nil {
		slog.Error("provision: broker error", "device", req.DeviceID, "err", err)
		fail(http.StatusServiceUnavailable, "broker_error")
		return
	}
	if err := s.st.SaveDevice(req.DeviceID, owner, keyHash, req.FW); err != nil {
		s.serverError(w, err)
		return
	}
	s.st.AddEvent(req.DeviceID, store.EvPaired, "Устройство привязано к аккаунту")
	// Пароль устройства в лог не пишем.
	slog.Info("provision: ok", "device", req.DeviceID, "owner", owner)

	writeJSON(w, http.StatusOK, map[string]any{
		"mqtt_user": req.DeviceID,
		"mqtt_pass": password,
		"mqtt_host": s.cfg.PublicMQTTHost,
		"mqtt_port": s.cfg.PublicMQTTPort,
	})
}

// ================= Файлы прошивки =================

// У каждого чипа своя папка: /fw/esp32c3/manifest.json, /fw/esp32c3/pc_power-2.4.0.bin.
// Прошивка запрашивает манифест своего чипа (CONFIG_IDF_TARGET).
var (
	fwChipRe = regexp.MustCompile(`^esp32[a-z0-9]*$`)
	fwFileRe = regexp.MustCompile(`^(manifest\.json|pc_power-\d+\.\d+\.\d+\.bin)$`)
)

func (s *Server) handleFirmwareFile(w http.ResponseWriter, r *http.Request) {
	chip, name := r.PathValue("chip"), r.PathValue("file")
	// только известные имена — никаких ../
	if !fwChipRe.MatchString(chip) || !fwFileRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	if name == "manifest.json" {
		w.Header().Set("Cache-Control", "no-store")
	}
	http.ServeFile(w, r, filepath.Join(s.cfg.FWDir, chip, name))
}

// ================= API v1 для скриптов и агентов =================
//
//   curl -H "Authorization: Bearer pcp_..." https://host:8443/api/v1/devices
//   curl -X POST -H "Authorization: Bearer pcp_..." https://host:8443/api/v1/devices/pc-…/on
//
// Токены создаются в кабинете: Настройки → API-токены.

func (s *Server) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := s.clientIP(r)
		if s.limit.blocked(ip) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_attempts"})
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var u *store.User
		if ok {
			u, _ = s.st.UserByAPIToken(strings.TrimSpace(token))
		}
		if u == nil {
			s.limit.fail(ip)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	}
}

func (s *Server) apiDevices(w http.ResponseWriter, r *http.Request) {
	views, err := s.userViews(userFrom(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	if views == nil {
		views = []deviceView{}
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) apiDevice(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, s.view(d))
}

func (s *Server) apiCommand(w http.ResponseWriter, r *http.Request) {
	d, err := s.ownDevice(r, userFrom(r))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	code, msg := s.runCommand(d, r.PathValue("action"), "API")
	writeJSON(w, code, map[string]any{"ok": code < 400, "message": msg, "device": s.view(d)})
}
