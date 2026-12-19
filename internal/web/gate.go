package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"devgate/internal/config"
	"devgate/internal/discover"
	"devgate/internal/links"
	"devgate/internal/ownerauth"
	"devgate/internal/projects"
	"devgate/internal/store"
)

//go:embed ui
var uiFS embed.FS

const (
	maxBody      = 64 << 10 // batas body JSON: 64 KiB
	maxLabel     = 100      // batas label link (karakter)
	ownerSession = 24 * time.Hour
)

// ownerAuth adalah bagian ownerauth.Auth yang dipakai handler gate.
type ownerAuth interface {
	Login(ip, password, totp string) (string, error)
	CheckPassword(ip, password string) error
	Valid(sessionID string) bool
	Logout(sessionID string)
}

// linkService adalah bagian links.Service yang dipakai handler gate.
type linkService interface {
	CreateShareFor(ctx context.Context, port int, label, projectName string) (string, store.Link, error)
	CreateOwnerFor(ctx context.Context, port int, projectName string) (string, error)
	Revoke(ctx context.Context, id int64) error
	RevokeAll(ctx context.Context, port int) (int64, error)
	RevokeProject(ctx context.Context, port int, dir, name string) (int64, error)
	ListShare(ctx context.Context) ([]store.Link, error)
}

var (
	_ ownerAuth   = (*ownerauth.Auth)(nil)
	_ linkService = (*links.Service)(nil)
)

// Gate melayani UI dan API gate (`gate.<domain>`). Semua rute API selain
// login butuh cookie pemilik yang valid; POST/DELETE wajib JSON.
func Gate(cfg config.Config, auth ownerAuth, svc linkService, scan func(context.Context) ([]discover.Listener, error), run projectRunner, custom customStore) http.Handler {
	g := &gate{cfg: cfg, auth: auth, svc: svc, scan: scan, runner: run, custom: custom}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", g.static("index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /app.js", g.static("app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /style.css", g.static("style.css", "text/css; charset=utf-8"))

	mux.HandleFunc("POST /api/login", g.login)
	mux.HandleFunc("POST /api/logout", g.owner(g.logout))
	mux.HandleFunc("GET /api/projects", g.owner(g.projects))
	mux.HandleFunc("POST /api/open", g.owner(g.open))
	mux.HandleFunc("POST /api/links", g.owner(g.createLink))
	mux.HandleFunc("GET /api/links", g.owner(g.listLinks))
	mux.HandleFunc("DELETE /api/links/{id}", g.owner(g.revokeLink))
	mux.HandleFunc("POST /api/ports/{port}/revoke-all", g.owner(g.revokeAll))

	mux.HandleFunc("GET /api/folders", g.owner(g.folders))
	mux.HandleFunc("POST /api/folders/{name}/start", g.owner(g.startOrRestart(false)))
	mux.HandleFunc("POST /api/folders/{name}/restart", g.owner(g.startOrRestart(true)))
	mux.HandleFunc("POST /api/folders/{name}/stop", g.owner(g.stop))
	mux.HandleFunc("GET /api/folders/{name}/log", g.owner(g.logStream))
	mux.HandleFunc("POST /api/folders/{name}/custom", g.owner(g.customCreate))
	mux.HandleFunc("PUT /api/custom/{id}", g.owner(g.customUpdate))
	mux.HandleFunc("DELETE /api/custom/{id}", g.owner(g.customDelete))

	// Header pengaman dipasang ke semua respons (halaman maupun API).
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

// Dispatch mengarahkan request berdasarkan X-Forwarded-Host (dipasang nginx):
// host gate -> gate, host berakhiran `-dev.<domain>` -> devHost, selain itu 404 polos.
// Host `-dev` yang port-nya tak sah (0-dev, 99999-dev, abc-dev) tetap ke devHost supaya
// membalas 401 polos yang sama dengan penolakan lain.
func Dispatch(cfg config.Config, gate, devHost http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Header.Get("X-Forwarded-Host"))
		if i := strings.LastIndexByte(host, ':'); i >= 0 {
			host = host[:i]
		}
		if host == strings.ToLower(cfg.GateHost) {
			gate.ServeHTTP(w, r)
			return
		}
		if strings.HasSuffix(host, "-dev."+strings.ToLower(cfg.Domain)) {
			devHost.ServeHTTP(w, r)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	})
}

