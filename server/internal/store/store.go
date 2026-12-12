// Package store — всё, что хранится в SQLite: пользователи, сессии, устройства,
// коды привязки, API-токены и журнал событий.
//
// Драйвер modernc.org/sqlite написан на чистом Go (без cgo), поэтому бинарник
// собирается под Linux прямо на Windows: GOOS=linux go build.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // регистрирует драйвер "sqlite" для database/sql
)

// ErrNotFound возвращается, когда запись не найдена (вместо sql.ErrNoRows,
// чтобы остальной код не зависел от database/sql).
var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS users (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    login       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    pass_hash   TEXT NOT NULL,
    is_admin    INTEGER NOT NULL DEFAULT 0,
    tg_chat_id  INTEGER,
    created_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
    token_hash  TEXT PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS devices (
    device_id   TEXT PRIMARY KEY,
    owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    key_hash    TEXT NOT NULL,
    name        TEXT NOT NULL,
    fw          TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pair_codes (
    code        TEXT PRIMARY KEY,
    owner_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         TEXT NOT NULL,
    token_hash   TEXT NOT NULL UNIQUE,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
);
CREATE TABLE IF NOT EXISTS events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id   TEXT NOT NULL,
    ts          INTEGER NOT NULL,
    kind        TEXT NOT NULL,
    text        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_dev_ts ON events(device_id, ts);
-- Вход и привязка через Telegram: сайт выдаёт токен, бот его подтверждает.
CREATE TABLE IF NOT EXISTS tg_auth (
    token_hash  TEXT PRIMARY KEY,
    purpose     TEXT NOT NULL,          -- login | link
    user_id     INTEGER,                -- для link: какой аккаунт привязываем
    chat_id     INTEGER,                -- заполняет бот после подтверждения
    tg_name     TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'pending',  -- pending | confirmed | cancelled
    expires_at  INTEGER NOT NULL
);
`

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	// _pragma — параметры, которые драйвер выполнит при каждом подключении:
	// foreign_keys включает ON DELETE CASCADE, WAL ускоряет запись,
	// busy_timeout ждёт блокировку вместо мгновенной ошибки "database is locked".
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite всё равно пишет в один поток; одно соединение избавляет от блокировок.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate — изменения схемы для уже существующих баз. CREATE TABLE IF NOT EXISTS
// не добавляет колонки в старую таблицу, поэтому их добавляем вручную.
func migrate(db *sql.DB) error {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('users') WHERE name = 'tg_name'`).Scan(&n)
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE users ADD COLUMN tg_name TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// один Telegram — один аккаунт
	_, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS users_tg ON users(tg_chat_id) WHERE tg_chat_id IS NOT NULL`)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Backup делает согласованную копию базы в файл (VACUUM INTO). Работает на
// ходу, не мешая серверу: в режиме WAL чтение не блокирует запись.
func (s *Store) Backup(path string) error {
	_, err := s.db.Exec(`VACUUM INTO ?`, path)
	return err
}

func now() int64 { return time.Now().Unix() }

// HashToken — SHA-256 в hex. В базе храним только хэши сессий и токенов:
// если базу украдут, войти по ним не получится.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// RandomToken — случайная строка из n байт в hex.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand не ломается на нормальной системе
	}
	return hex.EncodeToString(b)
}

// ================= Пользователи =================

type User struct {
	ID        int64
	Login     string
	PassHash  string
	IsAdmin   bool
	TgChatID  sql.NullInt64
	TgName    string // @username или имя в Telegram — для показа в настройках
	CreatedAt int64
}

const userCols = "id, login, pass_hash, is_admin, tg_chat_id, tg_name, created_at"

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Login, &u.PassHash, &u.IsAdmin, &u.TgChatID, &u.TgName, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

// ErrLoginTaken — логин уже занят.
var ErrLoginTaken = errors.New("login taken")

func (s *Store) CreateUser(login, passHash string, isAdmin bool) (*User, error) {
	res, err := s.db.Exec(`INSERT INTO users (login, pass_hash, is_admin, created_at) VALUES (?, ?, ?, ?)`,
		login, passHash, isAdmin, now())
	if err != nil {
		if _, e := s.UserByLogin(login); e == nil {
			return nil, ErrLoginTaken
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(id)
}

func (s *Store) UserByID(id int64) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (s *Store) UserByLogin(login string) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE login = ?`, login))
}

func (s *Store) SetPassword(userID int64, passHash string) error {
	_, err := s.db.Exec(`UPDATE users SET pass_hash = ? WHERE id = ?`, passHash, userID)
	return err
}

func (s *Store) SetAdmin(userID int64, admin bool) error {
	_, err := s.db.Exec(`UPDATE users SET is_admin = ? WHERE id = ?`, admin, userID)
	return err
}

// ================= Сессии =================

const SessionTTL = 30 * 24 * time.Hour

