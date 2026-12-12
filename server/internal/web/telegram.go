package web

// Вход и привязка через Telegram без виджета (не нужен /setdomain у BotFather):
//
//  1. Сайт создаёт одноразовый токен, кладёт его в cookie браузера и показывает
//     ссылку t.me/<бот>?start=<токен>.
//  2. Человек открывает бота и жмёт «Старт» — бот получает /start <токен>
//     и спрашивает: «Войти на сайт?» с кнопками «Войти» / «Отмена».
//  3. После «Войти» бот отмечает токен подтверждённым и запоминает Telegram ID.
//  4. Страница в браузере раз в 2 секунды спрашивает /auth/telegram/status;
//     увидев подтверждение, сервер выдаёт сессию — но только браузеру с той же
//     cookie. Чужую ссылку подсунуть бесполезно: войдёт тот, кто начал вход.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"pcpower/internal/store"
	"pcpower/internal/telegram"
)

const tgCookie = "pcp_tg"

// AttachTelegram включает вход через Telegram и запускает бота.
func (s *Server) AttachTelegram(ctx context.Context, b *telegram.Bot) {
	s.tg = b
	go b.Run(ctx, s.onTelegram)
	slog.Info("telegram bot started", "username", b.Username)
}

func (s *Server) siteHost() string {
	h := strings.TrimPrefix(strings.TrimPrefix(s.cfg.PublicBaseURL, "https://"), "http://")
	return strings.TrimSuffix(h, "/")
}

// ================= Сайт =================

type tgWaitData struct {
	Link    string // https://t.me/<бот>?start=<токен>
	Purpose string // login | link
}

// startTgAuth создаёт токен, кладёт его в cookie и показывает страницу ожидания.
func (s *Server) startTgAuth(w http.ResponseWriter, r *http.Request, purpose string, userID int64) {
	if s.tg == nil {
		http.NotFound(w, r)
		return
	}
	token, err := s.st.NewTgAuth(purpose, userID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: tgCookie, Value: token, Path: "/auth/telegram",
		MaxAge: int(store.TgAuthTTL.Seconds()), HttpOnly: true,
		Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
	data := tgWaitData{Link: "https://t.me/" + s.tg.Username + "?start=" + token, Purpose: purpose}
	if purpose == "login" {
		s.render(w, r, "auth_telegram", page{Title: "Вход через Telegram", Data: data})
	} else {
		s.render(w, r, "telegram_link", page{Title: "Привязка Telegram", Active: "settings", Data: data})
	}
}

func (s *Server) handleTgLogin(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	s.startTgAuth(w, r, "login", 0)
}

func (s *Server) handleTgLink(w http.ResponseWriter, r *http.Request) {
	s.startTgAuth(w, r, "link", userFrom(r).ID)
}

func (s *Server) handleTgUnlink(w http.ResponseWriter, r *http.Request) {
	if err := s.st.SetTelegram(userFrom(r).ID, 0, ""); err != nil {
		s.serverError(w, err)
		return
	}
	s.redirect(w, r, "/settings", "ok", "Telegram отвязан")
}

// handleTgStatus — опрос со страницы ожидания. Ответ: {"state": ..., "redirect": ...}.
func (s *Server) handleTgStatus(w http.ResponseWriter, r *http.Request) {
	reply := func(state, redirect string) {
		writeJSON(w, http.StatusOK, map[string]string{"state": state, "redirect": redirect})
	}
	c, err := r.Cookie(tgCookie)
	if err != nil {
		reply("expired", "")
		return
	}
	a, err := s.st.GetTgAuth(c.Value)
	if err != nil {
		reply("expired", "")
		return
	}
	switch a.Status {
	case "pending":
		reply("pending", "")
		return
	case "cancelled", "unlinked", "taken":
		s.st.DeleteTgAuth(c.Value)
		reply(a.Status, "")
		return
	}
	// confirmed
	s.st.DeleteTgAuth(c.Value) // одноразовый
	http.SetCookie(w, &http.Cookie{Name: tgCookie, Path: "/auth/telegram", MaxAge: -1})
	if a.Purpose == "link" {
		s.flash(w, "ok", "Telegram "+a.TgName+" привязан")
		reply("done", "/settings")
		return
	}
	u, err := s.st.UserByTelegram(a.ChatID.Int64)
	if errors.Is(err, store.ErrNotFound) && s.cfg.AllowRegister {
		u, err = s.createTelegramUser(a.ChatID.Int64, a.TgName)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			reply("unlinked", "")
			return
		}
		s.serverError(w, err)
		return
	}
	s.syncAdmin(u)
	token, err := s.st.NewSession(u.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.setSession(w, token)
	reply("done", "/")
}

var tgLoginClean = regexp.MustCompile(`[^a-z0-9_.-]`)

// createTelegramUser — новый аккаунт для входа через Telegram (если регистрация открыта).
// Пароля нет: при желании его можно задать в настройках.
func (s *Server) createTelegramUser(chatID int64, name string) (*store.User, error) {
	base := tgLoginClean.ReplaceAllString(strings.ToLower(strings.TrimPrefix(name, "@")), "")
	if len(base) < 3 || !strings.HasPrefix(name, "@") {
		base = fmt.Sprintf("tg%d", chatID)
	}
	login := base
	for i := 2; ; i++ {
		u, err := s.st.CreateUser(login, "", false)
		if errors.Is(err, store.ErrLoginTaken) && i < 100 {
			login = fmt.Sprintf("%s%d", base, i)
			continue
		}
		if err != nil {
			return nil, err
		}
		return u, s.st.SetTelegram(u.ID, chatID, name)
	}
}

// ================= Бот =================

func (s *Server) onTelegram(ctx context.Context, u telegram.Update) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	switch {
	case u.Message != nil && u.Message.From != nil && u.Message.Chat.Type == "private":
		s.tgMessage(ctx, u.Message)
	case u.CallbackQuery != nil:
		s.tgCallback(ctx, u.CallbackQuery)
	}
}

