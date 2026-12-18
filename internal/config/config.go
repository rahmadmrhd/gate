// Package config memuat dan memvalidasi konfigurasi gate.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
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
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("config tidak valid: %w", err)
	}
	if c.Domain == "" || c.PasswordHash == "" || c.TOTPSecret == "" {
		return c, errors.New("config: domain, password_hash, dan totp_secret wajib diisi")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if c.GateHost == "" {
		c.GateHost = "gate." + c.Domain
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
	if c.ExcludeDirs == nil {
		c.ExcludeDirs = []string{".wt"}
	}
	if c.OwnerCookie == "" {
		c.OwnerCookie = "gate_owner"
	}
	if c.AccessCookie == "" {
		c.AccessCookie = "gate_s"
	}
	if c.Blocklist == nil {
		c.Blocklist = append([]int(nil), defaultBlocklist...)
	}
	// port gate sendiri selalu terblokir
	if _, ps, err := net.SplitHostPort(c.Listen); err == nil {
		if p, err := strconv.Atoi(ps); err == nil {
			c.Blocklist = append(c.Blocklist, p)
		}
	}
	c.hostRe = hostRegexp(c.Domain)
	return c, nil
}

func hostRegexp(domain string) *regexp.Regexp {
	return regexp.MustCompile(`^([1-9][0-9]{0,4})-dev\.` + regexp.QuoteMeta(strings.ToLower(domain)) + `$`)
}

// PortFromHost mengambil port dari host `PORT-dev.<Domain>` (tanpa membedakan
// huruf besar/kecil, suffix `:port` dibuang). Selain itu false.
func (c Config) PortFromHost(host string) (int, bool) {
	re := c.hostRe
	if re == nil { // Config dibuat tanpa Load (mis. di tes)
		re = hostRegexp(c.Domain)
	}
	h := strings.ToLower(host)
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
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
