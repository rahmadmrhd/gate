// Package web berisi handler HTTP gate: sisi host dev (/_auth, /exchange) dan UI gate.
package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"devgate/internal/config"
	"devgate/internal/links"
)

// accessService adalah bagian links.Service yang dipakai handler host dev.
type accessService interface {
	Authorize(ctx context.Context, port int, sessionID string) error
	Exchange(ctx context.Context, port int, tok string) (string, time.Time, error)
}

var _ accessService = (*links.Service)(nil)

// DevHost melayani endpoint yang dipanggil nginx untuk host `PORT-dev.<domain>`:
//   - GET /_auth: 204 bila cookie akses valid untuk port itu, selain itu 401.
//   - GET /exchange: tukar `?t=` jadi cookie akses lalu 302 ke URL tanpa `t`.
//
// Port hanya diambil dari X-Forwarded-Host (dipasang nginx), tidak pernah dari
// sumber lain. Semua penolakan memberi 401 polos yang sama persis.
func DevHost(cfg config.Config, svc accessService) http.Handler {
	h := &devHost{cfg: cfg, svc: svc}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_auth", h.auth)
	mux.HandleFunc("GET /exchange", h.exchange)
	return mux
}

type devHost struct {
	cfg config.Config
	svc accessService
}

// deny: badan dan header sama untuk semua sebab, supaya tidak bocor info.
func deny(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte("unauthorized"))
}

func (h *devHost) auth(w http.ResponseWriter, r *http.Request) {
	port, ok := h.cfg.PortFromHost(r.Header.Get("X-Forwarded-Host"))
	if !ok {
		deny(w)
		return
	}
	// URL yang membawa token Gate harus lewat @exchange walau cookie sudah valid;
	// kalau tidak, token (kredensial) bisa terbawa ke aplikasi dev (Referer, log, dll).
	if _, rawQuery, _ := strings.Cut(r.Header.Get("X-Original-URI"), "?"); hasTokenParam(rawQuery) {
		deny(w)
		return
	}
	if !h.authorized(r, port) {
		deny(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// authorized: request membawa cookie akses yang lolos Authorize untuk port itu.
func (h *devHost) authorized(r *http.Request, port int) bool {
	c, err := r.Cookie(h.cfg.AccessCookie)
	return err == nil && c.Value != "" && h.svc.Authorize(r.Context(), port, c.Value) == nil
}

func (h *devHost) exchange(w http.ResponseWriter, r *http.Request) {
	port, ok := h.cfg.PortFromHost(r.Header.Get("X-Forwarded-Host"))
	if !ok {
		deny(w)
		return
	}
	path, rawQuery, _ := strings.Cut(r.Header.Get("X-Original-URI"), "?")
	tok, rest := splitToken(rawQuery)
	if tok == "" {
		deny(w)
		return
	}
	sid, exp, err := h.svc.Exchange(r.Context(), port, tok)
	if err != nil {
		// Token tak berlaku (mis. sudah terpakai) tapi pengunjung sudah punya cookie sah:
		// cukup buang token dari URL, jangan tampilkan 401.
		if h.authorized(r, port) {
			h.redirectClean(w, path, rest)
			return
		}
		deny(w)
		return
	}

	// Cookie host-only: sengaja tanpa Domain.
	http.SetCookie(w, &http.Cookie{
		Name:     h.cfg.AccessCookie,
		Value:    sid,
		Path:     "/",
		Expires:  exp.UTC(),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	h.redirectClean(w, path, rest)
}

// redirectClean mengalihkan (302) ke URL tanpa parameter `t`.
func (h *devHost) redirectClean(w http.ResponseWriter, path, rest string) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", redirectTarget(path, rest))
	w.WriteHeader(http.StatusFound)
}

// tokenLen: panjang token Gate (32 byte base64url tanpa padding).
const tokenLen = 43

// hasTokenParam: ada parameter `t` yang nilainya berbentuk token Gate. Parameter `t` lain
// (mis. timestamp Vite `?t=1700000000000`) tidak dihitung.
func hasTokenParam(rawQuery string) bool {
	for _, kv := range strings.Split(rawQuery, "&") {
		if k, v, _ := strings.Cut(kv, "="); k == "t" && isTokenShape(v) {
			return true
		}
	}
	return false
}

func isTokenShape(v string) bool {
	if len(v) != tokenLen {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// splitToken mengambil nilai `t` pertama dari query mentah dan mengembalikan
// sisa query tanpa semua parameter `t`, urutan dan penulisan aslinya terjaga.
func splitToken(rawQuery string) (tok, rest string) {
	var keep []string
	for _, kv := range strings.Split(rawQuery, "&") {
		if kv == "" {
			continue
		}
		if k, v, _ := strings.Cut(kv, "="); k == "t" {
			if tok == "" {
				tok = v
			}
			continue
		}
		keep = append(keep, kv)
	}
	return tok, strings.Join(keep, "&")
}

// redirectTarget membentuk target redirect yang selalu path relatif satu "/".
// Path yang aneh (skema/host, "//", backslash, karakter kontrol) jadi "/".
func redirectTarget(path, rest string) string {
	if !safePath(path) {
		return "/"
	}
	if rest != "" && clean(rest) {
		return path + "?" + rest
	}
	return path
}

func safePath(p string) bool {
	return p != "" && p[0] == '/' && !strings.HasPrefix(p, "//") && clean(p)
}

// clean menolak karakter kontrol, spasi, dan backslash (sebagian browser
// menganggap "/\evil.com" sama dengan "//evil.com").
func clean(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c == 0x7f || c == '\\' {
			return false
		}
	}
	return true
}
