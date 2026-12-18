// Package runner menjalankan dan menghentikan proses project (dev server) dalam grup proses sendiri,
// menyimpan log, dan membaca port sebenarnya dari listener milik grup itu.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"devgate/internal/discover"
)

// State status satu project.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateExited   State = "exited"
	StateBlocked  State = "blocked"
)

const (
	maxLogLines       = 1000
	maxLineLen        = 64 << 10 // baris tanpa newline dipotong di sini supaya memori tidak membengkak
	subBuffer         = 256
	startingNoteAfter = 120 * time.Second
	defaultStopGrace  = 5 * time.Second
)

var (
	// ErrPortInUse: port tetap project sedang dipakai proses lain; port tidak dipindah diam-diam.
	ErrPortInUse = errors.New("port tetap project sedang dipakai proses lain")
	// ErrAlreadyRunning: project yang sama masih berjalan.
	ErrAlreadyRunning = errors.New("project sudah berjalan")
	// ErrMaxReached: jumlah proses berjalan sudah sampai batas.
	ErrMaxReached = errors.New("jumlah project berjalan sudah mencapai batas")
)

// Status keadaan terkini sebuah project.
type Status struct {
	Project string
	State   State
	Port    int // port listener (running/blocked) atau port tetap (starting/exited); 0 bila stopped
	PID     int
	Command string
	ExitErr string // terisi bila proses selesai dengan galat
	Note    string // catatan untuk pengguna, mis. "belum listen setelah 120 detik"
}

// PortStore penyimpan port tetap per project (dipenuhi *store.Store).
type PortStore interface {
	PortFor(ctx context.Context, project string) (int, bool, error)
	SetPort(ctx context.Context, project string, port int) error
}

// ScanFunc memindai listener (dipenuhi discover.Scan; diinjeksi supaya tes tidak memanggil ss).
type ScanFunc func(context.Context) ([]discover.Listener, error)

type proc struct {
	command   string
	pid, pgid int
	port      int // port tetap yang diberikan lewat env PORT
	startedAt time.Time
	done      chan struct{} // ditutup setelah cmd.Wait selesai; exitErr valid sesudahnya
	exitErr   string
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Runner mengelola proses project.
type Runner struct {
	max              int
	scan             ScanFunc
	ports            PortStore
	portMin, portMax int
	blocked          func(int) bool

	// Bisa diganti di tes.
	now       func() time.Time
	stopGrace time.Duration

	mu    sync.Mutex
	procs map[string]*proc
	logs  map[string]*logBuf // log bertahan antar restart supaya pelanggan SSE tidak putus
}

// New membuat Runner. blocked boleh nil (tidak ada port yang diblokir).
func New(max int, scan ScanFunc, ports PortStore, portMin, portMax int, blocked func(int) bool) *Runner {
	if blocked == nil {
		blocked = func(int) bool { return false }
	}
	return &Runner{
		max: max, scan: scan, ports: ports, portMin: portMin, portMax: portMax, blocked: blocked,
		now: time.Now, stopGrace: defaultStopGrace,
		procs: map[string]*proc{}, logs: map[string]*logBuf{},
	}
}

func (r *Runner) logLocked(project string) *logBuf {
	b := r.logs[project]
	if b == nil {
		b = newLogBuf()
		r.logs[project] = b
	}
	return b
}

// listeningPorts: semua port yang sedang listen di alamat mana pun.
func (r *Runner) listeningPorts(ctx context.Context) (map[int]bool, error) {
	ls, err := r.scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("pindai port: %w", err)
	}
	m := make(map[int]bool, len(ls))
	for _, l := range ls {
		m[l.Port] = true
	}
	return m, nil
}

// portForLocked mengembalikan port tetap project; bila belum ada, memilih dan menyimpan yang baru.
func (r *Runner) portForLocked(ctx context.Context, project string) (int, error) {
	listening, err := r.listeningPorts(ctx)
	if err != nil {
		return 0, err
	}
	port, ok, err := r.ports.PortFor(ctx, project)
	if err != nil {
		return 0, err
	}
	if ok {
		if listening[port] {
			return 0, fmt.Errorf("%w: %d", ErrPortInUse, port)
		}
		return port, nil
	}
	for c := r.portMin; c <= r.portMax; c++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if r.blocked(c) || listening[c] {
			continue
		}
		// Galat = port sudah dipegang project lain; coba kandidat berikutnya.
		if r.ports.SetPort(ctx, project, c) != nil {
			continue
		}
		return c, nil
	}
	return 0, fmt.Errorf("tidak ada port bebas di rentang %d-%d", r.portMin, r.portMax)
}

