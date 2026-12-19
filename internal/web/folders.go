package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"devgate/internal/discover"
	"devgate/internal/ownerauth"
	"devgate/internal/projects"
	"devgate/internal/runner"
	"devgate/internal/store"
)

const (
	maxCustomName    = 60
	maxCustomCommand = 2000
	sseHeartbeat     = 15 * time.Second
	maxLogStreams    = 16 // batas stream log serentak (global)
)

// projectRunner adalah bagian runner.Runner yang dipakai handler folder.
type projectRunner interface {
	Start(ctx context.Context, project, dir string, argv []string, shell, commandID string) error
	Stop(ctx context.Context, project string) error
	Restart(ctx context.Context, project, dir string, argv []string, shell, commandID string) error
	Status(ctx context.Context, project string) runner.Status
	CommandID(project string) string
	StatusAllWith(ls []discover.Listener, scanErr error) map[string]runner.Status
	PortsOf(ctx context.Context, project string) []int
	Subscribe(project string) (history []string, live <-chan string, cancel func())
}

// customStore adalah bagian store.Store untuk custom command.
type customStore interface {
	AddCustom(ctx context.Context, project, name, command string) (int64, error)
	UpdateCustom(ctx context.Context, id int64, name, command string) error
	DeleteCustom(ctx context.Context, id int64) error
	ListCustom(ctx context.Context, project string) ([]store.CustomCommand, error)
	CustomByID(ctx context.Context, id int64) (store.CustomCommand, error)
}

var (
	_ projectRunner = (*runner.Runner)(nil)
	_ customStore   = (*store.Store)(nil)
)

type commandJSON struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Custom  bool   `json:"custom"`
	Command string `json:"command,omitempty"` // hanya untuk custom (dipakai dialog ubah)
}

type folderJSON struct {
	Name  string       `json:"name"`
	State runner.State `json:"state"`
	Port  int          `json:"port"`
	Ports []int        `json:"ports"` // port yang dicabut "Cabut semua akses" (stopped/exited: port tetap + riwayat port listen sah, TANPA port yang kini dipakai proses lain)
	// SkippedPorts: port tetap/riwayat project stopped/exited yang dilewati karena kini listen oleh proses di
	// luar project ini (keputusan pemilik 2026-12-19); UI menyebutnya supaya jelas apa yang tidak dicabut.
	SkippedPorts []skippedJSON `json:"skippedPorts"`
	PID          int           `json:"pid"`
	Note         string        `json:"note"`
	ExitErr      string        `json:"exitErr"`
	CommandID    string        `json:"commandId"` // perintah yang sedang/terakhir jalan; kosong bila stopped
	Commands     []commandJSON `json:"commands"`
	External     bool          `json:"external"`
}

type skippedJSON struct {
	Port int    `json:"port"`
	By   string `json:"by"` // nama folder proses yang kini memakai port itu
}

type externalJSON struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Ports    []int  `json:"ports"`
	Cmd      string `json:"cmd"`
	External bool   `json:"external"`
}

// resolve memvalidasi nama folder lewat hasil pemindaian root (404 bila gagal).
func (g *gate) resolve(w http.ResponseWriter, name string) (projects.Project, bool) {
	if g.cfg.ProjectsRoot == "" {
		writeErr(w, http.StatusNotFound, "project tidak ditemukan")
		return projects.Project{}, false
	}
	p, err := projects.Resolve(g.cfg.ProjectsRoot, name, g.cfg.ExcludeDirs)
	if errors.Is(err, projects.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "project tidak ditemukan")
		return p, false
	}
	if err != nil {
		slog.Error("resolve project", "err", err)
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
		return p, false
	}
	return p, true
}

// commands: perintah terdeteksi lalu custom command project (dibaca ulang tiap permintaan).
func (g *gate) commands(ctx context.Context, p projects.Project) ([]commandJSON, error) {
	out := []commandJSON{}
	for _, c := range projects.Detect(p.Dir) {
		out = append(out, commandJSON{ID: c.ID, Label: c.Label})
	}
	cs, err := g.custom.ListCustom(ctx, p.Name)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		out = append(out, commandJSON{ID: "custom:" + strconv.FormatInt(c.ID, 10), Label: c.Name, Custom: true, Command: c.Command})
	}
	return out, nil
}

