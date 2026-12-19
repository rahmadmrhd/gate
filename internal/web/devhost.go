// Package web berisi handler HTTP gate: sisi host dev (/_auth, /exchange) dan UI gate.
package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"devgate/internal/config"
	"devgate/internal/links"
)

// accessService adalah bagian links.Service yang dipakai handler host dev.
type accessService interface {
	Authorize(ctx context.Context, port int, sessionID string) error
	ExchangeWithSession(ctx context.Context, port int, tok, cur string) (string, time.Time, error)
	KnownToken(ctx context.Context, tok string) (bool, error)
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
	// kalau tidak, token (kredensial) bisa terbawa ke aplikasi dev (Referer, log, dll). Hanya token yang
	// dikenal tabel links yang dihitung; parameter `t` milik app diteruskan apa adanya.
	_, rawQuery, _ := strings.Cut(r.Header.Get("X-Original-URI"), "?")
	if tok, _, err := h.gateToken(r.Context(), rawQuery); tok != "" || err != nil { // galat DB: tolak, jangan loloskan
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

// gateToken memilih token Gate dari parameter `t` (lihat splitToken). Galat database saat memeriksa
// dikembalikan (bukan ditelan) supaya pemanggil menolak request, bukan meloloskannya. Lebih dari
// maxTokenChecks parameter `t` berbentuk token juga galat (fail-closed): request ditolak, tidak diteruskan.
func (h *devHost) gateToken(ctx context.Context, rawQuery string) (tok, rest string, err error) {
	if countTokenShaped(rawQuery) > maxTokenChecks {
		return "", "", errTooManyTokens
	}
	tok, rest = splitToken(rawQuery, func(v string) bool {
		if !isTokenShape(v) || err != nil {
			return false
		}
		ok, e := h.svc.KnownToken(ctx, v)
		if e != nil {
			slog.Warn("gagal memeriksa token Gate", "err", e)
			err = e
			return false
		}
		return ok
	})
	if err != nil {
		return "", "", err
	}
	return tok, rest, nil
}

// authorized: request membawa tepat satu cookie akses yang lolos Authorize untuk port itu.
func (h *devHost) authorized(r *http.Request, port int) bool {
	if h.dupAccessCookie(r) {
		return false
	}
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
	tok, rest, err := h.gateToken(r.Context(), rawQuery)
	if err != nil || tok == "" || h.dupAccessCookie(r) {
		deny(w)
		return
	}
	// Cookie akses yang sudah dibawa (tepat satu; duplikat sudah ditolak di atas) dipakai ulang bila milik
	// link yang sama: tidak ada sesi baru, jadi batas sesi per link tidak habis oleh buka-ulang link.
	cur := ""
	if c, err := r.Cookie(h.cfg.AccessCookie); err == nil {
		cur = c.Value
	}
	sid, exp, err := h.svc.ExchangeWithSession(r.Context(), port, tok, cur)
	if err == nil && sid == "" {
		h.redirectClean(w, path, rest)
		return
	}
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

// maxTokenChecks: batas parameter `t` berbentuk token per request. Lebih dari ini ditolak 401 polos
// (fail-closed, keputusan pemilik 2026-12-19), supaya satu URL berisi ratusan `t=` tidak memicu ratusan
// query DB dan token Gate yang terselip di urutan belakang tidak terbawa ke app dev. Token Gate yang sah
// hanya satu; app dev tidak punya alasan memakai lebih dari beberapa `t` berbentuk token.
const maxTokenChecks = 4

var errTooManyTokens = errors.New("terlalu banyak parameter t berbentuk token")

// tParam: kv adalah parameter yang NAMA-nya `t` setelah di-percent-decode (`t` dan `%74` sama bagi parser app
// dev), dan mengembalikan nilainya yang sudah di-decode. Nama atau nilai dengan escape rusak dibaca apa adanya
// (nilai rusak tak mungkin berbentuk token).
func tParam(kv string) (v string, ok bool) {
	k, raw, _ := strings.Cut(kv, "=")
	if dk, err := url.QueryUnescape(k); err != nil || dk != "t" {
		return "", false
	}
	if dv, err := url.QueryUnescape(raw); err == nil {
		return dv, true
	}
	return raw, true
}

// countTokenShaped menghitung parameter `t` berbentuk token (setelah decode) di query mentah.
func countTokenShaped(rawQuery string) int {
	n := 0
	for _, kv := range strings.Split(rawQuery, "&") {
		if v, ok := tParam(kv); ok && isTokenShape(v) {
			n++
		}
	}
	return n
}

// splitToken memilih parameter `t` pertama (nama dan nilai di-decode) yang lolos isGate dan mengembalikan sisa query
// tanpa SEMUA parameter yang nama-nya mendecode ke `t` (`t`, `%74`, ...), urutan dan penulisan aslinya terjaga. tok kosong bila tidak ada token Gate.
func splitToken(rawQuery string, isGate func(string) bool) (tok, rest string) {
	var keep []string
	for _, kv := range strings.Split(rawQuery, "&") {
		if kv == "" {
			continue
		}
		if v, ok := tParam(kv); ok {
			if tok == "" && isGate(v) {
				tok = v
			}
			continue
		}
		keep = append(keep, kv)
	}
	return tok, strings.Join(keep, "&")
}

// dupAccessCookie: header Cookie mentah memuat lebih dari satu cookie bernama access cookie. r.Cookie hanya
// melihat yang pertama, jadi kasus ini ditolak daripada menebak yang mana yang dimaksud. Pemeriksaan ini lapis
// tambahan: dengan awalan __Host- browser menolak cookie ber-Domain induk, jadi dua cookie hanya datang dari
// klien non-browser (curl) atau konfigurasi `access_cookie` tanpa awalan itu.
func (h *devHost) dupAccessCookie(r *http.Request) bool {
	n := 0
	for _, line := range r.Header.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			// Nama di-trim spasi/tab saja: `gate_s =x` dibaca server sebagai gate_s juga. TrimSpace tidak dipakai
			// karena ikut membuang spasi Unicode (U+2000, U+00A0, U+0085) yang tidak dibuang net/http.
			if name, _, _ := strings.Cut(part, "="); strings.Trim(name, " \t") == h.cfg.AccessCookie {
				n++
			}
		}
	}
	return n > 1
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
