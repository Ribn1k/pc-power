package web

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxFWSize = 0x1E0000 // раздел приложения в схеме "Minimal SPIFFS (1.9MB APP with OTA)"

var fwTagRe = regexp.MustCompile(`PCPWR_FW=(\d+\.\d+\.\d+);`)

type manifest struct {
	Version     string `json:"version"`
	URL         string `json:"url"`
	MD5         string `json:"md5"`
	Size        int    `json:"size"`
	PublishedAt int64  `json:"published_at"`
}

func (s *Server) readManifest() *manifest {
	b, err := os.ReadFile(filepath.Join(s.cfg.FWDir, "manifest.json"))
	if err != nil {
		return nil
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// writeAtomic пишет во временный файл и переименовывает: читатель никогда
// не увидит наполовину записанный файл.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// versionLess сравнивает "X.Y.Z" по числам: 2.10.0 > 2.9.9.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

type adminDevice struct {
	deviceView
	Owner string
}

type adminData struct {
	Manifest *manifest
	Devices  []adminDevice
	Versions []versionCount
	Online   int
}

type versionCount struct {
	Version string
	Count   int
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.AllDevices()
	if err != nil {
		s.serverError(w, err)
		return
	}
	data := adminData{Manifest: s.readManifest()}
	counts := map[string]int{}
	owners := map[int64]string{}
	for _, d := range list {
		v := s.view(d)
		if v.Online {
			data.Online++
		}
		ver := v.FW
		if ver == "" {
			ver = "?"
		}
		counts[ver]++
		if _, ok := owners[d.OwnerID]; !ok {
			if u, err := s.st.UserByID(d.OwnerID); err == nil {
				owners[d.OwnerID] = u.Login
			}
		}
		data.Devices = append(data.Devices, adminDevice{v, owners[d.OwnerID]})
	}
	for v, c := range counts {
		data.Versions = append(data.Versions, versionCount{v, c})
	}
	sort.Slice(data.Versions, func(i, j int) bool {
		return versionLess(data.Versions[j].Version, data.Versions[i].Version)
	})
	s.render(w, r, "admin", page{Title: "Администрирование", Active: "admin", Data: data})
}

func (s *Server) handleFirmwareUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFWSize+64*1024)
	f, _, err := r.FormFile("firmware")
	if err != nil {
		s.redirect(w, r, "/admin", "error", "Файл не получен или больше 1920 КБ")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		s.redirect(w, r, "/admin", "error", "Не удалось прочитать файл")
		return
	}

	fail := func(msg string) { s.redirect(w, r, "/admin", "error", msg) }
	switch {
	case len(data) > maxFWSize:
		fail("Файл больше 1920 КБ и не поместится в раздел OTA")
		return
	case len(data) == 0 || data[0] != 0xE9:
		fail("Это не образ приложения ESP32: нужен firmware.bin (не merged, не bootloader)")
		return
	}
	m := fwTagRe.FindSubmatch(data)
	if m == nil {
		fail("В файле нет метки PCPWR_FW=… — это точно прошивка PC Power?")
		return
	}
	version := string(m[1])
	if cur := s.readManifest(); cur != nil && !versionLess(cur.Version, version) {
		fail(fmt.Sprintf("Версия %s не новее опубликованной %s", version, cur.Version))
		return
	}

	if err := os.MkdirAll(s.cfg.FWDir, 0o755); err != nil {
		s.serverError(w, err)
		return
	}
	name := "pc_power-" + version + ".bin"
	if err := writeAtomic(filepath.Join(s.cfg.FWDir, name), data); err != nil {
		s.serverError(w, err)
		return
	}
	sum := md5.Sum(data)
	man := manifest{
		Version: version, URL: s.cfg.PublicBaseURL + "/fw/" + name,
		MD5: hex.EncodeToString(sum[:]), Size: len(data), PublishedAt: time.Now().Unix(),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.Encode(man)
	// манифест пишется последним: устройство не увидит версию, пока файл не готов
	if err := writeAtomic(filepath.Join(s.cfg.FWDir, "manifest.json"), buf.Bytes()); err != nil {
		s.serverError(w, err)
		return
	}
	slog.Info("firmware published", "version", version, "by", userFrom(r).Login)
	s.redirect(w, r, "/admin", "ok", fmt.Sprintf("Прошивка %s опубликована (%d КБ). Устройства обновятся в течение суток или по кнопке.", version, len(data)/1024))
}

// handleOTA: device=<id> — обновить одно, пусто — все устройства в сети.
func (s *Server) handleOTA(w http.ResponseWriter, r *http.Request) {
	if s.readManifest() == nil {
		s.redirect(w, r, "/admin", "error", "Прошивка ещё не опубликована")
		return
	}
	if id := r.FormValue("device"); id != "" {
		if !s.mq.Status(id).Online {
			s.redirect(w, r, "/admin", "error", "Устройство не в сети")
			return
		}
		if err := s.mq.Command(id, "OTA"); err != nil {
			s.redirect(w, r, "/admin", "error", "Сервер MQTT недоступен")
			return
		}
		s.redirect(w, r, "/admin", "ok", "Команда обновления отправлена на "+id)
		return
	}
	list, err := s.st.AllDevices()
	if err != nil {
		s.serverError(w, err)
		return
	}
	var targets []string
	for _, d := range list {
		if s.mq.Status(d.ID).Online {
			targets = append(targets, d.ID)
		}
	}
	// Рассылаем в фоне с паузой, чтобы устройства не качали прошивку все разом.
	go func() {
		for _, id := range targets {
			if err := s.mq.Command(id, "OTA"); err != nil {
				slog.Error("ota broadcast", "device", id, "err", err)
			}
			time.Sleep(500 * time.Millisecond)
		}
		slog.Info("ota broadcast done", "devices", len(targets))
	}()
	s.redirect(w, r, "/admin", "ok", fmt.Sprintf("Рассылаю обновление на %d устройств", len(targets)))
}
