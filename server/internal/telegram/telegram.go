// Package telegram — минимальный клиент Telegram Bot API на net/http.
//
// Bot API — это обычные HTTPS-запросы: POST https://api.telegram.org/bot<токен>/<метод>
// с JSON в теле, ответ {"ok": true, "result": ...}. Новые сообщения забираем
// «длинным опросом» (getUpdates с timeout): запрос висит, пока не придёт событие
// или не пройдёт timeout секунд. Вебхук не нужен — серверу не надо быть доступным
// для Telegram, и не нужны отдельные порты.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

type Bot struct {
	token    string
	http     *http.Client
	Username string // имя бота без @, нужно для ссылок t.me/<имя>?start=...
}

// New проверяет токен (getMe) и узнаёт имя бота.
func New(ctx context.Context, token string) (*Bot, error) {
	b := &Bot{token: token, http: &http.Client{Timeout: 60 * time.Second}}
	var me User
	if err := b.call(ctx, "getMe", nil, &me); err != nil {
		return nil, fmt.Errorf("getMe: %w", err)
	}
	b.Username = me.Username
	return b, nil
}

// ================= Типы (только нужные поля) =================

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

// Name — как показывать человека: @username или имя.
func (u User) Name() string {
	if u.Username != "" {
		return "@" + u.Username
	}
	return u.FirstName
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private, group, ...
}

type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// Button — кнопка под сообщением: либо отправляет боту Data, либо открывает URL.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Keyboard — ряды кнопок.
type Keyboard [][]Button

// ================= Вызовы =================

func (b *Bot) call(ctx context.Context, method string, params any, out any) error {
	body, _ := json.Marshal(params)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.telegram.org/bot"+b.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		// в тексте ошибки net/http есть URL с токеном — не пишем его в логи
		return errors.New(method + ": request failed")
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("%s: bad response: %w", method, err)
	}
	if !r.OK {
		return fmt.Errorf("%s: %s", method, r.Description)
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (b *Bot) Send(ctx context.Context, chatID int64, text string, kb Keyboard) error {
	p := map[string]any{"chat_id": chatID, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true}}
	if kb != nil {
		p["reply_markup"] = map[string]any{"inline_keyboard": kb}
	}
	return b.call(ctx, "sendMessage", p, nil)
}

// Edit меняет текст сообщения и убирает кнопки.
func (b *Bot) Edit(ctx context.Context, chatID, messageID int64, text string) error {
	return b.call(ctx, "editMessageText", map[string]any{
		"chat_id": chatID, "message_id": messageID, "text": text, "parse_mode": "HTML",
	}, nil)
}

// Answer — ответ на нажатие кнопки (иначе у кнопки крутятся «часики»).
func (b *Bot) Answer(ctx context.Context, callbackID, text string) error {
	return b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID, "text": text}, nil)
}

// Run забирает обновления, пока не отменят ctx, и передаёт их handle по одному.
func (b *Bot) Run(ctx context.Context, handle func(context.Context, Update)) {
	var offset int64
	for ctx.Err() == nil {
		var updates []Update
		err := b.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 30,
			"allowed_updates": []string{"message", "callback_query"},
		}, &updates)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("telegram", "err", err)
				time.Sleep(5 * time.Second)
			}
			continue
		}
		for _, u := range updates {
			// offset = последний + 1: Telegram больше не пришлёт уже обработанное
			offset = u.UpdateID + 1
			handle(ctx, u)
		}
	}
}