type gate struct {
	cfg    config.Config
	auth   ownerAuth
	svc    linkService
	scan   func(context.Context) ([]discover.Listener, error)
	runner projectRunner
	custom customStore

	logStreams atomic.Int32 // jumlah stream log yang sedang terbuka
}

func (g *gate) static(name, ctype string) http.HandlerFunc {
	b, err := uiFS.ReadFile("ui/" + name)
	return func(w http.ResponseWriter, _ *http.Request) {
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(b)
	}
}

// ---- helper ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// isJSON: Content-Type harus application/json (parameter seperti charset boleh).
func isJSON(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "application/json"
}

// decode membaca body JSON (maks 64 KiB, field tak dikenal ditolak, tanpa sisa data).
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeErr(w, http.StatusBadRequest, "body tidak valid")
		return false
	}
	return true
}

// clientIP: X-Real-IP dari nginx bila berupa IP valid, selain itu RemoteAddr tanpa port.
func clientIP(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(v) != nil {
		return v
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// crossSite: browser menandai request datang dari situs lain (Sec-Fetch-Site selain same-origin/none).
// Klien tanpa header (curl, browser lama) tidak terkena.
func crossSite(r *http.Request) bool {
	v := r.Header.Values("Sec-Fetch-Site")
	return len(v) > 0 && v[0] != "same-origin" && v[0] != "none"
}

// owner membungkus handler: tolak request lintas situs (403), wajib cookie pemilik valid (401), lalu JSON
// untuk POST/DELETE (415).
func (g *gate) owner(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if crossSite(r) {
			writeErr(w, http.StatusForbidden, "permintaan lintas situs ditolak")
			return
		}
		c, err := r.Cookie(g.cfg.OwnerCookie)
		if err != nil || !g.auth.Valid(c.Value) {
			writeErr(w, http.StatusUnauthorized, "belum login")
			return
		}
		if r.Method != http.MethodGet && !isJSON(r) {
			writeErr(w, http.StatusUnsupportedMediaType, "Content-Type harus application/json")
			return
		}
		next(w, r, c.Value)
	}
}

func (g *gate) ownerCookie(value string, exp time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     g.cfg.OwnerCookie,
		Value:    value,
		Path:     "/",
		Expires:  exp.UTC(),
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode, // host-only: sengaja tanpa Domain
	}
}

// ---- handler ----

func (g *gate) login(w http.ResponseWriter, r *http.Request) {
	if !isJSON(r) {
		writeErr(w, http.StatusUnsupportedMediaType, "Content-Type harus application/json")
		return
	}
	var in struct {
		Password string `json:"password"`
		TOTP     string `json:"totp"`
	}
	if !decode(w, r, &in) {
		return
	}
	sid, err := g.auth.Login(clientIP(r), in.Password, in.TOTP)
	switch {
	case errors.Is(err, ownerauth.ErrRateLimited):
		writeErr(w, http.StatusTooManyRequests, "terlalu banyak percobaan, coba lagi nanti")
	case errors.Is(err, ownerauth.ErrBadCredentials):
		// Pesan sama untuk password salah maupun kode salah.
		writeErr(w, http.StatusUnauthorized, "password atau kode salah")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "gagal login")
	default:
		http.SetCookie(w, g.ownerCookie(sid, time.Now().Add(ownerSession), 0))
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (g *gate) logout(w http.ResponseWriter, _ *http.Request, sid string) {
	g.auth.Logout(sid)
	http.SetCookie(w, g.ownerCookie("", time.Unix(0, 0), -1))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gate) projects(w http.ResponseWriter, r *http.Request, _ string) {
	ls, err := g.scan(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "gagal memindai port")
		return
	}
	type item struct {
		Port int    `json:"port"`
		Name string `json:"name"`
		Cmd  string `json:"cmd"`
	}
	out := []item{}
	for _, l := range discover.Eligible(ls, g.cfg.PortAllowed) {
		out = append(out, item{l.Port, discover.DisplayName(l.Project), l.Cmd})
	}
	writeJSON(w, http.StatusOK, out)
}

// siteURL membentuk URL project dengan token (hanya dikirim sekali saat dibuat).
func (g *gate) siteURL(port int, tok string) string {
	return fmt.Sprintf("https://%d-dev.%s/?t=%s", port, g.cfg.Domain, url.QueryEscape(tok))
}

func svcErr(w http.ResponseWriter, err error) {
	if errors.Is(err, links.ErrUnavailable) {
		writeErr(w, http.StatusBadRequest, "port tidak tersedia")
		return
	}
	writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
}