// NewSession создаёт сессию и возвращает токен для cookie (в базе — только хэш).
func (s *Store) NewSession(userID int64) (string, error) {
	token := RandomToken(32)
	_, err := s.db.Exec(`INSERT INTO sessions VALUES (?, ?, ?)`,
		HashToken(token), userID, time.Now().Add(SessionTTL).Unix())
	return token, err
}

func (s *Store) UserBySession(token string) (*User, error) {
	return scanUser(s.db.QueryRow(`
		SELECT `+prefixed("u.", userCols)+` FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`, HashToken(token), now()))
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, HashToken(token))
	return err
}

// DeleteOtherSessions — выйти на всех устройствах, кроме текущего (после смены пароля).
func (s *Store) DeleteOtherSessions(userID int64, keepToken string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, HashToken(keepToken))
	return err
}

// prefixed добавляет префикс таблицы к каждой колонке: "id, login" → "u.id, u.login".
func prefixed(p, cols string) string {
	return p + strings.ReplaceAll(cols, ", ", ", "+p)
}

// ================= Коды привязки =================

const PairCodeTTL = 15 * time.Minute

// NewPairCode выдаёт 6-значный код. Старые коды этого пользователя удаляются:
// действует только последний.
func (s *Store) NewPairCode(ownerID int64) (string, time.Time, error) {
	exp := time.Now().Add(PairCodeTTL)
	if _, err := s.db.Exec(`DELETE FROM pair_codes WHERE expires_at < ? OR owner_id = ?`, now(), ownerID); err != nil {
		return "", exp, err
	}
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", exp, err
		}
		code := fmt.Sprintf("%06d", n.Int64())
		_, err = s.db.Exec(`INSERT INTO pair_codes VALUES (?, ?, ?)`, code, ownerID, exp.Unix())
		if err == nil {
			return code, exp, nil
		}
		// совпал с чужим действующим кодом — пробуем другой
	}
	return "", exp, errors.New("could not generate pair code")
}

// TakePairCode — одноразовый код: удаляется при первой же попытке.
// Возвращает владельца или ErrNotFound, если кода нет или он истёк.
func (s *Store) TakePairCode(code string) (int64, error) {
	var owner, exp int64
	err := s.db.QueryRow(`DELETE FROM pair_codes WHERE code = ? RETURNING owner_id, expires_at`, code).Scan(&owner, &exp)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && exp < now()) {
		return 0, ErrNotFound
	}
	return owner, err
}

// ================= Устройства =================

type Device struct {
	ID        string
	OwnerID   int64
	KeyHash   string
	Name      string
	FW        string
	CreatedAt int64
}

const devCols = "device_id, owner_id, key_hash, name, fw, created_at"

