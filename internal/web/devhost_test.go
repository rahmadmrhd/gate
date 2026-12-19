package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"devgate/internal/config"
	"devgate/internal/links"
)

const (
	testHost = "3000-dev.example.com"
	goodSID  = "sid-ok"
	goodTok  = "tok-ok-012345678901234567890123456789012345" // 43 karakter: berbentuk token Gate
)

// fakeSvc: hanya (port 3000, goodSID) dan (port 3000, goodTok) yang lolos.
type fakeSvc struct {
	calls      int
	exp        time.Time
	knownErr   error    // bila diisi, KnownToken mengembalikan galat ini
	knownCalls []string // token yang diperiksa KnownToken, berurutan
	reuse      bool     // bila true, Exchange memakai ulang sesi goodSID yang dibawa request
	curSeen    []string // nilai cookie akses yang diteruskan ke ExchangeWithSession
}

func (f *fakeSvc) Authorize(_ context.Context, port int, sid string) error {
	f.calls++
	if port == 3000 && sid == goodSID {
		return nil
	}
	return links.ErrDenied
}

func (f *fakeSvc) ExchangeWithSession(_ context.Context, port int, tok, cur string) (string, time.Time, error) {
	f.calls++
	f.curSeen = append(f.curSeen, cur)
	if port == 3000 && tok == goodTok {
		if cur == goodSID && f.reuse {
			return "", time.Time{}, nil // sesi yang dibawa milik link yang sama: pakai ulang
		}
		return goodSID, f.exp, nil
	}
	return "", time.Time{}, links.ErrDenied
}

// KnownToken: hanya goodTok dan tokShape (token Gate yang sudah tak berlaku) yang pernah diterbitkan.
func (f *fakeSvc) KnownToken(_ context.Context, tok string) (bool, error) {
	f.knownCalls = append(f.knownCalls, tok)
	if f.knownErr != nil {
		return false, f.knownErr
	}
	return tok == goodTok || tok == tokShape, nil
}

func newDev(cookie string) (http.Handler, *fakeSvc) {
	f := &fakeSvc{exp: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	return DevHost(config.Config{Domain: "example.com", AccessCookie: cookie}, f), f
}

func do(h http.Handler, path, host, uri, cookieName, cookieVal string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	if host != "" {
		r.Header.Set("X-Forwarded-Host", host)
	}
	if uri != "" {
		r.Header.Set("X-Original-URI", uri)
	}
	if cookieName != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: cookieVal})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func isDenied(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != 401 || w.Body.String() != "unauthorized" {
		t.Fatalf("want 401 unauthorized, got %d %q", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type %q", ct)
	}
}

func TestAuthDeniesWithoutCookie(t *testing.T) {
	h, _ := newDev("gate_s")
	isDenied(t, do(h, "/_auth", testHost, "", "", ""))
}

func TestAuthAllowsValidCookie(t *testing.T) {
	h, _ := newDev("gate_s")
	if w := do(h, "/_auth", testHost, "", "gate_s", goodSID); w.Code != 204 {
		t.Fatalf("want 204, got %d", w.Code)
	}
	// Review Focus 3: cookie port 3000 dipakai di host port lain.
	isDenied(t, do(h, "/_auth", "4000-dev.example.com", "", "gate_s", goodSID))
}

func TestExchangeRedirectsWithoutToken(t *testing.T) {
	h, f := newDev("__Host-gate_s")
	w := do(h, "/exchange", testHost, "/app/page?t="+goodTok, "", "")
	if w.Code != 302 {
		t.Fatalf("want 302, got %d", w.Code)
	}
	loc := w.Header().Get("Location")
	if loc != "/app/page" || strings.Contains(loc, "t=") || strings.Contains(loc, goodTok) {
		t.Fatalf("Location %q", loc)
	}
	if w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("header: %v", w.Header())
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookies %v", cs)
	}
	c := cs[0]
	if c.Name != "__Host-gate_s" || c.Path != "/" || c.Value != goodSID || c.Domain != "" || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || !c.Expires.Equal(f.exp) {
		t.Fatalf("cookie %+v", c)
	}
	// Syarat awalan __Host- (RFC 6265bis): Secure, Path=/, tanpa Domain; tanpa itu browser menolak cookie.
	if sc := w.Header().Get("Set-Cookie"); !strings.HasPrefix(sc, "__Host-gate_s=") || !strings.Contains(sc, "; Secure") || !strings.Contains(sc, "; Path=/;") {
		t.Fatalf("Set-Cookie tak memenuhi syarat __Host-: %s", sc)
	}
	if strings.Contains(w.Header().Get("Set-Cookie"), "Domain") {
		t.Fatalf("Set-Cookie berisi Domain: %s", w.Header().Get("Set-Cookie"))
	}
}