func (s *Server) tgMessage(ctx context.Context, m *telegram.Message) {
	chat := m.Chat.ID
	payload, isStart := strings.CutPrefix(m.Text, "/start")
	payload = strings.TrimSpace(payload)
	site := s.siteHost()

	if !isStart || payload == "" {
		text := fmt.Sprintf("Это бот <b>PC Power</b>. Управлять компьютерами можно на сайте %s.\n\n"+
			"Скоро здесь появятся кнопки «Включить / Выключить» и уведомления.", html.EscapeString(site))
		if u, err := s.st.UserByTelegram(m.From.ID); err == nil {
			text += "\n\nВаш аккаунт: <b>" + html.EscapeString(u.Login) + "</b>"
		}
		s.tgSend(ctx, chat, text, nil)
		return
	}

	a, err := s.st.GetTgAuth(payload)
	if err != nil || a.Status != "pending" {
		s.tgSend(ctx, chat, "Ссылка устарела. Начните вход на сайте заново.", nil)
		return
	}
	kb := telegram.Keyboard{{
		{Text: "✅ Да", Data: "ok:" + payload},
		{Text: "Отмена", Data: "no:" + payload},
	}}
	switch a.Purpose {
	case "login":
		u, err := s.st.UserByTelegram(m.From.ID)
		if err != nil && !s.cfg.AllowRegister {
			s.st.FinishTgAuth(payload, "unlinked", m.From.ID, m.From.Name())
			s.tgSend(ctx, chat, "Этот Telegram не привязан ни к одному аккаунту на "+html.EscapeString(site)+
				".\n\nВойдите на сайте по логину и паролю и привяжите Telegram в «Настройках».", nil)
			return
		}
		who := "новый аккаунт"
		if u != nil {
			who = "<b>" + html.EscapeString(u.Login) + "</b>"
		}
		s.tgSend(ctx, chat, fmt.Sprintf("Войти на сайт %s как %s?\n\n"+
			"Нажимайте «Да», только если вход начали вы сами.", html.EscapeString(site), who), kb)
	case "link":
		u, err := s.st.UserByID(a.UserID.Int64)
		if err != nil {
			s.tgSend(ctx, chat, "Ссылка устарела. Начните заново в настройках на сайте.", nil)
			return
		}
		s.tgSend(ctx, chat, fmt.Sprintf("Привязать этот Telegram к аккаунту <b>%s</b> на %s?\n\n"+
			"После этого в аккаунт можно будет входить через Telegram.",
			html.EscapeString(u.Login), html.EscapeString(site)), kb)
	}
}

func (s *Server) tgCallback(ctx context.Context, q *telegram.CallbackQuery) {
	act, token, ok := strings.Cut(q.Data, ":")
	if !ok || q.Message == nil {
		s.tg.Answer(ctx, q.ID, "")
		return
	}
	done := func(text string) {
		s.tg.Answer(ctx, q.ID, "")
		if err := s.tg.Edit(ctx, q.Message.Chat.ID, q.Message.MessageID, text); err != nil {
			slog.Warn("telegram edit", "err", err)
		}
	}
	a, err := s.st.GetTgAuth(token)
	if err != nil || a.Status != "pending" {
		done("Ссылка устарела. Начните заново на сайте.")
		return
	}
	from := q.From
	if act != "ok" {
		s.st.FinishTgAuth(token, "cancelled", from.ID, from.Name())
		done("Отменено.")
		return
	}
	if a.Purpose == "link" {
		err := s.st.SetTelegram(a.UserID.Int64, from.ID, from.Name())
		if errors.Is(err, store.ErrTelegramTaken) {
			s.st.FinishTgAuth(token, "taken", from.ID, from.Name())
			done("Этот Telegram уже привязан к другому аккаунту.")
			return
		}
		if err != nil {
			slog.Error("telegram link", "err", err)
			done("Ошибка на сервере, попробуйте ещё раз.")
			return
		}
		s.st.FinishTgAuth(token, "confirmed", from.ID, from.Name())
		done("✅ Telegram привязан. Вернитесь в браузер.")
		return
	}
	s.st.FinishTgAuth(token, "confirmed", from.ID, from.Name())
	done("✅ Готово — вернитесь в браузер, вход выполнится сам.")
}

func (s *Server) tgSend(ctx context.Context, chat int64, text string, kb telegram.Keyboard) {
	if err := s.tg.Send(ctx, chat, text, kb); err != nil {
		slog.Warn("telegram send", "err", err)
	}
}

// hasPassword — у аккаунтов, созданных через Telegram, пароля нет.
func hasPassword(u *store.User) bool { return u.PassHash != "" }