func (g *gate) folders(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	out := []any{}
	// Satu scan listener dipakai tiga kali: status project (StatusAllWith), melewati port riwayat project mati yang
	// kini dipakai proses lain, dan baris manual (setelah loop). Scan gagal -> tak ada yang dilewati (perilaku lama).
	// Snapshot ini membuat respons konsisten, tetapi data bisa sudah lewat beberapa detik saat pemilik menekan tombol.
	ls, scanErr := g.scan(ctx)
	if scanErr != nil {
		slog.Warn("scan listener", "err", scanErr)
	}
	// Port "dipakai proses lain" hanya bila listener-nya lolos syarat baris manual (127.0.0.1 dan port diizinkan),
	// sehingga port yang dilewati SELALU punya baris sendiri untuk dicabut; listener ::1/0.0.0.0 tidak membuat port
	// dilewati (keputusan pemilik 2026-12-19, putaran 17 K3). Bila beberapa soket di satu port, nama yang terbaca
	// menang atas "(tanpa nama)" (Q5).
	inUse := map[int]string{}
	for _, l := range ls {
		if l.Addr != "127.0.0.1" || !g.cfg.PortAllowed(l.Port) {
			continue
		}
		name := discover.DisplayName(l.Project)
		if cur, seen := inUse[l.Port]; !seen || (l.Project != "" && cur == discover.DisplayName("")) {
			inUse[l.Port] = name
		}
	}
	owned := map[int]bool{} // port milik folder yang sedang running/blocked (Status.Port saja; port kedua tampil sebagai baris manual)
	if g.cfg.ProjectsRoot != "" {
		ps, err := projects.Scan(g.cfg.ProjectsRoot, g.cfg.ExcludeDirs)
		if err != nil {
			slog.Error("scan projects", "err", err)
			writeErr(w, http.StatusInternalServerError, "gagal membaca folder project")
			return
		}
		all := g.runner.StatusAllWith(ls, scanErr) // snapshot listener yang sama dengan inUse dan baris manual
		for _, p := range ps {
			st, known := all[p.Name]
			if !known { // runner tak mengenal project ini: berarti stopped
				st = runner.Status{Project: p.Name, State: runner.StateStopped}
			}
			cmds, err := g.commands(ctx, p)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
				return
			}
			if (st.State == runner.StateRunning || st.State == runner.StateBlocked) && st.Port > 0 {
				owned[st.Port] = true
			}
			port, ports, skipped := st.Port, []int{}, []skippedJSON{}
			if st.Port > 0 {
				ports = append(ports, st.Port)
			}
			if st.State == runner.StateStopped || st.State == runner.StateExited {
				// Port tetap DAN beberapa port listen sah terakhir tersimpan walau project mati (app boleh mengabaikan
				// env PORT, dan link dibuat untuk port listen itu), supaya "Cabut semua akses" tetap tepat. Project
				// mati tidak punya listener, jadi port yang kini listen dipakai proses LAIN (project lain atau
				// manual): dilewati agar pencabutan tidak memutus akses ke sana; pemilik bisa mencabutnya lewat
				// barisnya sendiri.
				if saved := g.runner.PortsOf(ctx, p.Name); len(saved) > 0 {
					port, ports = saved[0], []int{}
					for _, sp := range saved {
						if by, used := inUse[sp]; used {
							skipped = append(skipped, skippedJSON{Port: sp, By: by})
						} else {
							ports = append(ports, sp)
						}
					}
				}
			}
			out = append(out, folderJSON{
				Name: p.Name, State: st.State, Port: port, Ports: ports, SkippedPorts: skipped, PID: st.PID,
				Note: st.Note, ExitErr: st.ExitErr, CommandID: st.CommandID, Commands: cmds,
			})
		}
	}
	for _, l := range discover.Eligible(ls, g.cfg.PortAllowed) {
		if !owned[l.Port] {
			out = append(out, externalJSON{Name: discover.DisplayName(l.Project), Port: l.Port, Ports: []int{l.Port}, Cmd: l.Cmd, External: true})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// findCommand mencari ID perintah HANYA di hasil Detect dan custom milik project itu.
// Mengembalikan argv (terdeteksi, tanpa shell) atau shell (custom).
func (g *gate) findCommand(ctx context.Context, p projects.Project, id string) (argv []string, shell string, ok bool, err error) {
	if rest, found := strings.CutPrefix(id, "custom:"); found {
		n, perr := strconv.ParseInt(rest, 10, 64)
		if perr != nil {
			return nil, "", false, nil
		}
		cs, err := g.custom.ListCustom(ctx, p.Name)
		if err != nil {
			return nil, "", false, err
		}
		for _, c := range cs {
			if c.ID == n {
				return nil, c.Command, true, nil
			}
		}
		return nil, "", false, nil
	}
	for _, c := range projects.Detect(p.Dir) {
		if c.ID == id {
			return c.Argv, "", true, nil
		}
	}
	return nil, "", false, nil
}

func runnerErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runner.ErrPortInUse):
		writeErr(w, http.StatusConflict, "port tetap project sedang dipakai proses lain; hentikan proses itu lalu coba lagi ("+err.Error()+")")
	case errors.Is(err, runner.ErrAlreadyRunning):
		writeErr(w, http.StatusConflict, "project sudah berjalan")
	case errors.Is(err, runner.ErrMaxReached):
		writeErr(w, http.StatusTooManyRequests, "jumlah project berjalan sudah mencapai batas")
	case errors.Is(err, runner.ErrClosed):
		writeErr(w, http.StatusServiceUnavailable, "gate sedang shutdown")
	default:
		slog.Error("runner", "err", err)
		writeErr(w, http.StatusInternalServerError, "gagal menjalankan project")
	}
}

