package web

import (
	"context"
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
	goodTok  = "tok-ok"
)

// fakeSvc: hanya (port 3000, goodSID) dan (port 3000, goodTok) yang lolos.
type fakeSvc struct {
	calls int
	exp   time.Time
}

func (f *fakeSvc) Authorize(_ context.Context, port int, sid string) error {
	f.calls++
	if port == 3000 && sid == goodSID {
		return nil
	}
	return links.ErrDenied
}

func (f *fakeSvc) Exchange(_ context.Context, port int, tok string) (string, time.Time, error) {
	f.calls++
	if port == 3000 && tok == goodTok {
		return goodSID, f.exp, nil
	}
	return "", time.Time{}, links.ErrDenied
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
	h, f := newDev("gate_s")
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
	if c.Name != "gate_s" || c.Value != goodSID || c.Domain != "" || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || !c.Expires.Equal(f.exp) {
		t.Fatalf("cookie %+v", c)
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
