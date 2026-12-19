// Package discover mendeteksi port yang sedang listen dan project (folder kerja) pemiliknya.
package discover

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Listener satu soket listen. Project = cwd penuh proses, kosong bila tak terbaca.
type Listener struct {
	Port    int
	Addr    string
	PID     int
	Project string
	Cmd     string
}

// Proses pertama di kolom "users:((\"node\",pid=1234,fd=20),...)".
var procRe = regexp.MustCompile(`\("([^"]*)",pid=(\d+)`)

// ParseSS mem-parse keluaran `ss -ltnpH`. Baris yang tak dikenali dilewati.
func ParseSS(out string) []Listener {
	var ls []Listener
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		// Kolom ke-4 (indeks 3) = local address.
		local := f[3]
		i := strings.LastIndex(local, ":")
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(local[i+1:])
		if err != nil {
			continue
		}
		addr := strings.Trim(local[:i], "[]")
		if j := strings.Index(addr, "%"); j >= 0 { // buang nama interface, mis. 127.0.0.53%lo
			addr = addr[:j]
		}
		l := Listener{Port: port, Addr: addr}
		if m := procRe.FindStringSubmatch(strings.Join(f[5:], " ")); m != nil {
			l.Cmd = m[1]
			l.PID, _ = strconv.Atoi(m[2])
		}
		ls = append(ls, l)
	}
	return ls
}

// scanTimeout batas waktu satu pemindaian bersama (tidak bergantung pada konteks pemanggil mana pun).
const scanTimeout = 10 * time.Second

// scanOnce menjalankan `ss -ltnpH` lalu mengisi Project dari /proc/<pid>/cwd. Diganti di tes.
var scanOnce = func(ctx context.Context) ([]Listener, error) {
	out, err := exec.CommandContext(ctx, "ss", "-ltnpH").Output()
	if err != nil {
		return nil, fmt.Errorf("ss: %w", err)
	}
	ls := ParseSS(string(out))
	for i := range ls {
		if ls[i].PID > 0 {
			// Gagal baca (bukan proses milik kita) -> Project tetap kosong.
			ls[i].Project, _ = os.Readlink("/proc/" + strconv.Itoa(ls[i].PID) + "/cwd")
		}
	}
	return ls, nil
}

// flight satu pemindaian; semua pemanggil yang ikut menunggu hasil yang sama.
type flight struct {
	done    chan struct{}
	ls      []Listener
	err     error
	waiters int // jumlah pemanggil yang ikut (dibaca tes)
}

var (
	flightMu sync.Mutex
	running  *flight // pemindaian yang sedang berjalan
	pending  *flight // pemindaian berikutnya, belum mulai; dibagi pemanggil yang datang saat running berjalan
)

// startFlight menjalankan f lalu, bila ada pending, langsung memulainya. Dipanggil dengan flightMu terkunci.
func startFlight(f *flight) {
	running = f
	go func() {
		// Konteks sendiri: batalnya satu pemanggil tidak boleh menggagalkan pemanggil lain.
		sctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
		defer cancel()
		ls, err := scanOnce(sctx)
		flightMu.Lock()
		f.ls, f.err = ls, err
		running = nil
		if next := pending; next != nil {
			pending = nil
			startFlight(next)
		}
		flightMu.Unlock()
		close(f.done)
	}()
}

// Scan memindai listener. Hasil yang diterima pemanggil selalu dari pemindaian yang DIMULAI setelah
// panggilannya: bila sudah ada pemindaian berjalan, pemanggil menunggu pemindaian berikutnya (dibagi
// dengan pemanggil lain yang datang sebelum ia mulai), bukan hasil pemindaian yang mungkin sudah basi.
// Tidak ada cache: panggilan setelah semuanya selesai memindai lagi dari awal.
func Scan(ctx context.Context) ([]Listener, error) {
	flightMu.Lock()
	var f *flight
	switch {
	case running == nil:
		f = &flight{done: make(chan struct{})}
		startFlight(f)
	case pending == nil:
		pending = &flight{done: make(chan struct{})}
		f = pending
	default:
		f = pending
	}
	f.waiters++
	flightMu.Unlock()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return append([]Listener(nil), f.ls...), nil // salinan: pemanggil bebas mengubah
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Eligible: hanya yang bind 127.0.0.1 dan port-nya diizinkan; satu entri per port.
// 0.0.0.0, ::1, dan * sengaja diblokir. Bila satu port punya beberapa soket (mis. proses induk dan anak berbagi
// port) dan yang pertama tak terbaca project-nya (`Project == ""`), soket berikutnya yang berproject menggantikannya,
// supaya Lookup/Buka/Bagikan tidak gagal hanya karena urutan keluaran `ss`.
func Eligible(ls []Listener, allowed func(port int) bool) []Listener {
	at := map[int]int{} // port -> indeks di out
	var out []Listener
	for _, l := range ls {
		if l.Addr != "127.0.0.1" || !allowed(l.Port) {
			continue
		}
		if i, seen := at[l.Port]; seen {
			if out[i].Project == "" && l.Project != "" {
				out[i] = l
			}
			continue
		}
		at[l.Port] = len(out)
		out = append(out, l)
	}
	return out
}

// DisplayName nama tampilan project: nama folder terakhir.
func DisplayName(project string) string {
	if project == "" {
		return "(tanpa nama)"
	}
	return filepath.Base(project)
}

// Lookup: ok bila ada listener 127.0.0.1 di port itu dengan Project terbaca.
// Pembatasan rentang/blocklist ada di pemanggil; di sini semua port dianggap boleh.
func Lookup(ctx context.Context, port int) (project string, ok bool) {
	ls, err := Scan(ctx)
	if err != nil {
		return "", false
	}
	return lookupIn(ls, port)
}

// lookupIn: Lookup atas hasil pindai yang sudah ada (dipisah supaya bisa diuji tanpa `ss`).
func lookupIn(ls []Listener, port int) (project string, ok bool) {
	for _, l := range Eligible(ls, func(p int) bool { return p == port }) {
		if l.Project != "" {
			return l.Project, true
		}
	}
	return "", false
}