// startOrRestart: body hanya {commandId}; teks perintah tidak pernah diterima.
// Pada restart commandId opsional: kosong berarti pakai perintah yang sedang/terakhir jalan.
func (g *gate) startOrRestart(restart bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, _ string) {
		p, ok := g.resolve(w, r.PathValue("name"))
		if !ok {
			return
		}
		var in struct {
			CommandID string `json:"commandId"`
		}
		if !decode(w, r, &in) {
			return
		}
		if restart && in.CommandID == "" {
			in.CommandID = g.runner.CommandID(p.Name) // tanpa pindai port: Restart tak boleh menunggu `ss`
			if in.CommandID == "" {
				writeErr(w, http.StatusBadRequest, "tidak ada perintah untuk dijalankan ulang")
				return
			}
		}
		argv, shell, found, err := g.findCommand(r.Context(), p, in.CommandID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
			return
		}
		if !found {
			writeErr(w, http.StatusBadRequest, "perintah tidak dikenal")
			return
		}
		action := "start"
		if restart {
			err = g.runner.Restart(r.Context(), p.Name, p.Dir, argv, shell, in.CommandID)
			action = "restart"
		} else {
			err = g.runner.Start(r.Context(), p.Name, p.Dir, argv, shell, in.CommandID)
		}
		if err != nil {
			runnerErr(w, err)
			return
		}
		slog.Info("project "+action, "project", p.Name, "commandId", in.CommandID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (g *gate) stop(w http.ResponseWriter, r *http.Request, _ string) {
	p, ok := g.resolve(w, r.PathValue("name"))
	if !ok {
		return
	}
	if !decode(w, r, &struct{}{}) {
		return
	}
	if err := g.runner.Stop(r.Context(), p.Name); err != nil {
		runnerErr(w, err)
		return
	}
	slog.Info("project stop", "project", p.Name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// logStream mengalirkan log lewat SSE: riwayat dulu, lalu baris baru, sampai klien putus.
// Sesi pemilik dicek ulang sebelum tiap kiriman, jadi logout menghentikan stream.
func (g *gate) logStream(w http.ResponseWriter, r *http.Request, sid string) {
	p, ok := g.resolve(w, r.PathValue("name"))
	if !ok {
		return
	}
	if g.logStreams.Add(1) > maxLogStreams {
		g.logStreams.Add(-1)
		writeErr(w, http.StatusTooManyRequests, "terlalu banyak stream log")
		return
	}
	defer g.logStreams.Add(-1)
	history, live, cancel := g.runner.Subscribe(p.Name)
	defer cancel()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	send := func(s string) bool {
		if !g.auth.Valid(sid) {
			return false
		}
		if _, err := fmt.Fprint(w, s); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	line := func(l string) bool {
		b, _ := json.Marshal(l) // JSON string: aman dari newline dan karakter kontrol
		return send("data: " + string(b) + "\n\n")
	}
	if !send(": ok\n\n") { // kirim header segera walau log masih kosong
		return
	}
	for _, l := range history {
		if !line(l) {
			return
		}
	}
	tick := time.NewTicker(sseHeartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case l, open := <-live:
			if !open || !line(l) {
				return
			}
		case <-tick.C:
			if !send(": ping\n\n") {
				return
			}
		}
	}
}

// ---- custom command ----

type customBody struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	Password string `json:"password"`
}

func validCustom(b customBody) bool {
	n, c := strings.TrimSpace(b.Name), strings.TrimSpace(b.Command)
	return n != "" && c != "" &&
		utf8.RuneCountInString(b.Name) <= maxCustomName && utf8.RuneCountInString(b.Command) <= maxCustomCommand &&
		!strings.ContainsRune(b.Name, 0) && !strings.ContainsRune(b.Command, 0)
}

// checkPassword memverifikasi password ulang; menulis respons dan false bila gagal.
func (g *gate) checkPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	switch err := g.auth.CheckPassword(clientIP(r), password); {
	case err == nil:
		return true
	case errors.Is(err, ownerauth.ErrRateLimited):
		writeErr(w, http.StatusTooManyRequests, "terlalu banyak percobaan, coba lagi nanti")
	case errors.Is(err, ownerauth.ErrBadCredentials):
		writeErr(w, http.StatusForbidden, "password salah")
	default:
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
	}
	return false
}

func (g *gate) customID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, "id tidak valid")
		return 0, false
	}
	return id, true
}

