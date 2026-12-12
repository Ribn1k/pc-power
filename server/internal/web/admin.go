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
	Chip        string `json:"-"`
	Version     string `json:"version"`
	URL         string `json:"url"`
	MD5         string `json:"md5"`
	Size        int    `json:"size"`
	PublishedAt int64  `json:"published_at"`
}

func (s *Server) readManifest(chip string) *manifest {
	b, err := os.ReadFile(filepath.Join(s.cfg.FWDir, chip, "manifest.json"))
	if err != nil {
		return nil
	}
	m := manifest{Chip: chip}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// manifests — опубликованные прошивки по всем чипам.
func (s *Server) manifests() []*manifest {
	dirs, _ := os.ReadDir(s.cfg.FWDir)
	var list []*manifest
	for _, d := range dirs {
		if d.IsDir() && fwChipRe.MatchString(d.Name()) {
			if m := s.readManifest(d.Name()); m != nil {
				list = append(list, m)
			}
		}
	}
	return list
}

// chipFromImage определяет чип по заголовку образа ESP: байты 12–13 — chip_id
// (esp_image_header_t в ESP-IDF). Так прошивку для C3 не поставят на WROOM.
func chipFromImage(data []byte) string {
	if len(data) < 16 {
		return ""
	}
	id := uint16(data[12]) | uint16(data[13])<<8
	return map[uint16]string{
		0: "esp32", 2: "esp32s2", 5: "esp32c3", 9: "esp32s3",
		12: "esp32c2", 13: "esp32c6", 16: "esp32h2",
	}[id]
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
	Manifests []*manifest
	Devices   []adminDevice
	Versions  []versionCount
	Online    int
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
	data := adminData{Manifests: s.manifests()}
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
	chip := chipFromImage(data)
	if chip == "" {
		fail("Не удалось определить чип по заголовку файла")
		return
	}
	if cur := s.readManifest(chip); cur != nil && !versionLess(cur.Version, version) {
		fail(fmt.Sprintf("Версия %s для %s не новее опубликованной %s", version, chip, cur.Version))
		return
	}

	dir := filepath.Join(s.cfg.FWDir, chip)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.serverError(w, err)
		return
	}
	name := "pc_power-" + version + ".bin"
	if err := writeAtomic(filepath.Join(dir, name), data); err != nil {
		s.serverError(w, err)
		return
	}
	sum := md5.Sum(data)
	man := manifest{
		Version: version, URL: s.cfg.PublicBaseURL + "/fw/" + chip + "/" + name,
		MD5: hex.EncodeToString(sum[:]), Size: len(data), PublishedAt: time.Now().Unix(),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.Encode(man)
	// манифест пишется последним: устройство не увидит версию, пока файл не готов
	if err := writeAtomic(filepath.Join(dir, "manifest.json"), buf.Bytes()); err != nil {
		s.serverError(w, err)
		return
	}
	slog.Info("firmware published", "version", version, "chip", chip, "by", userFrom(r).Login)
	s.redirect(w, r, "/admin", "ok", fmt.Sprintf("Прошивка %s для %s опубликована (%d КБ). Устройства обновятся в течение суток или по кнопке.", version, chip, len(data)/1024))
}

// handleOTA: device=<id> — обновить одно, пусто — все устройства в сети.
func (s *Server) handleOTA(w http.ResponseWriter, r *http.Request) {
	if len(s.manifests()) == 0 {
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