func scanDevice(row interface{ Scan(...any) error }) (*Device, error) {
	var d Device
	err := row.Scan(&d.ID, &d.OwnerID, &d.KeyHash, &d.Name, &d.FW, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &d, err
}

func (s *Store) queryDevices(q string, args ...any) ([]*Device, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, rows.Err()
}

func (s *Store) Device(id string) (*Device, error) {
	return scanDevice(s.db.QueryRow(`SELECT `+devCols+` FROM devices WHERE device_id = ?`, id))
}

func (s *Store) UserDevices(ownerID int64) ([]*Device, error) {
	return s.queryDevices(`SELECT `+devCols+` FROM devices WHERE owner_id = ? ORDER BY created_at`, ownerID)
}

func (s *Store) AllDevices() ([]*Device, error) {
	return s.queryDevices(`SELECT ` + devCols + ` FROM devices ORDER BY created_at`)
}

// SaveDevice добавляет устройство или переносит существующее к новому владельцу.
func (s *Store) SaveDevice(id string, ownerID int64, keyHash, fw string) error {
	_, err := s.db.Exec(`
		INSERT INTO devices (device_id, owner_id, key_hash, name, fw, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET owner_id = excluded.owner_id, fw = excluded.fw`,
		id, ownerID, keyHash, "ПК "+strings.ToUpper(id[len(id)-6:]), fw, now())
	return err
}

func (s *Store) SetFW(id, fw string) error {
	_, err := s.db.Exec(`UPDATE devices SET fw = ? WHERE device_id = ?`, fw, id)
	return err
}

func (s *Store) Rename(id, name string) error {
	_, err := s.db.Exec(`UPDATE devices SET name = ? WHERE device_id = ?`, name, id)
	return err
}

func (s *Store) DeleteDevice(id string) error {
	_, err := s.db.Exec(`DELETE FROM devices WHERE device_id = ?`, id)
	if err == nil {
		_, err = s.db.Exec(`DELETE FROM events WHERE device_id = ?`, id)
	}
	return err
}

// ================= API-токены =================

type APIToken struct {
	ID         int64
	Name       string
	CreatedAt  int64
	LastUsedAt sql.NullInt64
}

// CreateAPIToken возвращает сам токен — показать его пользователю можно только один раз.
func (s *Store) CreateAPIToken(userID int64, name string) (string, error) {
	token := "pcp_" + RandomToken(24)
	_, err := s.db.Exec(`INSERT INTO api_tokens (user_id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		userID, name, HashToken(token), now())
	return token, err
}

func (s *Store) APITokens(userID int64) ([]APIToken, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at, last_used_at FROM api_tokens WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.LastUsedAt); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

func (s *Store) DeleteAPIToken(userID, id int64) error {
	_, err := s.db.Exec(`DELETE FROM api_tokens WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

func (s *Store) UserByAPIToken(token string) (*User, error) {
	h := HashToken(token)
	u, err := scanUser(s.db.QueryRow(`
		SELECT `+prefixed("u.", userCols)+` FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ?`, h))
	if err == nil {
		s.db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ?`, now(), h)
	}
	return u, err
}

// ================= Журнал событий =================

type Event struct {
	TS   int64
	Kind string
	Text string
}

// Виды событий. По ним потом будут фильтроваться уведомления в Telegram.
const (
	EvPCOn    = "pc_on"
	EvPCOff   = "pc_off"
	EvOnline  = "online"
	EvOffline = "offline"
	EvCommand = "command"
	EvOTA     = "ota"
	EvPaired  = "paired"
)

func (s *Store) AddEvent(deviceID, kind, text string) error {
	_, err := s.db.Exec(`INSERT INTO events (device_id, ts, kind, text) VALUES (?, ?, ?, ?)`,
		deviceID, now(), kind, text)
	return err
}

func (s *Store) Events(deviceID string, limit int) ([]Event, error) {
	rows, err := s.db.Query(`SELECT ts, kind, text FROM events WHERE device_id = ? ORDER BY id DESC LIMIT ?`,
		deviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.TS, &e.Kind, &e.Text); err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// Cleanup удаляет старые события, истёкшие сессии и коды. Вызывается раз в час.
func (s *Store) Cleanup(keepEvents time.Duration) error {
	t := now()
	_, err := s.db.Exec(`
		DELETE FROM events WHERE ts < ?;
		DELETE FROM sessions WHERE expires_at < ?;
		DELETE FROM pair_codes WHERE expires_at < ?;
		DELETE FROM tg_auth WHERE expires_at < ?;`,
		t-int64(keepEvents.Seconds()), t, t, t)
	return err
}

// ================= Telegram =================

// ErrTelegramTaken — этот Telegram уже привязан к другому аккаунту.
var ErrTelegramTaken = errors.New("telegram already linked")

func (s *Store) UserByTelegram(chatID int64) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE tg_chat_id = ?`, chatID))
}

// SetTelegram привязывает Telegram к аккаунту (chatID = 0 — отвязать).
func (s *Store) SetTelegram(userID, chatID int64, name string) error {
	if chatID == 0 {
		_, err := s.db.Exec(`UPDATE users SET tg_chat_id = NULL, tg_name = '' WHERE id = ?`, userID)
		return err
	}
	if u, err := s.UserByTelegram(chatID); err == nil && u.ID != userID {
		return ErrTelegramTaken
	}
	_, err := s.db.Exec(`UPDATE users SET tg_chat_id = ?, tg_name = ? WHERE id = ?`, chatID, name, userID)
	return err
}

const TgAuthTTL = 10 * time.Minute

type TgAuth struct {
	Purpose string // login | link
	UserID  sql.NullInt64
	ChatID  sql.NullInt64
	TgName  string
	Status  string
}

// NewTgAuth создаёт запрос на вход/привязку и возвращает токен для ссылки на бота.
// Токен короткий и только из [0-9a-f]: Telegram пропускает в ?start= до 64 символов.
func (s *Store) NewTgAuth(purpose string, userID int64) (string, error) {
	token := RandomToken(16)
	var uid any
	if userID != 0 {
		uid = userID
	}
	_, err := s.db.Exec(`INSERT INTO tg_auth (token_hash, purpose, user_id, expires_at) VALUES (?, ?, ?, ?)`,
		HashToken(token), purpose, uid, time.Now().Add(TgAuthTTL).Unix())
	return token, err
}

// GetTgAuth — действующий (не истёкший) запрос.
func (s *Store) GetTgAuth(token string) (*TgAuth, error) {
	var a TgAuth
	err := s.db.QueryRow(`SELECT purpose, user_id, chat_id, tg_name, status FROM tg_auth
		WHERE token_hash = ? AND expires_at > ?`, HashToken(token), now()).
		Scan(&a.Purpose, &a.UserID, &a.ChatID, &a.TgName, &a.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

// FinishTgAuth — бот записывает итог: confirmed (с chat_id) или cancelled.
func (s *Store) FinishTgAuth(token, status string, chatID int64, name string) error {
	_, err := s.db.Exec(`UPDATE tg_auth SET status = ?, chat_id = ?, tg_name = ?
		WHERE token_hash = ? AND status = 'pending' AND expires_at > ?`,
		status, chatID, name, HashToken(token), now())
	return err
}

// DeleteTgAuth — запрос использован (сессия выдана), повторно не сработает.
func (s *Store) DeleteTgAuth(token string) error {
	_, err := s.db.Exec(`DELETE FROM tg_auth WHERE token_hash = ?`, HashToken(token))
	return err
}