// Start menjalankan project. shell != "" -> `sh -c shell`; selain itu argv langsung tanpa shell.
func (r *Runner) Start(ctx context.Context, project, dir string, argv []string, shell string) error {
	if shell == "" && len(argv) == 0 {
		return errors.New("perintah kosong")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	running := 0
	for name, p := range r.procs {
		if p.exited() {
			continue
		}
		if name == project {
			return ErrAlreadyRunning
		}
		running++
	}
	if running >= r.max {
		return ErrMaxReached
	}
	// Sisa proses anak dari run lama yang induknya sudah selesai ikut dibersihkan.
	if old := r.procs[project]; old != nil && groupAlive(old.pgid) {
		_ = syscall.Kill(-old.pgid, syscall.SIGKILL)
	}

	port, err := r.portForLocked(ctx, project)
	if err != nil {
		return err
	}

	var cmd *exec.Cmd
	command := shell
	if shell != "" {
		cmd = exec.Command("sh", "-c", shell)
	} else {
		cmd = exec.Command(argv[0], argv[1:]...)
		command = strings.Join(argv, " ")
	}
	cmd.Dir = dir
	// Env duplikat: nilai terakhir menang (dedup oleh os/exec).
	cmd.Env = append(os.Environ(), "PORT="+strconv.Itoa(port), "HOST=127.0.0.1")
	lb := r.logLocked(project)
	cmd.Stdout, cmd.Stderr = lb, lb // nilai sama -> satu pipa, urutan stdout/stderr terjaga
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Tanpa ini Wait menggantung bila proses anak yang lepas masih memegang pipa.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("jalankan %q: %w", command, err)
	}

	p := &proc{
		command: command, pid: cmd.Process.Pid, pgid: cmd.Process.Pid, port: port,
		startedAt: r.now(), done: make(chan struct{}),
	}
	r.procs[project] = p
	go func() {
		err := cmd.Wait()
		lb.flush()
		if err != nil {
			p.exitErr = err.Error()
		}
		close(p.done)
	}()
	return nil
}

// Status membaca keadaan project. Port sebenarnya diambil dari listener milik grup proses.
func (r *Runner) Status(ctx context.Context, project string) Status {
	r.mu.Lock()
	p := r.procs[project]
	r.mu.Unlock()

	st := Status{Project: project, State: StateStopped}
	if p == nil {
		return st
	}
	st.PID, st.Command, st.Port = p.pid, p.command, p.port
	if p.exited() {
		st.State, st.ExitErr = StateExited, p.exitErr
		return st
	}

	ls, err := r.scan(ctx)
	if err != nil {
		st.State, st.Note = StateStarting, "gagal memindai port: "+err.Error()
		return st
	}
	var loopback []int
	blockedPort := 0
	for _, l := range ls {
		if l.PID <= 0 {
			continue
		}
		if g, err := syscall.Getpgid(l.PID); err != nil || g != p.pgid {
			continue
		}
		if l.Addr == "127.0.0.1" {
			loopback = append(loopback, l.Port)
		} else if blockedPort == 0 {
			blockedPort = l.Port
		}
	}
	switch {
	case len(loopback) > 0:
		st.State, st.Port = StateRunning, loopback[0]
		for _, lp := range loopback {
			if lp == p.port { // utamakan port yang kita minta
				st.Port = lp
			}
		}
	case blockedPort > 0:
		st.State, st.Port = StateBlocked, blockedPort
	default:
		st.State = StateStarting
		if r.now().Sub(p.startedAt) > startingNoteAfter {
			st.Note = "belum listen setelah 120 detik"
		}
	}
	return st
}

// Stop menghentikan seluruh grup proses: SIGTERM, lalu SIGKILL setelah masa tunggu (5 detik).
// Aman dipanggil untuk project yang tidak berjalan.
func (r *Runner) Stop(ctx context.Context, project string) error {
	r.mu.Lock()
	p := r.procs[project]
	r.mu.Unlock()
	if p == nil {
		return nil
	}
	err := r.terminate(ctx, p)
	if err == nil {
		r.mu.Lock()
		if r.procs[project] == p {
			delete(r.procs, project)
		}
		r.mu.Unlock()
	}
	return err
}

func (r *Runner) terminate(ctx context.Context, p *proc) error {
	if p.exited() && !groupAlive(p.pgid) {
		return nil
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGTERM)

	grace := time.NewTimer(r.stopGrace)
	defer grace.Stop()
	stop := make(chan struct{})
	go func() {
		select {
		case <-grace.C:
		case <-ctx.Done():
		}
		close(stop)
	}()
	if waitGone(p, stop) {
		return nil
	}

	_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	final := make(chan struct{})
	t := time.AfterFunc(3*time.Second, func() { close(final) })
	defer t.Stop()
	if waitGone(p, final) {
		return nil
	}
	return fmt.Errorf("grup proses %d belum mati setelah SIGKILL", p.pgid)
}

