// Package web — сайт (личный кабинет), HTTP API и эндпоинты для ESP32.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pcpower/internal/broker"
	"pcpower/internal/store"
	"pcpower/internal/telegram"
)

// Шаблоны и статика вшиваются в бинарник директивой //go:embed —
// на сервер достаточно скопировать один файл.
//
//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static
var staticFS embed.FS

type Config struct {
	PublicBaseURL  string // https://mosquitto.ribnik.net:8443 — для ссылок на прошивки
	PublicMQTTHost string // что отдать устройству при регистрации
	PublicMQTTPort int
	FWDir          string
	AdminLogins    map[string]bool // логины, которые получают права администратора
	SecureCookies  bool            // cookie только по HTTPS
	AllowRegister  bool
	// TrustProxy — сайт стоит за nginx: настоящий IP клиента брать из X-Real-IP.
	// Без этого все запросы будут «с 127.0.0.1», и ограничение попыток
	// заблокирует сразу всех. Включать только если порт закрыт снаружи.
	TrustProxy bool
}

type Server struct {
	cfg    Config
	st     *store.Store
	mq     *broker.Client
	pages  map[string]*template.Template
	limit  *failLimiter
	mux    *http.ServeMux
	tg     *telegram.Bot // nil — Telegram не настроен
	static http.Handler
}

func New(cfg Config, st *store.Store, mq *broker.Client) (*Server, error) {
	s := &Server{cfg: cfg, st: st, mq: mq, limit: newFailLimiter(10, 10*time.Minute)}
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}
	sub, _ := fs.Sub(staticFS, "static")
	s.static = http.StripPrefix("/static/", http.FileServerFS(sub))
	mq.OnChange = s.onDeviceChange
	s.routes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Базовые заголовки безопасности для всех ответов.
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	s.mux.ServeHTTP(w, r)
}

// routes — все адреса сайта. С Go 1.22 стандартный ServeMux понимает метод
// и параметры в пути ("POST /devices/{id}/cmd"), отдельный роутер не нужен.
func (s *Server) routes() {
	m := http.NewServeMux()
	s.mux = m

	m.Handle("GET /static/", s.static)

	// Для ESP32 и мониторинга
	m.HandleFunc("GET /health", s.handleHealth)
	m.HandleFunc("POST /api/provision", s.handleProvision)
	m.HandleFunc("GET /fw/{chip}/{file}", s.handleFirmwareFile)

	// HTTP API для скриптов и агентов (Bearer-токен)
	m.HandleFunc("GET /api/v1/devices", s.api(s.apiDevices))
	m.HandleFunc("GET /api/v1/devices/{id}", s.api(s.apiDevice))
	m.HandleFunc("POST /api/v1/devices/{id}/{action}", s.api(s.apiCommand))

	// Вход
	m.HandleFunc("GET /login", s.handleLoginPage)
	m.HandleFunc("POST /login", s.handleLogin)
	m.HandleFunc("GET /register", s.handleRegisterPage)
	m.HandleFunc("POST /register", s.handleRegister)
	m.HandleFunc("POST /logout", s.handleLogout)
	m.HandleFunc("POST /auth/telegram", s.handleTgLogin)
	m.HandleFunc("GET /auth/telegram/status", s.handleTgStatus)

	// Кабинет (нужна сессия)
	m.HandleFunc("GET /{$}", s.auth(s.handleDashboard))
	m.HandleFunc("GET /devices/{id}", s.auth(s.handleDevicePage))
	m.HandleFunc("POST /devices/{id}/cmd", s.auth(s.handleDeviceCmd))
	m.HandleFunc("POST /devices/{id}/rename", s.auth(s.handleRename))
	m.HandleFunc("POST /devices/{id}/delete", s.auth(s.handleDelete))
	m.HandleFunc("GET /add", s.auth(s.handleAddPage))
	m.HandleFunc("POST /add", s.auth(s.handleAddCode))
	m.HandleFunc("GET /ui/devices.json", s.auth(s.handleUIDevices))
	m.HandleFunc("GET /settings", s.auth(s.handleSettings))
	m.HandleFunc("POST /settings/password", s.auth(s.handlePassword))
	m.HandleFunc("POST /settings/tokens", s.auth(s.handleTokenCreate))
	m.HandleFunc("POST /settings/telegram/link", s.auth(s.handleTgLink))
	m.HandleFunc("POST /settings/telegram/unlink", s.auth(s.handleTgUnlink))
	m.HandleFunc("POST /settings/tokens/{tid}/delete", s.auth(s.handleTokenDelete))

	// Администратор
	m.HandleFunc("GET /admin", s.admin(s.handleAdmin))
	m.HandleFunc("POST /admin/firmware", s.admin(s.handleFirmwareUpload))
	m.HandleFunc("POST /admin/ota", s.admin(s.handleOTA))
}

// ================= Сессии и middleware =================

const sessionCookie = "pcp_session"

type ctxKey struct{}

func userFrom(r *http.Request) *store.User {
	u, _ := r.Context().Value(ctxKey{}).(*store.User)
	return u
}