func (g *gate) customCreate(w http.ResponseWriter, r *http.Request, _ string) {
	p, ok := g.resolve(w, r.PathValue("name"))
	if !ok {
		return
	}
	var in customBody
	if !decode(w, r, &in) {
		return
	}
	if !validCustom(in) {
		writeErr(w, http.StatusBadRequest, "nama 1-60 karakter dan perintah 1-2000 karakter, tanpa karakter NUL")
		return
	}
	if !g.checkPassword(w, r, in.Password) {
		return
	}
	id, err := g.custom.AddCustom(r.Context(), p.Name, in.Name, in.Command)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
		return
	}
	slog.Info("custom command", "aksi", "tambah", "project", p.Name, "id", id, "nama", in.Name)
	writeJSON(w, http.StatusOK, map[string]string{"id": "custom:" + strconv.FormatInt(id, 10)})
}

func (g *gate) customUpdate(w http.ResponseWriter, r *http.Request, _ string) {
	id, ok := g.customID(w, r)
	if !ok {
		return
	}
	var in customBody
	if !decode(w, r, &in) {
		return
	}
	if !validCustom(in) {
		writeErr(w, http.StatusBadRequest, "nama 1-60 karakter dan perintah 1-2000 karakter, tanpa karakter NUL")
		return
	}
	if !g.checkPassword(w, r, in.Password) {
		return
	}
	if err := g.custom.UpdateCustom(r.Context(), id, in.Name, in.Command); err != nil {
		customErr(w, err)
		return
	}
	slog.Info("custom command", "aksi", "ubah", "id", id, "nama", in.Name)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *gate) customDelete(w http.ResponseWriter, r *http.Request, _ string) {
	id, ok := g.customID(w, r)
	if !ok {
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !g.checkPassword(w, r, in.Password) {
		return
	}
	if err := g.custom.DeleteCustom(r.Context(), id); err != nil {
		customErr(w, err)
		return
	}
	slog.Info("custom command", "aksi", "hapus", "id", id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func customErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "perintah tidak ditemukan")
		return
	}
	writeErr(w, http.StatusInternalServerError, "terjadi kesalahan")
}
