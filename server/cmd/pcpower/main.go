// pcpower — сервер PC Power: личный кабинет, HTTP API, регистрация ESP32,
// раздача прошивок и связь с устройствами через Mosquitto.
//
// Все настройки — переменные окружения (на сервере: /etc/pcpower/pcpower.env).
// Для локального запуска без TLS и Mosquitto см. README.md.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // база часовых поясов внутри бинарника: в минимальном Docker-образе её нет

	"pcpower/internal/broker"
	"pcpower/internal/store"
	"pcpower/internal/telegram"
	"pcpower/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	// "pcpower healthcheck" — для HEALTHCHECK в Docker: в образе нет curl,
	// поэтому бинарник сам проверяет свой /health и выходит с кодом 0 или 1.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	// "pcpower link-telegram <логин> <telegram id>" — привязать Telegram к аккаунту
	// вручную (например, администратору сразу после установки).
	if len(os.Args) > 3 && os.Args[1] == "link-telegram" {
		if err := linkTelegram(os.Args[2], os.Args[3]); err != nil {
			slog.Error("link-telegram", "err", err)
			os.Exit(1)
		}
		return
	}
	// "pcpower backup <файл>" — копия базы на ходу (для deploy/backup.sh).
	if len(os.Args) > 2 && os.Args[1] == "backup" {
		if err := backup(os.Args[2]); err != nil {
			slog.Error("backup", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	serverName := env("SERVER_NAME", "mosquitto.ribnik.net")
	listen := env("LISTEN", ":8443")
	certFile, keyFile := os.Getenv("TLS_CERT"), os.Getenv("TLS_KEY")
	useTLS := certFile != "" && keyFile != ""
	mqttPort, _ := strconv.Atoi(env("PUBLIC_MQTT_PORT", "8883"))

	admins := map[string]bool{}
	for _, l := range strings.Split(os.Getenv("ADMIN_LOGINS"), ",") {
		if l = strings.TrimSpace(strings.ToLower(l)); l != "" {
			admins[l] = true
		}
	}

	st, err := store.Open(env("DB_PATH", "/var/lib/pcpower/pcpower-web.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	mq := broker.New(broker.Config{
		URL:      env("MQTT_URL", "tcp://127.0.0.1:1883"),
		User:     os.Getenv("MQTT_USER"),
		Pass:     os.Getenv("MQTT_PASS"),
		ClientID: env("MQTT_CLIENT_ID", "pcpower-server"),
		Role:     os.Getenv("MQTT_ROLE"),
	})

	srv, err := web.New(web.Config{
		PublicBaseURL:  env("PUBLIC_BASE_URL", "https://"+serverName+":8443"),
		PublicMQTTHost: env("PUBLIC_MQTT_HOST", serverName),
		PublicMQTTPort: mqttPort,
		FWDir:          env("FW_DIR", "/var/lib/pcpower/fw"),
		AdminLogins:    admins,
		SecureCookies:  useTLS || os.Getenv("SECURE_COOKIES") == "1",
		AllowRegister:  os.Getenv("ALLOW_REGISTER") != "0",
		TrustProxy:     os.Getenv("TRUST_PROXY") == "1",
	}, st, mq)
	if err != nil {
		return err
	}
	mq.Connect() // OnChange уже назначен в web.New
	defer mq.Close()

	// Раз в час чистим старые события (храним 90 дней), сессии и коды.
	go func() {
		for {
			if err := st.Cleanup(90 * 24 * time.Hour); err != nil {
				slog.Error("cleanup", "err", err)
			}
			time.Sleep(time.Hour)
		}
	}()

	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second, // загрузка прошивки ~2 МБ
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if useTLS {
		cr := &certReloader{cert: certFile, key: keyFile}
		if _, err := cr.get(nil); err != nil {
			return err
		}
		httpSrv.TLSConfig = &tls.Config{GetCertificate: cr.get, MinVersion: tls.VersionTLS12}
	}

	// Ctrl+C или systemctl stop → аккуратно дожидаемся текущих запросов.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Telegram — по желанию: без токена сайт работает, просто без входа через бота.
	if token := os.Getenv("TELEGRAM_BOT_TOKEN"); token != "" {
		bctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		bot, err := telegram.New(bctx, token)
		cancel()
		if err != nil {
			slog.Error("telegram disabled", "err", err)
		} else {
			srv.AttachTelegram(ctx, bot)
		}
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", listen, "tls", useTLS)
		if useTLS {
			errc <- httpSrv.ListenAndServeTLS("", "")
		} else {
			errc <- httpSrv.ListenAndServe()
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func linkTelegram(login, idStr string) error {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return errors.New("telegram id должен быть числом")
	}
	st, err := store.Open(env("DB_PATH", "/var/lib/pcpower/pcpower-web.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	u, err := st.UserByLogin(login)
	if err != nil {
		return fmt.Errorf("пользователь %q: %w", login, err)
	}
	if err := st.SetTelegram(u.ID, id, ""); err != nil {
		return err
	}
	fmt.Printf("Telegram %d привязан к %s\n", id, u.Login)
	return nil
}

func backup(dst string) error {
	st, err := store.Open(env("DB_PATH", "/var/lib/pcpower/pcpower-web.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	// VACUUM INTO не перезаписывает файл — удаляем старую копию
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return st.Backup(dst)
}

func healthcheck() int {
	addr := env("LISTEN", ":8443")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	scheme := "http"
	if os.Getenv("TLS_CERT") != "" {
		scheme = "https"
	}
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // свой же сервер на localhost
	}}
	resp, err := c.Get(scheme + "://" + addr + "/health")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// certReloader перечитывает сертификат с диска, когда файл меняется.
// certbot продлевает сертификат раз в 2 месяца — перезапуск сервера не нужен.
type certReloader struct {
	cert, key string
	mu        sync.Mutex
	loaded    *tls.Certificate
	modTime   time.Time
	checked   time.Time
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded != nil && time.Since(c.checked) < time.Minute {
		return c.loaded, nil
	}
	c.checked = time.Now()
	fi, err := os.Stat(c.cert)
	if err != nil {
		if c.loaded != nil {
			return c.loaded, nil
		}
		return nil, err
	}
	if c.loaded != nil && fi.ModTime().Equal(c.modTime) {
		return c.loaded, nil
	}
	pair, err := tls.LoadX509KeyPair(c.cert, c.key)
	if err != nil {
		if c.loaded != nil {
			slog.Error("tls reload failed, keeping old cert", "err", err)
			return c.loaded, nil
		}
		return nil, err
	}
	slog.Info("tls certificate loaded", "file", c.cert)
	c.loaded, c.modTime = &pair, fi.ModTime()
	return c.loaded, nil
}