func (g *gate) open(w http.ResponseWriter, r *http.Request, _ string) {
	var in struct {
		Port int `json:"port"`
	}
	if !decode(w, r, &in) {
		return
	}
	tok, err := g.svc.CreateOwnerFor(r.Context(), in.Port, g.projectNameFor(r.Context(), in.Port))
	if err != nil {
		svcErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": g.siteURL(in.Port, tok)})
}

type linkJSON struct {
	ID        int64  `json:"id"`
	Port      int    `json:"port"`
	Project   string `json:"project"`
	Label     string `json:"label"`
	ExpiresAt string `json:"expiresAt"`
}

func toLinkJSON(l store.Link) linkJSON {
	return linkJSON{l.ID, l.Port, discover.DisplayName(l.Project), l.Label, l.ExpiresAt.UTC().Format(time.RFC3339)}
}

func (g *gate) createLink(w http.ResponseWriter, r *http.Request, _ string) {
	var in struct {
		Port  int    `json:"port"`
		Label string `json:"label"`
	}
	if !decode(w, r, &in) {
		return
	}
	if utf8.RuneCountInString(in.Label) > maxLabel {
		writeErr(w, http.StatusBadRequest, "label maksimal 100 karakter")
		return
	}
	tok, l, err := g.svc.CreateShareFor(r.Context(), in.Port, in.Label, g.projectNameFor(r.Context(), in.Port))
	if err != nil {
		svcErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": g.siteURL(in.Port, tok), "link": toLinkJSON(l)})
}

func (g *gate) listLinks(w http.ResponseWriter, r *http.Request, _ string) {
	ls, err := g.svc.ListShare(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
		return
	}
	out := make([]linkJSON, 0, len(ls))
	for _, l := range ls {
		out = append(out, toLinkJSON(l))
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *gate) revokeLink(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, "id tidak valid")
		return
	}
	if err := g.svc.Revoke(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gate) revokeAll(w http.ResponseWriter, r *http.Request, _ string) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeErr(w, http.StatusBadRequest, "port tidak valid")
		return
	}
	var in struct {
		// Project: nama folder, diisi tombol di baris project. Field TIDAK ADA = per port (semua link di port itu,
		// baris manual). Ada tetapi `null` atau "" = 400 (jangan diam-diam jatuh ke per port yang lebih luas).
		Project json.RawMessage `json:"project"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Project == nil {
		n, err := g.svc.RevokeAll(r.Context(), port)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
		return
	}
	var name string
	if err := json.Unmarshal(in.Project, &name); err != nil || name == "" {
		writeErr(w, http.StatusBadRequest, "project tidak valid")
		return
	}
	// Per port DAN project (keputusan pemilik 2026-12-19): hanya link milik folder project itu.
	p, ok := g.resolve(w, name)
	if !ok {
		return
	}
	n, err := g.svc.RevokeProject(r.Context(), port, p.Dir, p.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}

// projectNameFor mencari nama folder project runner untuk port dari SATU snapshot listener: (1) pemilik listener
// 127.0.0.1 di port itu lewat grup proses (runner.ProjectOfPort; bukan Status.Port dan tanpa state blocked, jadi
// link server lain di port yang sama tidak salah tercatat), (2) project yang folder-nya memuat cwd listener itu.
// Kosong bila tak diketahui (mis. server manual di luar folder project); link tetap sah dan tetap dikenali lewat cwd.
func (g *gate) projectNameFor(ctx context.Context, port int) string {
	if !g.cfg.PortAllowed(port) { // ditolak service juga: jangan memicu ss/projects.Scan untuk port yang tak mungkin
		return ""
	}
	ls, err := g.scan(ctx)
	if err != nil {
		return ""
	}
	if name := g.runner.ProjectOfPort(ls, port); name != "" {
		return name
	}
	if g.cfg.ProjectsRoot == "" {
		return ""
	}
	cwd := ""
	for _, l := range discover.Eligible(ls, func(p int) bool { return p == port }) {
		cwd = l.Project // Eligible memilih soket yang punya project bila ada
	}
	if cwd == "" {
		return ""
	}
	ps, err := projects.Scan(g.cfg.ProjectsRoot, g.cfg.ExcludeDirs)
	if err != nil {
		return ""
	}
	for _, p := range ps {
		if cwd == p.Dir || strings.HasPrefix(cwd, p.Dir+"/") {
			return p.Name
		}
	}
	return ""
}
