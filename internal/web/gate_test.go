package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devgate/internal/config"
	"devgate/internal/discover"
	"devgate/internal/links"
	"devgate/internal/ownerauth"
	"devgate/internal/runner"
	"devgate/internal/store"
)

// Secret uji RFC 6238 (sama dengan tes ownerauth).
const gateSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

type gateEnv struct {
	h      http.Handler
	svc    *links.Service
	auth   *ownerauth.Auth
	clock  time.Time
	mu     sync.Mutex
	scan   []discover.Listener
	probes map[int]string
	run    *fakeRunner
	cfg    config.Config
	st     *store.Store
	root   string
}

func newGate(t *testing.T) *gateEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, err := ownerauth.HashPassword("rahasia")
	if err != nil {
		t.Fatal(err)
	}
	e := &gateEnv{
		clock:  time.Unix(1_700_000_000, 0),
		probes: map[int]string{3000: "/home/dev/app-a", 4000: "/home/dev/app-b", 5432: "/home/dev/db"},
		scan: []discover.Listener{
			{Port: 5173, Addr: "0.0.0.0", Project: "/home/dev/vite", Cmd: "node"},
			{Port: 4321, Addr: "::1", Project: "/home/dev/astro", Cmd: "node"},
			{Port: 3000, Addr: "127.0.0.1", Project: "/home/dev/app-<b>a", Cmd: "next dev"},
			{Port: 5432, Addr: "127.0.0.1", Project: "/home/dev/db", Cmd: "postgres"},
		},
	}
	now := func() time.Time { return e.clock }
	cfg := config.Config{Domain: "example.com", GateHost: "gate.example.com", OwnerCookie: "gate_owner", AccessCookie: "gate_s", PortMin: 3000, PortMax: 9999, Blocklist: []int{5432}}
	probe := func(_ context.Context, port int) (string, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		p, ok := e.probes[port]
		return p, ok
	}
	e.svc = links.New(st, probe, cfg.PortAllowed, now)
	e.auth = ownerauth.New(hash, gateSecret, now)
	scan := func(context.Context) ([]discover.Listener, error) { return e.scan, nil }
	e.st = st
	e.run = newFakeRunner()
	e.root = t.TempDir()
	cfg.ProjectsRoot = e.root
	cfg.ExcludeDirs = []string{".wt"}
	cfg.MaxRunning = 8
	e.cfg = cfg
	e.h = Gate(cfg, e.auth, e.svc, scan, e.run, st)
	return e
}

// req mengirim request JSON; cookie opsional.
func (e *gateEnv) req(method, path, body, ctype string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *gateEnv) json(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	return e.req(method, path, body, "application/json", cookie)
}

