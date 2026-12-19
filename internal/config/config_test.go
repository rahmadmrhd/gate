package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devgate/internal/ownerauth"
)

const testSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

// testHash: hash argon2id sah secara format (tidak perlu cocok dengan password apa pun).
const testHash = "$argon2id$v=19$m=32768,t=3,p=2$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"

// cfgJSON membuat JSON config sah dengan field tambahan/penimpa dari extra (potongan `"k":v`).
func cfgJSON(extra ...string) string {
	parts := append([]string{`"domain":"x.com"`, `"password_hash":"` + testHash + `"`, `"totp_secret":"` + testSecret + `"`}, extra...)
	return "{" + strings.Join(parts, ",") + "}"
}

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
	for _, b := range []string{`{"domain":"x.com","totp_secret":"` + testSecret + `"}`, `{"domain":"x.com","password_hash":"` + testHash + `"}`} {
		if _, err := Load(write(t, b)); err == nil {
			t.Errorf("harusnya error: %s", b)
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(write(t, cfgJSON(`"listen":"127.0.0.1:9090"`)))
	if err != nil {
		t.Fatal(err)
	}
	if c.PortMin != 3000 || c.PortMax != 9999 || c.MaxRunning != 8 || c.GateHost != "gate.x.com" ||
		c.OwnerCookie != "gate_owner" || c.AccessCookie != "__Host-gate_s" ||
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

func TestLoadRejectsUnknownField(t *testing.T) {
	if _, err := Load(write(t, cfgJSON(`"port_mn":3000`))); err == nil {
		t.Fatal("field tak dikenal harus galat")
	}
}

func TestLoadListenMustBeLoopback(t *testing.T) {
	for _, l := range []string{"0.0.0.0:8787", ":8787", "localhost:8787", "127.0.0.2:8787", "[::1]:8787", "127.0.0.1", "127.0.0.1:0", "127.0.0.1:99999", "127.0.0.1:abc", "127.0.0.1:+80"} {
		if _, err := Load(write(t, cfgJSON(`"listen":"`+l+`"`))); err == nil {
			t.Errorf("listen %q harus galat", l)
		}
	}
	if _, err := Load(write(t, cfgJSON(`"listen":"127.0.0.1:8787"`))); err != nil {
		t.Errorf("listen loopback sah ditolak: %v", err)
	}
}

func TestLoadRangeAndMaxRunning(t *testing.T) {
	for _, extra := range []string{`"port_min":-1`, `"port_max":65536`, `"port_min":5000,"port_max":4000`, `"max_running":-1`, `"port_max":-5`} {
		if _, err := Load(write(t, cfgJSON(extra))); err == nil {
			t.Errorf("%s harus galat", extra)
		}
	}
	c, err := Load(write(t, cfgJSON(`"port_min":1,"port_max":65535,"max_running":1`)))
	if err != nil || c.PortMin != 1 || c.PortMax != 65535 || c.MaxRunning != 1 {
		t.Errorf("batas sah ditolak: %v %+v", err, c)
	}
}

func TestLoadValidatesSecrets(t *testing.T) {
	bad := []string{
		`{"domain":"x.com","password_hash":"h","totp_secret":"` + testSecret + `"}`,
		`{"domain":"x.com","password_hash":"` + testHash + `","totp_secret":"!!!"}`,
	}
	for _, b := range bad {
		if _, err := Load(write(t, b)); err == nil {
			t.Errorf("harus galat: %s", b)
		}
	}
	// hash asli buatan HashPassword juga lolos
	h, _ := ownerauth.HashPassword("x")
	if _, err := Load(write(t, `{"domain":"x.com","password_hash":"`+h+`","totp_secret":"`+testSecret+`"}`)); err != nil {
		t.Errorf("hash asli ditolak: %v", err)
	}
}

func TestLoadBlocklistMergedWithDefault(t *testing.T) {
	c, err := Load(write(t, cfgJSON(`"blocklist":[3000,22,3000]`, `"listen":"127.0.0.1:9090"`)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []int{3000, 22, 3306, 6379, 9090} {
		if c.PortAllowed(p) {
			t.Errorf("port %d harus terblokir", p)
		}
	}
	seen := map[int]bool{}
	for _, p := range c.Blocklist {
		if seen[p] {
			t.Errorf("duplikat %d di %v", p, c.Blocklist)
		}
		seen[p] = true
	}
}

// Butir 10: data sisa setelah objek JSON ditolak.
func TestLoadRejectsTrailingData(t *testing.T) {
	good := cfgJSON()
	for name, body := range map[string]string{
		"objek kedua":  good + good,
		"sampah":       good + " xyz",
		"koma":         good + ",",
		"kurung tutup": good + "}",
	} {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: data sisa harus galat", name)
		}
	}
	if _, err := Load(write(t, good+"\n\n  \t")); err != nil {
		t.Errorf("spasi/newline di akhir harus boleh: %v", err)
	}
}

func TestLoadRejectsShortTOTPSecret(t *testing.T) {
	body := `{"domain":"x.com","password_hash":"` + testHash + `","totp_secret":"GEZDGNBVGY3TQO"}` // 8 byte
	if _, err := Load(write(t, body)); err == nil {
		t.Fatal("secret 8 byte harus galat")
	}
	body = `{"domain":"x.com","password_hash":"` + testHash + `","totp_secret":"GEZDGNBVGY3TQOJQ"}` // 10 byte
	if _, err := Load(write(t, body)); err != nil {
		t.Fatalf("secret 10 byte harus sah: %v", err)
	}
}

func TestLoadValidatesHostnames(t *testing.T) {
	bad := []string{"https://x.com", "x.com/", "x.com:443", "x.com/path", "x_y.com", "x .com", "-x.com", "x-.com", "x..com", "x.com.", "", "*.x.com", "x.com?a=1"}
	for _, d := range bad {
		if d == "" {
			continue // domain kosong ditolak oleh pemeriksaan wajib-isi
		}
		for _, field := range []string{"domain", "gate_host"} {
			var body string
			if field == "domain" {
				body = `{"domain":"` + d + `","password_hash":"` + testHash + `","totp_secret":"` + testSecret + `"}`
			} else {
				body = cfgJSON(`"gate_host":"` + d + `"`)
			}
			if _, err := Load(write(t, body)); err == nil {
				t.Errorf("%s=%q harus galat", field, d)
			}
		}
	}
	for _, d := range []string{"x.com", "dev.example.co.id", "localhost", "a-b.c1.test", "X.COM"} {
		if _, err := Load(write(t, cfgJSON(`"gate_host":"gate.`+d+`"`))); err != nil {
			t.Errorf("gate_host gate.%s sah ditolak: %v", d, err)
		}
	}
}

func TestLoadValidatesCookieNames(t *testing.T) {
	q := func(v string) string { b, _ := json.Marshal(v); return string(b) } // JSON string yang benar untuk karakter apa pun
	for _, n := range []string{"a b", "a;b", "a=b", "a,b", `a"b`, "a/b", "a(b)", "é", "a\tb", `a\b`, "a\x00b"} {
		for _, field := range []string{"owner_cookie", "access_cookie"} {
			// Pastikan JSON-nya sendiri sah: kalau tidak, tes lolos karena alasan yang salah.
			if _, err := Load(write(t, cfgJSON(`"`+field+`":`+q("ok_name")))); err != nil {
				t.Fatalf("setup: %v", err)
			}
			if _, err := Load(write(t, cfgJSON(`"`+field+`":`+q(n)))); err == nil {
				t.Errorf("%s=%q harus galat", field, n)
			}
		}
	}
	for _, n := range []string{"gate_s", "Gate-S.1", "!#$%&'*+-.^_`|~", "__Host-gate"} {
		body := cfgJSON(`"owner_cookie":`+q(n), `"access_cookie":`+q(n+"x"))
		if _, err := Load(write(t, body)); err != nil {
			t.Errorf("nama cookie sah %q ditolak: %v", n, err)
		}
	}
}

// config.example.json: placeholder password_hash/totp_secret tetap ditolak Load (harus diganti dulu).
func TestExampleConfigPlaceholdersRejected(t *testing.T) {
	if _, err := Load("../../config.example.json"); err == nil {
		t.Fatal("config.example.json dengan placeholder harus ditolak Load")
	}
}

// Putaran 10, butir 2: access_cookie "gate_s" (nama lama) tetap diterima tetapi memicu peringatan startup.
func TestLoadWarnsOnLegacyAccessCookieName(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	c, err := Load(write(t, cfgJSON(`"access_cookie":"gate_s"`)))
	if err != nil || c.AccessCookie != "gate_s" {
		t.Fatalf("nama lama harus tetap diterima: %v %q", err, c.AccessCookie)
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "__Host-") {
		t.Fatalf("peringatan tidak ada: %q", buf.String())
	}
	for _, body := range []string{cfgJSON(), cfgJSON(`"access_cookie":"__Host-gate_s"`)} {
		buf.Reset()
		if _, err := Load(write(t, body)); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "level=WARN") {
			t.Fatalf("tak boleh ada peringatan: %q", buf.String())
		}
	}
}
