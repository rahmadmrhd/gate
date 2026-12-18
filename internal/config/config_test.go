package config

import (
	"os"
	"path/filepath"
	"testing"
)

func testCfg() Config {
	return Config{Domain: "x.com", PortMin: 3000, PortMax: 9999, Blocklist: []int{5432}}
}

func TestPortFromHost(t *testing.T) {
	cases := []struct {
		host string
		port int
		ok   bool
	}{
		{"3000-dev.x.com", 3000, true},
		{"3000-DEV.X.COM", 3000, true},
		{"3000-dev.x.com:443", 3000, true},
		{"65535-dev.x.com", 65535, true},
		{"03000-dev.x.com", 0, false},
		{"0-dev.x.com", 0, false},
		{"99999-dev.x.com", 0, false},
		{"65536-dev.x.com", 0, false},
		{"abc-dev.x.com", 0, false},
		{"-dev.x.com", 0, false},
		{"3000-dev.x.com.evil.com", 0, false},
		{"3000-dev.evil.com", 0, false},
		{"evil3000-dev.x.com", 0, false},
		{"3000-dev.xxcom", 0, false},
		{"gate.x.com", 0, false},
		{"", 0, false},
	}
	c := testCfg()
	for _, tc := range cases {
		p, ok := c.PortFromHost(tc.host)
		if p != tc.port || ok != tc.ok {
			t.Errorf("PortFromHost(%q) = %d,%v; mau %d,%v", tc.host, p, ok, tc.port, tc.ok)
		}
	}
}

func TestPortAllowed(t *testing.T) {
	c := testCfg()
	for p, want := range map[int]bool{2999: false, 3000: true, 5432: false, 9999: true, 10000: false} {
		if got := c.PortAllowed(p); got != want {
			t.Errorf("PortAllowed(%d) = %v; mau %v", p, got, want)
		}
	}
}

func write(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadRejectsMissingDomain(t *testing.T) {
	if _, err := Load(write(t, `{"password_hash":"h","totp_secret":"s"}`)); err == nil {
		t.Fatal("harusnya error tanpa domain")
	}
}

func TestLoadRejectsMissingSecrets(t *testing.T) {
	for _, b := range []string{`{"domain":"x.com","totp_secret":"s"}`, `{"domain":"x.com","password_hash":"h"}`} {
		if _, err := Load(write(t, b)); err == nil {
			t.Errorf("harusnya error: %s", b)
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(write(t, `{"domain":"x.com","password_hash":"h","totp_secret":"s","listen":"127.0.0.1:9090"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.PortMin != 3000 || c.PortMax != 9999 || c.MaxRunning != 8 || c.GateHost != "gate.x.com" ||
		c.OwnerCookie != "gate_owner" || c.AccessCookie != "gate_s" ||
		len(c.ExcludeDirs) != 1 || c.ExcludeDirs[0] != ".wt" {
		t.Errorf("bawaan salah: %+v", c)
	}
	if c.PortAllowed(9090) || c.PortAllowed(3306) {
		t.Error("port Listen dan blocklist bawaan harus terblokir")
	}
	if p, ok := c.PortFromHost("4000-dev.x.com"); !ok || p != 4000 {
		t.Error("PortFromHost lewat Load gagal")
	}
}