// login masuk dengan password dan TOTP benar, mengembalikan cookie pemilik.
func (e *gateEnv) login(t *testing.T) *http.Cookie {
	t.Helper()
	body := `{"password":"rahasia","totp":"` + ownerauth.TOTPCode(gateSecret, e.clock) + `"}`
	w := e.json("POST", "/api/login", body, nil)
	if w.Code != 200 {
		t.Fatalf("login %d: %s", w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == "gate_owner" {
			return &http.Cookie{Name: c.Name, Value: c.Value}
		}
	}
	t.Fatal("cookie pemilik tidak diset")
	return nil
}

func TestProjectsRequiresLogin(t *testing.T) {
	e := newGate(t)
	if w := e.json("GET", "/api/projects", "", nil); w.Code != 401 {
		t.Fatalf("tanpa cookie: %d", w.Code)
	}
	if w := e.json("GET", "/api/projects", "", &http.Cookie{Name: "gate_owner", Value: "palsu"}); w.Code != 401 {
		t.Fatalf("cookie palsu: %d", w.Code)
	}
	for _, p := range []string{"/api/links"} {
		if w := e.json("GET", p, "", nil); w.Code != 401 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	if w := e.json("POST", "/api/open", `{"port":3000}`, nil); w.Code != 401 {
		t.Fatalf("open: %d", w.Code)
	}
}

func TestProjectsListsOnlyEligible(t *testing.T) {
	e := newGate(t)
	w := e.json("GET", "/api/projects", "", e.login(t))
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	var got []struct {
		Port int    `json:"port"`
		Name string `json:"name"`
		Cmd  string `json:"cmd"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Port != 3000 || got[0].Name != "app-<b>a" || got[0].Cmd != "next dev" {
		t.Fatalf("hasil salah: %+v", got)
	}
}

func TestOpenReturnsExchangeURL(t *testing.T) {
	e := newGate(t)
	w := e.json("POST", "/api/open", `{"port":3000}`, e.login(t))
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var out struct{ URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(out.URL)
	if err != nil || u.Scheme != "https" || u.Host != "3000-dev.example.com" || u.Path != "/" || u.Query().Get("t") == "" {
		t.Fatalf("url salah: %q", out.URL)
	}
	// token benar-benar bisa ditukar
	if _, _, err := e.svc.Exchange(context.Background(), 3000, u.Query().Get("t")); err != nil {
		t.Fatalf("exchange: %v", err)
	}
}

func TestShareRejectsBlockedPort(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	for _, port := range []int{5432, 22, 99999, 3001} { // blocklist, di luar rentang, port mati
		w := e.json("POST", "/api/links", `{"port":`+strconv.Itoa(port)+`,"label":"x"}`, c)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "port tidak tersedia") {
			t.Fatalf("port %d: %d %s", port, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "t=") {
			t.Fatalf("port %d: respons memuat token", port)
		}
	}
	if w := e.json("POST", "/api/open", `{"port":5432}`, c); w.Code != 400 {
		t.Fatalf("open port terblokir: %d", w.Code)
	}
}

func TestShareCreatesAndLists(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	w := e.json("POST", "/api/links", `{"port":3000,"label":"teman"}`, c)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var out struct {
		URL  string
		Link struct {
			ID        int64
			Port      int
			Project   string
			Label     string
			ExpiresAt string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.URL, "https://3000-dev.example.com/?t=") || out.Link.ID == 0 || out.Link.Port != 3000 || out.Link.Label != "teman" || out.Link.Project != "app-a" {
		t.Fatalf("respons salah: %+v", out)
	}
	if _, err := time.Parse(time.RFC3339, out.Link.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimPrefix(out.URL, "https://3000-dev.example.com/?t=")
	lw := e.json("GET", "/api/links", "", c)
	if lw.Code != 200 || strings.Contains(lw.Body.String(), tok) || !strings.Contains(lw.Body.String(), `"teman"`) {
		t.Fatalf("daftar salah: %d %s", lw.Code, lw.Body)
	}
}

func TestShareRejectsLongLabelAndUnknownField(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	long := strings.Repeat("a", 101)
	if w := e.json("POST", "/api/links", `{"port":3000,"label":"`+long+`"}`, c); w.Code != 400 {
		t.Fatalf("label panjang: %d", w.Code)
	}
	if w := e.json("POST", "/api/links", `{"port":3000,"label":"`+strings.Repeat("a", 100)+`"}`, c); w.Code != 200 {
		t.Fatalf("label 100: %d", w.Code)
	}
	if w := e.json("POST", "/api/links", `{"port":3000,"extra":1}`, c); w.Code != 400 {
		t.Fatalf("field asing: %d", w.Code)
	}
	huge := `{"port":3000,"label":"` + strings.Repeat("a", 70<<10) + `"}`
	if w := e.json("POST", "/api/links", huge, c); w.Code != 400 {
		t.Fatalf("body besar: %d", w.Code)
	}
}

func TestMutationRejectsNonJSON(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	cases := []struct{ method, path string }{
		{"POST", "/api/open"}, {"POST", "/api/links"}, {"DELETE", "/api/links/1"},
		{"POST", "/api/ports/3000/revoke-all"}, {"POST", "/api/logout"},
	}
	for _, tc := range cases {
		for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data"} {
			if w := e.req(tc.method, tc.path, `{"port":3000}`, ct, c); w.Code != 415 {
				t.Errorf("%s %s [%q]: %d", tc.method, tc.path, ct, w.Code)
			}
		}
	}
	if w := e.req("POST", "/api/login", `{"password":"x","totp":"1"}`, "text/plain", nil); w.Code != 415 {
		t.Errorf("login text/plain: %d", w.Code)
	}
	// charset boleh
	if w := e.req("POST", "/api/open", `{"port":3000}`, "application/json; charset=utf-8", c); w.Code != 200 {
		t.Errorf("json+charset: %d", w.Code)
	}
}

func TestRevokeEndpointStopsAccess(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	ctx := context.Background()
	share := func() (int64, string) {
		w := e.json("POST", "/api/links", `{"port":3000,"label":"a"}`, c)
		var out struct {
			URL  string
			Link struct{ ID int64 }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("share: %d %s", w.Code, w.Body)
		}
		u, _ := url.Parse(out.URL)
		sid, _, err := e.svc.Exchange(ctx, 3000, u.Query().Get("t"))
		if err != nil {
			t.Fatal(err)
		}
		return out.Link.ID, sid
	}

	id, sid := share()
	if err := e.svc.Authorize(ctx, 3000, sid); err != nil {
		t.Fatal(err)
	}
	if w := e.json("DELETE", "/api/links/"+strconv.FormatInt(id, 10), "", c); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if err := e.svc.Authorize(ctx, 3000, sid); err == nil {
		t.Fatal("sesi masih lolos setelah link dicabut")
	}
	if w := e.json("DELETE", "/api/links/abc", "", c); w.Code != 400 {
		t.Fatalf("id salah: %d", w.Code)
	}

	_, sid2 := share()
	if w := e.json("POST", "/api/ports/3000/revoke-all", "{}", c); w.Code != 200 {
		t.Fatalf("revoke-all: %d", w.Code)
	}
	if err := e.svc.Authorize(ctx, 3000, sid2); err == nil {
		t.Fatal("sesi masih lolos setelah revoke-all")
	}
	if w := e.json("GET", "/api/links", "", c); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("daftar harus kosong: %s", w.Body)
	}
	if w := e.json("POST", "/api/ports/0/revoke-all", "{}", c); w.Code != 400 {
		t.Fatalf("port 0: %d", w.Code)
	}
}

func TestLoginRequiresBothFactorsAndSetsCookie(t *testing.T) {
	e := newGate(t)
	code := ownerauth.TOTPCode(gateSecret, e.clock)
	bad := []string{
		`{"password":"rahasia","totp":"000000"}`, // kode salah
		`{"password":"salah","totp":"` + code + `"}`,
		`{"password":"rahasia"}`,
		`{"totp":"` + code + `"}`,
	}
	var msgs []string
	for _, b := range bad {
		w := e.json("POST", "/api/login", b, nil)
		if w.Code != 401 || len(w.Result().Cookies()) != 0 {
			t.Fatalf("%s: %d cookies=%v", b, w.Code, w.Result().Cookies())
		}
		msgs = append(msgs, w.Body.String())
	}
	for _, m := range msgs[1:] {
		if m != msgs[0] {
			t.Fatalf("pesan galat berbeda: %q vs %q", m, msgs[0])
		}
	}

	w := e.json("POST", "/api/login", `{"password":"rahasia","totp":"`+code+`"}`, nil)
	if w.Code != 200 {
		t.Fatalf("login benar: %d %s", w.Code, w.Body)
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookie: %v", cs)
	}
	c := cs[0]
	if c.Name != "gate_owner" || c.Value == "" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Domain != "" || c.Path != "/" {
		t.Fatalf("atribut cookie salah: %+v", c)
	}
	if d := time.Until(c.Expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("expires %v dari sekarang", d)
	}
	if w := e.json("GET", "/api/projects", "", &http.Cookie{Name: c.Name, Value: c.Value}); w.Code != 200 {
		t.Fatalf("cookie hasil login tidak valid: %d", w.Code)
	}

	// logout mematikan sesi
	cookie := &http.Cookie{Name: c.Name, Value: c.Value}
	if w := e.json("POST", "/api/logout", "{}", cookie); w.Code != 200 {
		t.Fatalf("logout: %d", w.Code)
	}
	if w := e.json("GET", "/api/projects", "", cookie); w.Code != 401 {
		t.Fatalf("setelah logout: %d", w.Code)
	}
}

func TestLoginRateLimited429(t *testing.T) {
	e := newGate(t)
	code := ownerauth.TOTPCode(gateSecret, e.clock)
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"password":"salah","totp":"000000"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Real-IP", "9.9.9.9")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("percobaan %d: %d", i, w.Code)
		}
	}
	login := func(ip string) int {
		r := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"password":"rahasia","totp":"`+code+`"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Real-IP", ip)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	if got := login("9.9.9.9"); got != 429 {
		t.Fatalf("IP terkunci: %d", got)
	}
	if got := login("8.8.8.8"); got != 200 { // IP lain tidak terkena
		t.Fatalf("IP lain: %d", got)
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:4444"
	if got := clientIP(r); got != "10.0.0.5" {
		t.Fatalf("RemoteAddr: %q", got)
	}
	r.Header.Set("X-Real-IP", "1.2.3.4")
	if got := clientIP(r); got != "1.2.3.4" {
		t.Fatalf("X-Real-IP: %q", got)
	}
	r.Header.Set("X-Real-IP", "bukan-ip")
	if got := clientIP(r); got != "10.0.0.5" {
		t.Fatalf("X-Real-IP tak valid: %q", got)
	}
}

func TestUIHeaders(t *testing.T) {
	e := newGate(t)
	for _, p := range []string{"/", "/app.js", "/style.css"} {
		w := e.req("GET", p, "", "", nil)
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("%s: %d", p, w.Code)
		}
		h := w.Header()
		if h.Get("Content-Security-Policy") != "default-src 'self'; frame-ancestors 'none'" ||
			h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" ||
			h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: header salah: %v", p, h)
		}
	}
	if w := e.req("GET", "/", "", "", nil); !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("content-type: %q", w.Header().Get("Content-Type"))
	}
	if w := e.req("GET", "/rahasia", "", "", nil); w.Code != 404 {
		t.Errorf("path asing: %d", w.Code)
	}
}

func TestUINoInnerHTML(t *testing.T) {
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("app.js memakai %s", bad)
		}
	}
}

func TestDispatchByForwardedHost(t *testing.T) {
	cfg := config.Config{Domain: "example.com", GateHost: "gate.example.com"}
	tag := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) })
	}
	h := Dispatch(cfg, tag("gate"), tag("dev"))
	cases := map[string]string{
		"gate.example.com":      "gate",
		"GATE.example.com":      "gate",
		"3000-dev.example.com":  "dev",
		"evil.example.com":      "",
		"gate.example.com.evil": "",
		"3000-dev.evil.com":     "",
		"":                      "",
	}
	for host, want := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		if host != "" {
			r.Header.Set("X-Forwarded-Host", host)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if want == "" {
			if w.Code != 404 {
				t.Errorf("host %q: %d", host, w.Code)
			}
		} else if w.Code != 200 || w.Body.String() != want {
			t.Errorf("host %q: %d %q", host, w.Code, w.Body)
		}
	}
}

// Butir N1: Sec-Fetch-Site lintas situs ditolak 403 untuk semua method; same-origin/none/tanpa header lolos.
func TestOwnerRejectsCrossSiteFetch(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	do := func(method, site string) int {
		path := "/api/links"
		if method == "DELETE" {
			path += "/1"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		if method != "GET" {
			r.Header.Set("Content-Type", "application/json")
		}
		if site != "-" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		r.AddCookie(c)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	for _, m := range []string{"GET", "POST", "DELETE"} {
		for _, site := range []string{"cross-site", "same-site", "bogus", ""} {
			if got := do(m, site); got != 403 {
				t.Errorf("%s Sec-Fetch-Site=%q: %d, mau 403", m, site, got)
			}
		}
	}
	for _, site := range []string{"same-origin", "none", "-"} {
		if got := do("GET", site); got != 200 {
			t.Errorf("GET Sec-Fetch-Site=%q: %d, mau 200", site, got)
		}
	}
	// Tanpa cookie + lintas situs tetap ditolak (tidak membocorkan apa pun).
	r := httptest.NewRequest("GET", "/api/folders", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("tanpa cookie lintas situs: %d", w.Code)
	}
}

// Putaran 17, K4: pencabutan dari baris project hanya menyentuh link yang dibuat untuk folder project itu
// (per port DAN project); tanpa project (baris manual) tetap per port.
func TestRevokeAllByProjectOnlyTouchesThatProjectsLinks(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	dirA, dirB := e.mkProject(t, "a"), e.mkProject(t, "b")
	ctx := context.Background()
	mk := func(project, label string) {
		t.Helper()
		e.mu.Lock()
		e.probes[5173] = project
		e.mu.Unlock()
		if _, _, err := e.svc.CreateShare(ctx, 5173, label); err != nil {
			t.Fatal(err)
		}
	}
	active := func() map[string]bool {
		ls, err := e.svc.ListShare(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, l := range ls {
			m[l.Label] = true
		}
		return m
	}
	mk(dirA, "A")
	mk(dirB, "B")
	mk(dirA+"/web", "A-sub") // cwd di subfolder project tetap milik A
	mk(dirA+"x", "A-mirip")  // awalan nama mirip, BUKAN subfolder A
	if got := active(); len(got) != 4 {
		t.Fatalf("setup: %v", got)
	}

	// Cabut dari baris B: hanya B.
	w := e.json("POST", "/api/ports/5173/revoke-all", `{"project":"b"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":1`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := active(); got["B"] || !got["A"] || !got["A-sub"] || !got["A-mirip"] {
		t.Fatalf("hanya link B yang boleh tercabut: %v", got)
	}
	// Cabut dari baris A: A dan subfolder A, bukan "A-mirip".
	w = e.json("POST", "/api/ports/5173/revoke-all", `{"project":"a"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":2`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if got := active(); got["A"] || got["A-sub"] || !got["A-mirip"] {
		t.Fatalf("A dan subfoldernya tercabut, A-mirip tidak: %v", got)
	}
	// Project tanpa link: 200, revoked 0, tak ada yang berubah.
	e.mkProject(t, "kosong")
	w = e.json("POST", "/api/ports/5173/revoke-all", `{"project":"kosong"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":0`) || !active()["A-mirip"] {
		t.Fatalf("project tanpa link: %d %s", w.Code, w.Body)
	}
	// Folder tak dikenal: 404 dan tidak mencabut apa pun.
	if w := e.json("POST", "/api/ports/5173/revoke-all", `{"project":"../etc"}`, c); w.Code != 404 || !active()["A-mirip"] {
		t.Fatalf("project tak dikenal: %d %s", w.Code, w.Body)
	}
	// Tanpa project (baris manual / tombol port): per port, semua link.
	if w := e.json("POST", "/api/ports/5173/revoke-all", `{}`, c); w.Code != 200 || len(active()) != 0 {
		t.Fatalf("per port: %d %v", w.Code, active())
	}
}

// Putaran 18, R1: link mencatat nama project; cwd di luar folder tetap tercabut lewat nama; link tanpa nama dan
// project lain tidak tersentuh.
func TestRevokeAllByProjectMatchesRecordedNameOutsideFolder(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "a")
	e.mkProject(t, "b")
	ctx := context.Background()
	mk := func(cwd, name, label string) {
		t.Helper()
		e.mu.Lock()
		e.probes[5173] = cwd
		e.mu.Unlock()
		if _, _, err := e.svc.CreateShareFor(ctx, 5173, label, name); err != nil {
			t.Fatal(err)
		}
	}
	mk("/srv/luar/a", "a", "luar-a")
	mk("/srv/luar/lama", "", "luar-lama")
	mk("/srv/luar/b", "b", "luar-b")
	w := e.json("POST", "/api/ports/5173/revoke-all", `{"project":"a"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":1`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	ls, _ := e.svc.ListShare(ctx)
	left := map[string]bool{}
	for _, l := range ls {
		left[l.Label] = true
	}
	if left["luar-a"] || !left["luar-lama"] || !left["luar-b"] {
		t.Fatalf("sisa: %v", left)
	}
}

// Putaran 18, R5: field `project` tak ada = per port; ada tetapi null/""/bukan string = 400 (tidak jatuh ke per port).
func TestRevokeAllProjectFieldValidation(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "a")
	ctx := context.Background()
	e.mu.Lock()
	e.probes[5173] = "/home/dev/lain"
	e.mu.Unlock()
	if _, _, err := e.svc.CreateShare(ctx, 5173, "x"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"project":null}`, `{"project":""}`, `{"project":5}`, `{"project":["a"]}`, `{"project":{}}`} {
		if w := e.json("POST", "/api/ports/5173/revoke-all", body, c); w.Code != 400 {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if ls, _ := e.svc.ListShare(ctx); len(ls) != 1 {
		t.Fatalf("400 tidak boleh mencabut apa pun: %v", ls)
	}
	if w := e.json("POST", "/api/ports/5173/revoke-all", `{}`, c); w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":1`) {
		t.Fatalf("tanpa field = per port: %d %s", w.Code, w.Body)
	}
}

// Putaran 18, R6: symlink di dalam projects_root diselesaikan oleh projects.Resolve (Dir = jalur nyata), jadi baris
// project lewat nama alias mencabut link yang dibuat untuk cwd nyatanya, tanpa EvalSymlinks di links.Service.
func TestRevokeAllByProjectViaSymlinkInsideRoot(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	real := e.mkProject(t, "asli")
	if err := os.Symlink(real, filepath.Join(e.root, "alias")); err != nil {
		t.Skip("symlink tidak didukung")
	}
	realDir, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.probes[5173] = realDir // cwd proses selalu jalur nyata
	e.mu.Unlock()
	if _, _, err := e.svc.CreateShare(context.Background(), 5173, "x"); err != nil {
		t.Fatal(err)
	}
	w := e.json("POST", "/api/ports/5173/revoke-all", `{"project":"alias"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":1`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// Putaran 18, R1 (putaran 19, T1): link yang dibuat lewat API mencatat nama project dari pemilik listener (grup proses) atau dari cwd
// listener di bawah folder project; tak diketahui -> kosong.
func TestCreateLinkRecordsProjectName(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	dirApp := e.mkProject(t, "app")
	e.mkProject(t, "jalan")
	realApp, _ := filepath.EvalSymlinks(dirApp)
	e.run.owner[3001] = "jalan" // pemilik listener 127.0.0.1:3001 lewat grup proses
	e.scan = []discover.Listener{
		{Port: 3000, Addr: "127.0.0.1", PID: 1, Project: realApp + "/web"},  // cwd di subfolder project app
		{Port: 3001, Addr: "127.0.0.1", PID: 2, Project: "/srv/luar/jalan"}, // runner: running di 3001
		{Port: 4000, Addr: "127.0.0.1", PID: 3, Project: "/srv/manual"},     // server manual di luar folder
	}
	e.mu.Lock()
	e.probes[3000], e.probes[3001], e.probes[4000] = realApp+"/web", "/srv/luar/jalan", "/srv/manual"
	e.mu.Unlock()
	for _, port := range []int{3000, 3001, 4000} {
		if w := e.json("POST", "/api/links", `{"port":`+itoa(int64(port))+`,"label":"p`+itoa(int64(port))+`"}`, c); w.Code != 200 {
			t.Fatalf("%d: %d %s", port, w.Code, w.Body)
		}
	}
	ls, _ := e.svc.ListShare(context.Background())
	got := map[string]string{}
	for _, l := range ls {
		got[l.Label] = l.ProjectName
	}
	if got["p3000"] != "app" || got["p3001"] != "jalan" || got["p4000"] != "" {
		t.Fatalf("nama project tercatat: %v", got)
	}
}

// Putaran 19, T1/T2: A blocked di [::1]:5173 dan proses lain (B, bukan milik runner) di 127.0.0.1:5173: link di 5173
// TIDAK boleh bernama A (Status.Port lama menebak A); pencabutan dari baris A tidak menyentuhnya. Port kedua project
// multi-port (cwd di luar folder) bernama benar; port tak dikenal runner -> kosong.
func TestProjectNameFromListenerOwnerNotStatusPort(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	e.mkProject(t, "a")
	e.mkProject(t, "multi")
	e.run.status["a"] = runner.Status{Project: "a", State: runner.StateBlocked, Port: 5173}
	e.run.owner[3002] = "multi" // port kedua multi, cwd di luar folder project
	e.scan = []discover.Listener{
		{Port: 5173, Addr: "::1", PID: 10, Project: "/srv/luar/a"},
		{Port: 5173, Addr: "127.0.0.1", PID: 20, Project: "/srv/b"},
		{Port: 3002, Addr: "127.0.0.1", PID: 30, Project: "/srv/luar/multi"},
		{Port: 6000, Addr: "127.0.0.1", PID: 40, Project: "/srv/lain"},
	}
	e.mu.Lock()
	e.probes[5173], e.probes[3002], e.probes[6000] = "/srv/b", "/srv/luar/multi", "/srv/lain"
	e.mu.Unlock()
	for _, port := range []string{"5173", "3002", "6000"} {
		if w := e.json("POST", "/api/links", `{"port":`+port+`,"label":"p`+port+`"}`, c); w.Code != 200 {
			t.Fatalf("%s: %d %s", port, w.Code, w.Body)
		}
	}
	ls, _ := e.svc.ListShare(context.Background())
	got := map[string]string{}
	for _, l := range ls {
		got[l.Label] = l.ProjectName
	}
	if got["p5173"] != "" || got["p3002"] != "multi" || got["p6000"] != "" {
		t.Fatalf("nama project tercatat: %v", got)
	}
	e.run.ports["a"] = 5173
	w := e.json("POST", "/api/ports/5173/revoke-all", `{"project":"a"}`, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked":0`) {
		t.Fatalf("baris A tidak boleh mencabut link B: %d %s", w.Code, w.Body)
	}
}

// Putaran 20, V2: port yang ditolak (di luar rentang atau diblokir) tidak memicu scan listener untuk nama project.
func TestCreateLinkRejectedPortDoesNotScan(t *testing.T) {
	e := newGate(t)
	c := e.login(t)
	scans := 0
	e.h = Gate(e.cfg, e.auth, e.svc, func(context.Context) ([]discover.Listener, error) { scans++; return e.scan, nil }, e.run, e.st)
	for _, port := range []string{"80", "5432", "70000"} {
		for _, path := range []string{"/api/links", "/api/open"} {
			if w := e.json("POST", path, `{"port":`+port+`}`, c); w.Code != 400 {
				t.Fatalf("%s %s: %d %s", path, port, w.Code, w.Body)
			}
		}
	}
	if scans != 0 {
		t.Fatalf("port ditolak memicu %d scan", scans)
	}
	if w := e.json("POST", "/api/links", `{"port":3000}`, c); w.Code != 200 || scans != 1 {
		t.Fatalf("port sah: %d scans=%d", w.Code, scans)
	}
}