func TestExchangePreservesOtherQuery(t *testing.T) {
	h, _ := newDev("gate_s")
	for uri, want := range map[string]string{
		"/a?x=1&t=" + goodTok:            "/a?x=1",
		"/a?t=" + goodTok + "&x=1&y=%20": "/a?x=1&y=%20",
		"/a?x=1&t=" + goodTok + "&z=2":   "/a?x=1&z=2",
	} {
		w := do(h, "/exchange", testHost, uri, "", "")
		if w.Code != 302 || w.Header().Get("Location") != want {
			t.Errorf("%s -> %d %q, want %q", uri, w.Code, w.Header().Get("Location"), want)
		}
	}
}

func TestExchangeDeniedCases(t *testing.T) {
	h, _ := newDev("gate_s")
	isDenied(t, do(h, "/exchange", testHost, "/a", "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/a?t=", "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/a?t=salah", "", ""))
	isDenied(t, do(h, "/exchange", "4000-dev.example.com", "/a?t="+goodTok, "", ""))
}

func TestWeirdHostsAre401NoPanic(t *testing.T) {
	hosts := []string{
		"0-dev", "03000-dev", "99999-dev", "abc-dev",
		"0-dev.example.com", "03000-dev.example.com", "99999-dev.example.com",
		"abc-dev.example.com", "3000-dev.evil.com", "3000-dev.example.com.evil.com", "",
	}
	for _, host := range hosts {
		h, f := newDev("gate_s")
		isDenied(t, do(h, "/_auth", host, "", "gate_s", goodSID))
		isDenied(t, do(h, "/exchange", host, "/a?t="+goodTok, "", ""))
		if f.calls != 0 {
			t.Errorf("host %q menyentuh service", host)
		}
	}
}

func TestWeirdHostsThroughDispatch(t *testing.T) {
	cfg := config.Config{Domain: "example.com", GateHost: "gate.example.com", AccessCookie: "gate_s"}
	gateStub := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("gate")) })
	// Host dalam domain tapi port tak sah: DevHost membalas 401 polos yang seragam.
	for _, host := range []string{
		"99999-dev.example.com", "65536-dev.example.com", "100000-dev.example.com", "0-dev.example.com",
		"03000-dev.example.com", "abc-dev.example.com", "-dev.example.com", "ABC-DEV.Example.com",
		"99999-dev.example.com:443",
	} {
		f := &fakeSvc{}
		h := Dispatch(cfg, gateStub, DevHost(cfg, f))
		for _, path := range []string{"/_auth", "/exchange"} {
			w := do(h, path, host, "/a?t="+goodTok, "gate_s", goodSID)
			isDenied(t, w)
		}
		if f.calls != 0 {
			t.Errorf("host %q menyentuh service", host)
		}
	}
	// Host di luar domain: 404 polos dari Dispatch, DevHost tak tersentuh.
	for _, host := range []string{"0-dev", "03000-dev", "99999-dev", "abc-dev", "3000-dev.evil.com", "3000-dev.example.com.evil.com", ""} {
		f := &fakeSvc{}
		h := Dispatch(cfg, gateStub, DevHost(cfg, f))
		if w := do(h, "/_auth", host, "", "gate_s", goodSID); w.Code != 404 || f.calls != 0 {
			t.Errorf("host %q: %d calls=%d", host, w.Code, f.calls)
		}
	}
	// Host sah tetap sampai ke DevHost.
	h := Dispatch(cfg, gateStub, DevHost(cfg, &fakeSvc{}))
	if w := do(h, "/_auth", "3000-dev.example.com", "", "gate_s", goodSID); w.Code != 204 {
		t.Fatalf("host sah: %d", w.Code)
	}
	if w := do(h, "/_auth", "3000-dev.example.com:8443", "", "gate_s", goodSID); w.Code != 204 {
		t.Fatalf("host sah + port: %d", w.Code)
	}
	if w := do(h, "/", "gate.example.com", "", "", ""); w.Body.String() != "gate" {
		t.Fatalf("host gate: %q", w.Body)
	}
}

