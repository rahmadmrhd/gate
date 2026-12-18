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

// Scan menjalankan `ss -ltnpH` lalu mengisi Project dari /proc/<pid>/cwd.
func Scan(ctx context.Context) ([]Listener, error) {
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

// Eligible: hanya yang bind 127.0.0.1 dan port-nya diizinkan; satu entri per port.
// 0.0.0.0, ::1, dan * sengaja diblokir.
func Eligible(ls []Listener, allowed func(port int) bool) []Listener {
	seen := map[int]bool{}
	var out []Listener
	for _, l := range ls {
		if l.Addr != "127.0.0.1" || !allowed(l.Port) || seen[l.Port] {
			continue
		}
		seen[l.Port] = true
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
	for _, l := range Eligible(ls, func(p int) bool { return p == port }) {
		if l.Project != "" {
			return l.Project, true
		}
	}
	return "", false
}
