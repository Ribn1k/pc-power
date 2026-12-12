package web

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"pcpower/internal/store"
)

type settingsData struct {
	Telegram    bool   // бот настроен
	TgName      string // привязанный Telegram, пусто — не привязан
	HasPassword bool
	Tokens      []store.APIToken
	NewToken    string // показывается один раз сразу после создания
	BaseURL     string
	Example     string // ID первого устройства для примера curl
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, newToken string) {
	u := userFrom(r)
	tokens, err := s.st.APITokens(u.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	data := settingsData{Telegram: s.tg != nil, HasPassword: hasPassword(u), Tokens: tokens, NewToken: newToken, BaseURL: s.cfg.PublicBaseURL, Example: "pc-xxxxxxxxxxxx"}
	if u.TgChatID.Valid {
		data.TgName = u.TgName
		if data.TgName == "" {
			data.TgName = "привязан"
		}
	}
	if list, _ := s.st.UserDevices(u.ID); len(list) > 0 {
		data.Example = list[0].ID
	}
	s.render(w, r, "settings", page{Title: "Настройки", Active: "settings", Data: data})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.settingsPage(w, r, "")
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	if hasPassword(u) && bcrypt.CompareHashAndPassword([]byte(u.PassHash), []byte(r.FormValue("old"))) != nil {
		s.redirect(w, r, "/settings", "error", "Текущий пароль неверный")
		return
	}
	pass := r.FormValue("new")
	if utf8.RuneCountInString(pass) < 8 {
		s.redirect(w, r, "/settings", "error", "Новый пароль должен быть не короче 8 символов")
		return
	}
	if pass != r.FormValue("new2") {
		s.redirect(w, r, "/settings", "error", "Пароли не совпадают")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if err := s.st.SetPassword(u.ID, string(hash)); err != nil {
		s.serverError(w, err)
		return
	}
	// После смены пароля выкидываем все остальные сессии.
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.st.DeleteOtherSessions(u.ID, c.Value)
	}
	s.redirect(w, r, "/settings", "ok", "Пароль изменён, остальные сеансы завершены")
}

func (s *Server) handleTokenCreate(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "Без названия"
	}
	if utf8.RuneCountInString(name) > 40 {
		s.redirect(w, r, "/settings", "error", "Название токена: до 40 символов")
		return
	}
	token, err := s.st.CreateAPIToken(userFrom(r).ID, name)
	if err != nil {
		s.serverError(w, err)
		return
	}
	// Рендерим сразу, без redirect: токен нельзя класть в cookie или URL.
	s.settingsPage(w, r, token)
}

func (s *Server) handleTokenDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("tid"), 10, 64)
	if err := s.st.DeleteAPIToken(userFrom(r).ID, id); err != nil {
		s.serverError(w, err)
		return
	}
	s.redirect(w, r, "/settings", "ok", "Токен удалён")
}