// waitGone menunggu induk selesai dan seluruh anggota grup hilang, sampai stop ditutup.
func waitGone(p *proc, stop <-chan struct{}) bool {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if p.exited() && !groupAlive(p.pgid) {
			return true
		}
		select {
		case <-stop:
			return p.exited() && !groupAlive(p.pgid)
		case <-tick.C:
		}
	}
}

// groupAlive: masih ada anggota hidup (bukan zombie) di grup proses pgid.
// Selama ada anggota, pgid tidak mungkin dipakai ulang oleh grup lain.
func groupAlive(pgid int) bool {
	if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true // tak bisa memastikan -> anggap masih hidup
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// Format: pid (comm) state ppid pgrp ...; comm boleh berisi spasi/kurung.
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(b[i+1:]))
		if len(f) < 3 || f[0] == "Z" {
			continue
		}
		if g, err := strconv.Atoi(f[2]); err == nil && g == pgid {
			return true
		}
	}
	return false
}

// Restart = Stop lalu Start; port tetap project membuatnya sama.
func (r *Runner) Restart(ctx context.Context, project, dir string, argv []string, shell string) error {
	if err := r.Stop(ctx, project); err != nil {
		return err
	}
	return r.Start(ctx, project, dir, argv, shell)
}

// StopAll menghentikan semua proses secara paralel (dipakai saat gate shutdown).
func (r *Runner) StopAll() {
	r.mu.Lock()
	names := make([]string, 0, len(r.procs))
	for n := range r.procs {
		names = append(names, n)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			_ = r.Stop(context.Background(), n)
		}(n)
	}
	wg.Wait()
}

// Log mengembalikan paling banyak 1000 baris terakhir (stdout+stderr).
func (r *Runner) Log(project string) []string {
	r.mu.Lock()
	lb := r.logLocked(project)
	r.mu.Unlock()
	h, _, cancel := lb.subscribe(false)
	cancel()
	return h
}

// Subscribe: riwayat (<=1000 baris) lalu channel baris baru. cancel melepas langganan dan menutup channel.
// Pelanggan yang lambat kehilangan baris; proses tidak pernah diblokir.
func (r *Runner) Subscribe(project string) (history []string, live <-chan string, cancel func()) {
	r.mu.Lock()
	lb := r.logLocked(project)
	r.mu.Unlock()
	return lb.subscribe(true)
}

// logBuf ring baris log + pelanggan; juga io.Writer yang memotong per baris.
type logBuf struct {
	mu      sync.Mutex
	lines   []string
	partial []byte
	subs    map[int]chan string
	nextID  int
}

func newLogBuf() *logBuf { return &logBuf{subs: map[int]chan string{}} }

func (b *logBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			b.partial = append(b.partial, p...)
			if len(b.partial) >= maxLineLen {
				b.emitLocked()
			}
			break
		}
		b.partial = append(b.partial, p[:i]...)
		b.emitLocked()
		p = p[i+1:]
	}
	return n, nil
}

// flush mengeluarkan sisa baris tanpa newline di akhir proses.
func (b *logBuf) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.partial) > 0 {
		b.emitLocked()
	}
}

func (b *logBuf) emitLocked() {
	line := strings.TrimSuffix(string(b.partial), "\r")
	b.partial = b.partial[:0]
	b.lines = append(b.lines, line)
	if len(b.lines) >= 2*maxLogLines { // pangkas berkala, bukan tiap baris
		b.lines = append([]string(nil), b.lines[len(b.lines)-maxLogLines:]...)
	}
	for _, ch := range b.subs {
		select {
		case ch <- line:
		default: // pelanggan lambat: buang baris ini
		}
	}
}

func (b *logBuf) historyLocked() []string {
	h := b.lines
	if len(h) > maxLogLines {
		h = h[len(h)-maxLogLines:]
	}
	return append([]string(nil), h...)
}

// subscribe mengambil riwayat; bila live, sekaligus mendaftarkan channel (atomik, tanpa celah/duplikat).
func (b *logBuf) subscribe(live bool) ([]string, <-chan string, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.historyLocked()
	if !live {
		return h, nil, func() {}
	}
	ch := make(chan string, subBuffer)
	id := b.nextID
	b.nextID++
	b.subs[id] = ch
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			delete(b.subs, id)
			close(ch) // aman: pengirim juga di bawah b.mu
		})
	}
	return h, ch, cancel
}
