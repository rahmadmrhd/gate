// Package config memuat dan memvalidasi konfigurasi gate.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"

	"devgate/internal/ownerauth"
)

type Config struct {
	Listen       string `json:"listen"`
	Domain       string `json:"domain"`
	GateHost     string `json:"gate_host"`
	DBPath       string `json:"db_path"`
	PasswordHash string `json:"password_hash"`
	TOTPSecret   string `json:"totp_secret"`
	PortMin      int    `json:"port_min"`
	PortMax      int    `json:"port_max"`
	Blocklist    []int  `json:"blocklist"`
	OwnerCookie  string `json:"owner_cookie"`
	AccessCookie string `json:"access_cookie"`

	ProjectsRoot string   `json:"projects_root"`
	MaxRunning   int      `json:"max_running"`
	ExcludeDirs  []string `json:"exclude_dirs"`

	hostRe *regexp.Regexp
}

var defaultBlocklist = []int{22, 25, 80, 443, 3306, 5432, 6379, 11211, 27017, 9200}

// Load membaca file JSON, mengisi nilai bawaan, lalu memvalidasi.
func Load(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // salah ketik nama field harus ketahuan, bukan diam-diam diabaikan
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("config tidak valid: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF { // data sisa setelah objek JSON (mis. dua objek, sampah)
		return c, errors.New("config tidak valid: ada data sisa setelah objek JSON")
	}
	if c.Domain == "" || c.PasswordHash == "" || c.TOTPSecret == "" {
		return c, errors.New("config: domain, password_hash, dan totp_secret wajib diisi")
	}
	if !validHostname(c.Domain) {
		return c, fmt.Errorf("config: domain %q bukan hostname (tanpa skema, slash, atau port)", c.Domain)
	}
	if !ownerauth.ValidHash(c.PasswordHash) {
		return c, errors.New("config: password_hash bukan hash argon2id yang sah (buat dengan `gate hash-password`)")
	}
	if !ownerauth.ValidSecret(c.TOTPSecret) {
		return c, errors.New("config: totp_secret bukan base32 yang sah dan minimal 16 karakter (80 bit)")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	listenPort, err := loopbackPort(c.Listen)
	if err != nil {
		return c, err
	}
	if c.GateHost == "" {
		c.GateHost = "gate." + c.Domain
	}
	if !validHostname(c.GateHost) {
		return c, fmt.Errorf("config: gate_host %q bukan hostname (tanpa skema, slash, atau port)", c.GateHost)
	}
	if c.DBPath == "" {
		c.DBPath = "gate.db"
	}
	if c.PortMin == 0 {
		c.PortMin = 3000
	}
	if c.PortMax == 0 {
		c.PortMax = 9999
	}
	if c.MaxRunning == 0 {
		c.MaxRunning = 8
	}
	if c.PortMin < 1 || c.PortMax > 65535 || c.PortMin > c.PortMax {
		return c, fmt.Errorf("config: port_min/port_max harus 1 <= port_min <= port_max <= 65535 (dapat %d..%d)", c.PortMin, c.PortMax)
	}
	if c.MaxRunning < 1 {
		return c, errors.New("config: max_running harus >= 1")
	}
	if c.ExcludeDirs == nil {
		c.ExcludeDirs = []string{".wt"}
	}
	if c.OwnerCookie == "" {
		c.OwnerCookie = "gate_owner"
	}
	if c.AccessCookie == "" {
		c.AccessCookie = "__Host-gate_s" // awalan __Host-: browser mewajibkan Secure, Path=/, tanpa Domain
	}
	if c.AccessCookie == "gate_s" {
		// Tetap diterima supaya instalasi lama tidak putus, tetapi tanpa jaminan awalan __Host-.
		slog.Warn("access_cookie memakai nama lama \"gate_s\" tanpa awalan __Host-; hapus access_cookie dari config agar memakai __Host-gate_s (lihat docs/INSTALL.md, bagian upgrade)")
	}
	for name, v := range map[string]string{"owner_cookie": c.OwnerCookie, "access_cookie": c.AccessCookie} {
		if !validCookieName(v) {
			return c, fmt.Errorf("config: %s %q bukan nama cookie yang sah (token RFC 6265)", name, v)
		}
	}
	// blocklist config digabung dengan bawaan (tidak menggantinya) dan port gate sendiri; tanpa duplikat.
	merged := make([]int, 0, len(defaultBlocklist)+len(c.Blocklist)+1)
	seen := map[int]bool{}
	for _, p := range append(append(append([]int(nil), defaultBlocklist...), c.Blocklist...), listenPort) {
		if !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	c.Blocklist = merged
	c.hostRe = hostRegexp(c.Domain)
	return c, nil
}

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// validHostname: hostname murni (label huruf/angka/tanda hubung dipisah titik), maks 253 karakter.
// Menolak skema (`https://`), slash, port (`:443`), spasi, underscore, dan titik di akhir.
func validHostname(h string) bool {
	return h != "" && len(h) <= 253 && hostnameRe.MatchString(h)
}

// validCookieName: token RFC 6265 (huruf, angka, dan !#$%&'*+-.^_`|~); tidak boleh kosong.
func validCookieName(n string) bool {
	if n == "" {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return false
		}
	}
	return true
}

// loopbackPort memastikan listen persis 127.0.0.1:<port> (gate hanya boleh di loopback; nginx yang menghadap publik).
func loopbackPort(listen string) (int, error) {
	host, ps, err := net.SplitHostPort(listen)
	if err != nil || host != "127.0.0.1" {
		return 0, fmt.Errorf("config: listen %q harus 127.0.0.1:<port>; auth service hanya boleh di loopback", listen)
	}
	p, err := strconv.ParseUint(ps, 10, 16)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("config: port listen %q tidak valid (1..65535)", ps)
	}
	return int(p), nil
}

func hostRegexp(domain string) *regexp.Regexp {
	return regexp.MustCompile(`^([1-9][0-9]{0,4})-dev\.` + regexp.QuoteMeta(strings.ToLower(domain)) + `$`)
}

// PortFromHost mengambil port dari host `PORT-dev.<Domain>` (tanpa membedakan
// huruf besar/kecil, suffix `:port` dibuang, port itu harus angka 1..65535). Selain itu false.
func (c Config) PortFromHost(host string) (int, bool) {
	re := c.hostRe
	if re == nil { // Config dibuat tanpa Load (mis. di tes)
		re = hostRegexp(c.Domain)
	}
	h := strings.ToLower(host)
	if strings.Contains(h, ":") {
		hh, ps, err := net.SplitHostPort(h)
		if err != nil {
			return 0, false
		}
		if n, err := strconv.ParseUint(ps, 10, 16); err != nil || n == 0 {
			return 0, false
		}
		h = hh
	}
	m := re.FindStringSubmatch(h)
	if m == nil {
		return 0, false
	}
	p, err := strconv.Atoi(m[1])
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

// PortAllowed: port dalam rentang dan tidak di blocklist.
func (c Config) PortAllowed(p int) bool {
	if p < c.PortMin || p > c.PortMax {
		return false
	}
	for _, b := range c.Blocklist {
		if p == b {
			return false
		}
	}
	return true
}