// tokShape: 43 karakter base64url, bentuk token Gate.
const tokShape = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_abcde"

func TestAuthTokenParamForcesExchangeEvenWithValidCookie(t *testing.T) {
	if len(tokShape) != 43 {
		t.Fatalf("tokShape %d", len(tokShape))
	}
	h, _ := newDev("gate_s")
	for _, uri := range []string{"/?t=" + tokShape, "/a?x=1&t=" + tokShape, "/a?t=" + tokShape + "&y=2"} {
		isDenied(t, do(h, "/_auth", testHost, uri, "gate_s", goodSID))
	}
	// Parameter `t` lain (timestamp Vite, panjang beda) tidak memicu.
	for _, uri := range []string{"/x.js?t=123", "/x.js?t=1700000000000", "/?t=" + tokShape + "x", "/?t=" + tokShape[:42], "/?t=" + tokShape[:42] + "%2F", "/?token=" + tokShape, "/"} {
		if w := do(h, "/_auth", testHost, uri, "gate_s", goodSID); w.Code != 204 {
			t.Errorf("%s: %d", uri, w.Code)
		}
	}
}

func TestExchangeFailWithValidCookieRedirectsClean(t *testing.T) {
	h, _ := newDev("gate_s")
	w := do(h, "/exchange", testHost, "/app?x=1&t="+tokShape, "gate_s", goodSID)
	if w.Code != 302 || w.Header().Get("Location") != "/app?x=1" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Location"))
	}
	if w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("header: %v", w.Header())
	}
	if len(w.Result().Cookies()) != 0 {
		t.Fatalf("tak boleh set cookie: %v", w.Result().Cookies())
	}
	// Tanpa cookie, atau cookie tak sah: tetap 401.
	isDenied(t, do(h, "/exchange", testHost, "/app?t="+tokShape, "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/app?t="+tokShape, "gate_s", "sid-salah"))
	// Cookie sah milik port lain tidak menolong.
	isDenied(t, do(h, "/exchange", "4000-dev.example.com", "/app?t="+tokShape, "gate_s", goodSID))
	// Token sah: 302 + cookie, seperti sebelumnya.
	w = do(h, "/exchange", testHost, "/app?t="+goodTok, "gate_s", goodSID)
	if w.Code != 302 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("token sah: %d %v", w.Code, w.Result().Cookies())
	}
}

func TestDeadPortAndNoCookieSameResponse(t *testing.T) {
	h, _ := newDev("gate_s")
	noCookie := do(h, "/_auth", testHost, "", "", "")
	deadPort := do(h, "/_auth", testHost, "", "gate_s", "sesi-port-mati")
	badHost := do(h, "/_auth", "0-dev.example.com", "", "gate_s", goodSID)
	for _, w := range []*httptest.ResponseRecorder{deadPort, badHost} {
		if w.Code != noCookie.Code || w.Body.String() != noCookie.Body.String() ||
			w.Header().Get("Content-Type") != noCookie.Header().Get("Content-Type") {
			t.Fatalf("beda respons: %d %q vs %d %q", w.Code, w.Body, noCookie.Code, noCookie.Body)
		}
	}
	isDenied(t, noCookie)
}