func (s *Server) currentUser(r *http.Request) *store.User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	u, err := s.st.UserBySession(c.Value)
	if err != nil {
		return nil
	}
	return u
}

// auth — обёртка для страниц кабинета: без сессии отправляет на /login,
// для POST дополнительно проверяет, что запрос пришёл с нашего же сайта.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.currentUser(r)
		if u == nil {
			if strings.HasPrefix(r.URL.Path, "/ui/") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	}
}

func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		if !userFrom(r).IsAdmin {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	})
}

// sameOrigin — защита от CSRF: браузер всегда присылает Origin в POST-запросах
// форм. Если он есть и не совпадает с нашим хостом — запрос с чужого сайта.
// Плюс cookie сессии стоит с SameSite=Lax.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func (s *Server) setSession(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/",
		MaxAge: int(store.SessionTTL.Seconds()), HttpOnly: true,
		Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

// ================= Flash-сообщения =================
// После POST делаем redirect (чтобы F5 не отправлял форму повторно),
// а текст «Готово» передаём через короткоживущую cookie.

func (s *Server) flash(w http.ResponseWriter, kind, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name: "pcp_flash", Value: url.QueryEscape(kind + "|" + msg), Path: "/",
		MaxAge: 30, HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

type flashMsg struct{ Kind, Text string }

func takeFlash(w http.ResponseWriter, r *http.Request) *flashMsg {
	c, err := r.Cookie("pcp_flash")
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: "pcp_flash", Path: "/", MaxAge: -1})
	v, _ := url.QueryUnescape(c.Value)
	kind, text, ok := strings.Cut(v, "|")
	if !ok {
		return nil
	}
	return &flashMsg{kind, text}
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, to, kind, msg string) {
	if msg != "" {
		s.flash(w, kind, msg)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// ================= Шаблоны =================

// page — данные, общие для всех страниц, плюс Data конкретной страницы.
type page struct {
	Title  string
	Active string // какой пункт меню подсветить
	User   *store.User
	Flash  *flashMsg
	Data   any
}

var funcs = template.FuncMap{
	"time": func(ts int64) string { return time.Unix(ts, 0).Format("02.01.2006 15:04") },
	"ago":  ago,
	"rssi": rssiLabel,
	"evIcon": func(kind string) string {
		return map[string]string{
			store.EvPCOn: "🟢", store.EvPCOff: "🔴", store.EvOnline: "📶", store.EvOffline: "📴",
			store.EvCommand: "👆", store.EvOTA: "⬆️", store.EvPaired: "🔗",
		}[kind]
	},
}

// loadTemplates собирает каждую страницу как layout.html + свой файл.
// Каждая страница определяет блок "content", layout его вставляет.
func (s *Server) loadTemplates() error {
	s.pages = map[string]*template.Template{}
	files, err := fs.Glob(templatesFS, "templates/*.html")
	if err != nil {
		return err
	}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(f, "templates/"), ".html")
		if name == "layout" || name == "auth_layout" || name == "icons" {
			continue
		}
		layout := "templates/layout.html"
		if strings.HasPrefix(name, "auth_") {
			layout = "templates/auth_layout.html"
		}
		t, err := template.New("").Funcs(funcs).ParseFS(templatesFS, layout, "templates/icons.html", f)
		if err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		s.pages[name] = t
	}
	return nil
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p page) {
	t, ok := s.pages[name]
	if !ok {
		http.Error(w, "no template "+name, http.StatusInternalServerError)
		return
	}
	if p.User == nil {
		p.User = userFrom(r)
	}
	p.Flash = takeFlash(w, r)
	// Сначала рендерим в буфер: если шаблон упадёт на середине,
	// пользователь получит нормальную ошибку, а не половину страницы.
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", p); err != nil {
		slog.Error("render", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	slog.Error("handler", "err", err)
	http.Error(w, "Внутренняя ошибка сервера", http.StatusInternalServerError)
}

// ================= Вспомогательное =================

func ago(ts int64) string {
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "только что"
	case d < time.Hour:
		return fmt.Sprintf("%d мин назад", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d ч назад", int(d.Hours()))
	default:
		return time.Unix(ts, 0).Format("02.01.2006")
	}
}

func rssiLabel(v int) string {
	switch {
	case v == 0:
		return "—"
	case v >= -60:
		return fmt.Sprintf("отличный (%d дБм)", v)
	case v >= -70:
		return fmt.Sprintf("хороший (%d дБм)", v)
	case v >= -80:
		return fmt.Sprintf("слабый (%d дБм)", v)
	default:
		return fmt.Sprintf("очень слабый (%d дБм)", v)
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
			return ip
		}
	}
	ip := r.RemoteAddr
	if i := strings.LastIndexByte(ip, ':'); i > 0 {
		ip = ip[:i]
	}
	return ip
}

var errForbidden = errors.New("forbidden")

// ownDevice находит устройство из пути и проверяет, что оно принадлежит пользователю.
func (s *Server) ownDevice(r *http.Request, u *store.User) (*store.Device, error) {
	d, err := s.st.Device(r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if d.OwnerID != u.ID {
		return nil, errForbidden
	}
	return d, nil
}
