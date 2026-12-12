package web

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"pcpower/internal/store"
)

var loginRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,32}$`)

type authForm struct {
	Login         string
	Error         string
	AllowRegister bool
	Telegram      bool // показать кнопку «Войти через Telegram»
}

func (s *Server) newAuthForm() authForm {
	return authForm{AllowRegister: s.cfg.AllowRegister, Telegram: s.tg != nil}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.currentUser(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "auth_login", page{Title: "Вход", Data: s.newAuthForm()})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	login := strings.TrimSpace(r.FormValue("login"))
	form := s.newAuthForm()
	form.Login = login
	fail := func(msg string) {
		form.Error = msg
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, r, "auth_login", page{Title: "Вход", Data: form})
	}

	if s.limit.blocked(ip) {
		fail("Слишком много попыток. Подождите 10 минут.")
		return
	}
	u, err := s.st.UserByLogin(login)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, err)
		return
	}
	// bcrypt сравнивает пароль с хэшем; он специально медленный (~50–100 мс),
	// чтобы перебор паролей был дорогим.
	if u == nil || bcrypt.CompareHashAndPassword([]byte(u.PassHash), []byte(r.FormValue("password"))) != nil {
		s.limit.fail(ip)
		fail("Неверный логин или пароль")
		return
	}
	s.syncAdmin(u)
	s.startSession(w, r, u)
}

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AllowRegister {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "auth_register", page{Title: "Регистрация", Data: authForm{AllowRegister: true}})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AllowRegister {
		http.NotFound(w, r)
		return
	}
	login := strings.TrimSpace(r.FormValue("login"))
	pass := r.FormValue("password")
	form := authForm{Login: login, AllowRegister: true}
	fail := func(msg string) {
		form.Error = msg
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "auth_register", page{Title: "Регистрация", Data: form})
	}
	if s.limit.blocked(s.clientIP(r)) {
		fail("Слишком много попыток. Подождите 10 минут.")
		return
	}
	switch {
	case !loginRe.MatchString(login):
		fail("Логин: 3–32 символа, латиница, цифры, точка, дефис, подчёркивание")
		return
	case utf8.RuneCountInString(pass) < 8:
		fail("Пароль должен быть не короче 8 символов")
		return
	case pass != r.FormValue("password2"):
		fail("Пароли не совпадают")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		s.serverError(w, err)
		return
	}
	u, err := s.st.CreateUser(login, string(hash), s.cfg.AdminLogins[strings.ToLower(login)])
	if errors.Is(err, store.ErrLoginTaken) {
		s.limit.fail(s.clientIP(r)) // чтобы нельзя было быстро перебирать занятые логины
		fail("Этот логин уже занят")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.startSession(w, r, u)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User) {
	token, err := s.st.NewSession(u.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.setSession(w, token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// syncAdmin выдаёт или снимает права администратора по списку ADMIN_LOGINS.
func (s *Server) syncAdmin(u *store.User) {
	want := s.cfg.AdminLogins[strings.ToLower(u.Login)]
	if u.IsAdmin != want {
		s.st.SetAdmin(u.ID, want)
		u.IsAdmin = want
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.st.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ================= Ограничение попыток =================

// failLimiter: не больше limit неудачных попыток с одного IP за window.
// Хранится в памяти — после перезапуска счётчики обнуляются, это нормально.
type failLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	fails  map[string][]time.Time
}

func newFailLimiter(limit int, window time.Duration) *failLimiter {
	return &failLimiter{limit: limit, window: window, fails: map[string][]time.Time{}}
}

// recent оставляет только свежие попытки. Вызывать под мьютексом.
func (l *failLimiter) recent(ip string) []time.Time {
	cut := time.Now().Add(-l.window)
	list := l.fails[ip][:0]
	for _, t := range l.fails[ip] {
		if t.After(cut) {
			list = append(list, t)
		}
	}
	if len(list) == 0 {
		delete(l.fails, ip)
	} else {
		l.fails[ip] = list
	}
	return list
}

func (l *failLimiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(ip)) >= l.limit
}

func (l *failLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[ip] = append(l.recent(ip), time.Now())
}