func TestOpenRedirectBlocked(t *testing.T) {
	h, _ := newDev("gate_s")
	for _, uri := range []string{
		"//evil.com/x?t=" + goodTok,
		"http://evil.com?t=" + goodTok,
		"http://evil.com/?t=" + goodTok,
		"/\\evil.com?t=" + goodTok,
		"evil.com?t=" + goodTok,
	} {
		w := do(h, "/exchange", testHost, uri, "", "")
		if w.Code != 302 || w.Header().Get("Location") != "/" {
			t.Errorf("%q -> %d %q", uri, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestCookieNameFromConfig(t *testing.T) {
	h, _ := newDev("kuki_lain")
	w := do(h, "/exchange", testHost, "/?t="+goodTok, "", "")
	cs := w.Result().Cookies()
	if len(cs) != 1 || cs[0].Name != "kuki_lain" {
		t.Fatalf("cookies %v", cs)
	}
	if w := do(h, "/_auth", testHost, "", "kuki_lain", goodSID); w.Code != 204 {
		t.Fatalf("want 204, got %d", w.Code)
	}
	// cookie dengan nama bawaan tidak dibaca
	isDenied(t, do(h, "/_auth", testHost, "", "gate_s", goodSID))
}

func TestGoodTokHasTokenShape(t *testing.T) {
	if !isTokenShape(goodTok) {
		t.Fatalf("goodTok %q (%d) harus berbentuk token", goodTok, len(goodTok))
	}
}

// Butir 8: parameter `t` berbentuk token tetapi TIDAK dikenal tabel links milik app dev: diteruskan apa adanya.
func TestUnknownTokenShapedParamIsPassedToApp(t *testing.T) {
	h, _ := newDev("gate_s")
	unknown := strings.Repeat("Z", 43)
	if !isTokenShape(unknown) {
		t.Fatal("setup")
	}
	// Dengan cookie sah: 204 (lanjut ke app), bukan dipaksa lewat @exchange.
	if w := do(h, "/_auth", testHost, "/x?t="+unknown, "gate_s", goodSID); w.Code != 204 {
		t.Fatalf("t milik app harus lolos: %d", w.Code)
	}
	// Tanpa cookie tetap 401, dan /exchange tidak menukar apa pun (tidak ada token Gate): 401, bukan 302.
	isDenied(t, do(h, "/_auth", testHost, "/x?t="+unknown, "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/x?t="+unknown, "", ""))
	// Token Gate yang dikenal (walau sudah tak berlaku) tetap memaksa lewat @exchange.
	isDenied(t, do(h, "/_auth", testHost, "/x?t="+tokShape, "gate_s", goodSID))
}

func TestSplitTokenPicksFirstGateTokenAndDropsAllT(t *testing.T) {
	isGate := func(v string) bool { return v == goodTok }
	// t milik app di depan, token Gate di belakang: token Gate dipilih, semua t dibuang.
	tok, rest := splitToken("t=1700000000000&x=1&t="+goodTok+"&y=2&t=zzz", isGate)
	if tok != goodTok || rest != "x=1&y=2" {
		t.Fatalf("tok=%q rest=%q", tok, rest)
	}
	// Tanpa token Gate: tok kosong.
	if tok, _ := splitToken("t=1&t=2", isGate); tok != "" {
		t.Fatalf("tok=%q", tok)
	}
	// Dua token Gate: yang pertama.
	g2 := func(v string) bool { return v == "a" || v == "b" }
	if tok, _ := splitToken("t=b&t=a", g2); tok != "b" {
		t.Fatalf("tok=%q", tok)
	}
}

// Butir N4 lewat handler: t milik app (non-token) mendahului token Gate yang sah: tetap ditukar.
func TestExchangePicksGateTokenAmongMultipleT(t *testing.T) {
	h, _ := newDev("gate_s")
	w := do(h, "/exchange", testHost, "/a?t=123&x=1&t="+goodTok, "", "")
	if w.Code != 302 || w.Header().Get("Location") != "/a?x=1" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Location"))
	}
}

// Butir 7b: lebih dari satu cookie akses di header Cookie mentah ditolak walau salah satunya sah.
func TestDuplicateAccessCookieDenied(t *testing.T) {
	h, _ := newDev("gate_s")
	mk := func(path, uri string, cookies ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Forwarded-Host", testHost)
		r.Header.Set("X-Original-URI", uri)
		for _, c := range cookies {
			r.Header.Add("Cookie", c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := mk("/_auth", "/", "gate_s="+goodSID); w.Code != 204 {
		t.Fatalf("satu cookie sah harus lolos: %d", w.Code)
	}
	for _, cs := range map[string][]string{
		"satu baris, sah dulu":  {"gate_s=" + goodSID + "; a=1; gate_s=lain"},
		"satu baris, sah kedua": {"gate_s=lain; gate_s=" + goodSID},
		"dua baris Cookie":      {"gate_s=" + goodSID, "gate_s=lain"},
		"tanpa spasi pemisah":   {"gate_s=" + goodSID + ";gate_s=lain"},
	} {
		isDenied(t, mk("/_auth", "/", cs...))
	}
	// Penukaran token sah pun ditolak bila sudah ada dua cookie akses.
	isDenied(t, mk("/exchange", "/?t="+goodTok, "gate_s=a; gate_s=b"))
	// Nama mirip tidak dihitung.
	if w := mk("/_auth", "/", "xgate_s=1; gate_s="+goodSID+"; gate_s_x=2"); w.Code != 204 {
		t.Fatalf("nama mirip tidak boleh dihitung: %d", w.Code)
	}
}

// Putaran 10, butir 3: spasi Unicode di nama bukan spasi/tab, jadi nama itu BUKAN cookie akses (tidak ganda).
func TestDuplicateAccessCookieUnicodeSpaceNotDuplicate(t *testing.T) {
	h, _ := newDev("gate_s")
	for _, sp := range []string{"\u2000", "\u00a0", "\u0085"} {
		r := httptest.NewRequest("GET", "/_auth", nil)
		r.Header.Set("X-Forwarded-Host", testHost)
		r.Header.Set("Cookie", "gate_s="+goodSID+"; gate_s"+sp+"=lain")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatalf("spasi %q: nama beda tak boleh dihitung ganda: %d", sp, w.Code)
		}
	}
}

// Putaran perbaikan 3, butir 3: nama cookie dengan spasi sebelum `=` tetap dihitung sebagai cookie akses.
func TestDuplicateAccessCookieWithSpaceBeforeEquals(t *testing.T) {
	h, _ := newDev("gate_s")
	mk := func(cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/_auth", nil)
		r.Header.Set("X-Forwarded-Host", testHost)
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// Go membaca `gate_s =x` sebagai cookie gate_s; harus ikut dihitung sebagai duplikat.
	for _, c := range []string{
		"gate_s=" + goodSID + "; gate_s =lain",
		"gate_s =lain; gate_s=" + goodSID,
		"gate_s=" + goodSID + ";  gate_s \t=lain",
	} {
		isDenied(t, mk(c))
	}
	// Satu cookie bernama dengan spasi tetap satu: tidak ditolak karena duplikat.
	if w := mk("gate_s =" + goodSID); w.Code != 204 {
		t.Fatalf("satu cookie dengan spasi harus lolos: %d", w.Code)
	}
}

// Putaran perbaikan 9, butir 3 (menggantikan "selebihnya diabaikan" putaran 3, butir 4): lebih dari
// maxTokenChecks parameter `t` berbentuk token -> 401 polos (fail-closed) di /_auth dan /exchange.
func TestTooManyTokenShapedParamsDenied(t *testing.T) {
	h, f := newDev("gate_s")
	var q []string
	for i := 0; i < 10; i++ {
		q = append(q, "t="+strings.Repeat(string(rune('A'+i)), 43))
	}
	// /_auth: walau cookie sah, 401; tak ada query DB.
	isDenied(t, do(h, "/_auth", testHost, "/?"+strings.Join(q, "&"), "gate_s", goodSID))
	if len(f.knownCalls) != 0 {
		t.Fatalf("KnownToken tak boleh dipanggil: %v", f.knownCalls)
	}
	// 5 t berbentuk token, yang ke-5 token Gate sah: tetap 401 di keduanya dan tidak ada sesi dibuat.
	uri := "/?" + strings.Join(q[:4], "&") + "&t=" + goodTok
	isDenied(t, do(h, "/exchange", testHost, uri, "", ""))
	isDenied(t, do(h, "/_auth", testHost, uri, "gate_s", goodSID))
	if f.calls != 0 { // 401 sebelum Authorize/Exchange
		t.Fatalf("Authorize/Exchange dipanggil %d kali", f.calls)
	}
	// Tepat 4 (token Gate sah di urutan ke-4) masih ditukar.
	uri = "/?" + strings.Join(q[:3], "&") + "&t=" + goodTok
	if w := do(h, "/exchange", testHost, uri, "", ""); w.Code != 302 {
		t.Fatalf("token di urutan ke-4 harus ditukar: %d", w.Code)
	}
	// Parameter t yang tidak berbentuk token tidak memakai jatah.
	uri = "/?t=1&t=2&t=3&t=4&t=5&t=" + goodTok
	if w := do(h, "/exchange", testHost, uri, "", ""); w.Code != 302 {
		t.Fatalf("t non-token tak boleh memakai jatah: %d", w.Code)
	}
	// Token Gate di urutan pertama + 4 token-shaped lain (total 5): tetap 401.
	uri = "/?t=" + goodTok + "&" + strings.Join(q[:4], "&")
	isDenied(t, do(h, "/exchange", testHost, uri, "", ""))
}

// Putaran perbaikan 9, butir 2: cookie akses sah untuk link yang sama diteruskan ke service; bila dipakai
// ulang, respons 302 bersih TANPA Set-Cookie baru.
func TestExchangeReusesValidSessionNoNewCookie(t *testing.T) {
	h, f := newDev("gate_s")
	f.reuse = true
	w := do(h, "/exchange", testHost, "/p?a=1&t="+goodTok, "gate_s", goodSID)
	if w.Code != 302 || w.Header().Get("Location") != "/p?a=1" {
		t.Fatalf("want 302 /p?a=1, got %d %q", w.Code, w.Header().Get("Location"))
	}
	if sc := w.Header().Get("Set-Cookie"); sc != "" {
		t.Fatalf("tak boleh ada Set-Cookie saat sesi dipakai ulang: %q", sc)
	}
	if len(f.curSeen) != 1 || f.curSeen[0] != goodSID {
		t.Fatalf("cookie akses tidak diteruskan: %v", f.curSeen)
	}
	// Tanpa cookie: sesi baru + Set-Cookie.
	w = do(h, "/exchange", testHost, "/?t="+goodTok, "", "")
	if w.Code != 302 || w.Header().Get("Set-Cookie") == "" {
		t.Fatalf("tanpa cookie harus sesi baru: %d %q", w.Code, w.Header().Get("Set-Cookie"))
	}
	// Dua cookie akses: ditolak (tidak diteruskan sebagai sesi).
	r := httptest.NewRequest("GET", "/exchange", nil)
	r.Header.Set("X-Forwarded-Host", testHost)
	r.Header.Set("X-Original-URI", "/?t="+goodTok)
	r.Header.Add("Cookie", "gate_s="+goodSID+"; gate_s="+goodSID)
	ww := httptest.NewRecorder()
	h.ServeHTTP(ww, r)
	isDenied(t, ww)
}

// Putaran perbaikan 3, butir 5: galat DB saat memeriksa token -> 401 di /_auth dan /exchange (tidak diloloskan),
// walau cookie sah.
func TestKnownTokenDBErrorDenies(t *testing.T) {
	h, f := newDev("gate_s")
	f.knownErr = errors.New("db mati")
	isDenied(t, do(h, "/_auth", testHost, "/x?t="+tokShape, "gate_s", goodSID))
	isDenied(t, do(h, "/_auth", testHost, "/x?t="+tokShape, "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/x?t="+goodTok, "", ""))
	isDenied(t, do(h, "/exchange", testHost, "/x?t="+goodTok, "gate_s", goodSID))
	// Tanpa parameter berbentuk token, DB tidak disentuh dan request sah tetap lolos.
	if w := do(h, "/_auth", testHost, "/x?t=123", "gate_s", goodSID); w.Code != 204 {
		t.Fatalf("tanpa token berbentuk, harus 204: %d", w.Code)
	}
}

// Putaran 13, G4: nama dan nilai parameter di-percent-decode seperti parser app dev. Token Gate yang disamarkan
// (`%74=`, nilai ber-escape) tidak boleh lolos ke app dev, di /_auth maupun /exchange.
func TestEncodedTokenParamsCannotSmuggleToApp(t *testing.T) {
	h, f := newDev("gate_s")
	encLast := tokShape[:42] + "%65" // "%65" = "e": mendecode ke tokShape
	for _, q := range []string{
		"%74=" + tokShape, "%54=" + tokShape, // %54 = "T" -> bukan t: lihat di bawah
		"t=" + encLast, "%74=" + encLast, "a=1&%74=" + tokShape + "&b=2", "t=1&%74=" + tokShape,
	} {
		if strings.HasPrefix(q, "%54=") {
			// "T" huruf besar bukan `t`: diteruskan ke app (204), bukan token Gate.
			if w := do(h, "/_auth", testHost, "/?"+q, "gate_s", goodSID); w.Code != 204 {
				t.Errorf("%s: harus diteruskan (%d)", q, w.Code)
			}
			continue
		}
		// /_auth: dengan cookie sah tetap 401 (harus lewat /exchange); tanpa cookie 401.
		isDenied(t, do(h, "/_auth", testHost, "/?"+q, "gate_s", goodSID))
		isDenied(t, do(h, "/_auth", testHost, "/?"+q, "", ""))
	}
	// /exchange: token goodTok yang disamarkan tetap ditukar dan SEMUA bentuk `t` hilang dari Location.
	encGood := goodTok[:42] + "%" + strings.ToUpper(strings.TrimPrefix(fmtHex(goodTok[42]), "0x"))
	for _, q := range []string{"%74=" + goodTok, "t=" + encGood, "%74=" + encGood, "x=1&%74=" + goodTok + "&t=zz"} {
		for _, ck := range []struct{ n, v string }{{"", ""}, {"gate_s", goodSID}} {
			w := do(h, "/exchange", testHost, "/p?"+q, ck.n, ck.v)
			loc := w.Header().Get("Location")
			if w.Code != 302 || strings.Contains(loc, "74=") || strings.Contains(loc, "t=") || strings.Contains(loc, goodTok) {
				t.Errorf("%s (cookie %q): %d Location=%q", q, ck.n, w.Code, loc)
			}
		}
	}
	// Token tak dikenal yang disamarkan tetap parameter app (bukan token Gate): diteruskan.
	unknown := strings.Repeat("Z", 42) + "%41"
	if w := do(h, "/_auth", testHost, "/?%74="+unknown, "gate_s", goodSID); w.Code != 204 {
		t.Errorf("token tak dikenal ber-escape harus diteruskan: %d", w.Code)
	}
	// Hitungan fail-closed memakai bentuk setelah decode: 5 `%74=` berbentuk token -> 401.
	var q []string
	for i := 0; i < 5; i++ {
		q = append(q, "%74="+strings.Repeat(string(rune('A'+i)), 42)+"%41")
	}
	f.knownCalls = nil
	isDenied(t, do(h, "/_auth", testHost, "/?"+strings.Join(q, "&"), "gate_s", goodSID))
	isDenied(t, do(h, "/exchange", testHost, "/?"+strings.Join(q, "&")+"&t="+goodTok, "", ""))
	if len(f.knownCalls) != 0 {
		t.Errorf("fail-closed tak boleh query DB: %v", f.knownCalls)
	}
}

func fmtHex(b byte) string {
	return "0x" + strings.ToUpper(string("0123456789abcdef"[b>>4])+string("0123456789abcdef"[b&15]))
}

func TestSplitTokenDecodesNameAndValue(t *testing.T) {
	isGate := func(v string) bool { return v == goodTok }
	enc := goodTok[:42] + "%" + strings.TrimPrefix(fmtHex(goodTok[42]), "0x")
	for _, q := range []string{"%74=" + goodTok, "t=" + enc, "%74=" + enc, "%74=" + goodTok + "&t=1"} {
		tok, rest := splitToken("x=1&"+q+"&y=2", isGate)
		if tok != goodTok || rest != "x=1&y=2" {
			t.Errorf("%s: tok=%q rest=%q", q, tok, rest)
		}
	}
	// %zz rusak di nama atau nilai: bukan `t` / bukan token; parameter lain utuh.
	if tok, rest := splitToken("t%zz=1&t=%zz&y=2", isGate); tok != "" || rest != "t%zz=1&y=2" {
		t.Errorf("tok=%q rest=%q", tok, rest)
	}
}
