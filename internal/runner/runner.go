// Package runner menjalankan dan menghentikan proses project (dev server) dalam grup proses sendiri,
// menyimpan log, dan membaca port sebenarnya dari listener milik grup itu.
//
// Keadaan project mengikuti GRUP proses, bukan hanya proses induk: induk boleh selesai (mis.
// `npm run dev &`) selama masih ada anggota grup yang hidup, project tetap dianggap berjalan.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"devgate/internal/discover"
	"devgate/internal/store"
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
	maxLogBytes       = 1 << 20  // batas total byte buffer log per project, di samping maxLogLines
	maxLineLen        = 64 << 10 // baris tanpa newline dipotong di sini supaya memori tidak membengkak
	subBuffer         = 256
	startingNoteAfter = 120 * time.Second
	defaultStopGrace  = 5 * time.Second
	killWait          = 3 * time.Second  // tunggu setelah SIGKILL sebelum menyerah
	logSettle         = time.Second      // tunggu pipa log kosong setelah grup selesai
	restartStartLimit = 10 * time.Second // batas Start di dalam Restart
	listenStoreLimit  = 3 * time.Second  // batas waktu menyimpan satu port listen ke store
	listenRefresh     = 5 * time.Minute  // port yang masih listen dicatat ulang tiap selang ini (menjaga "seen" tetap baru)
	listenRetry       = 30 * time.Second // jeda mencoba lagi mencatat port setelah gagal menulis ke DB
)

// orphanPoll: selang pemantauan grup yang induknya sudah selesai (var supaya tes bisa mempercepat).
var orphanPoll = 500 * time.Millisecond

var (
	// ErrPortInUse: port tetap project sedang dipakai proses lain; port tidak dipindah diam-diam.
	ErrPortInUse = errors.New("port tetap project sedang dipakai proses lain")
	// ErrAlreadyRunning: project yang sama masih berjalan.
	ErrAlreadyRunning = errors.New("project sudah berjalan")
	// ErrMaxReached: jumlah proses berjalan sudah sampai batas.
	ErrMaxReached = errors.New("jumlah project berjalan sudah mencapai batas")
	// ErrClosed: runner sedang/sudah shutdown (StopAll dipanggil); proses baru tidak boleh dimulai.
	ErrClosed = errors.New("runner sedang shutdown")
)

// Status keadaan terkini sebuah project.
type Status struct {
	Project   string
	State     State
	Port      int // port listener (running/blocked) atau port tetap (starting/exited); 0 bila stopped
	PID       int
	Command   string
	CommandID string // id perintah yang dijalankan; tetap terisi setelah exited, kosong bila stopped
	ExitErr   string // terisi bila proses induk selesai dengan galat
	Note      string // catatan untuk pengguna, mis. "belum listen setelah 120 detik"
}

// PortStore penyimpan port tetap per project dan beberapa port listen sah terakhir (dipenuhi *store.Store).
// SetPort harus mengembalikan store.ErrPortTaken bila port dipegang project lain.
// Port listen tidak unik antar project (app boleh mengabaikan env PORT dan listen di port lain).
// ListenPorts mengembalikan yang paling baru dilihat dulu; AddListenPort membatasi jumlah yang diingat.
type PortStore interface {
	PortFor(ctx context.Context, project string) (int, bool, error)
	SetPort(ctx context.Context, project string, port int) error
	ListenPorts(ctx context.Context, project string) ([]int, error)
	AddListenPort(ctx context.Context, project string, port int) error
}

// ScanFunc memindai listener (dipenuhi discover.Scan; diinjeksi supaya tes tidak memanggil ss).
type ScanFunc func(context.Context) ([]discover.Listener, error)

type proc struct {
	command, commandID string
	pid                int
	pgid               atomic.Int32 // 0 = grup terbukti kosong; jangan mengirim sinyal lagi (pgid bisa didaur ulang)
	port               int          // port tetap yang diberikan lewat env PORT
	startedAt          time.Time
	done               chan struct{} // ditutup setelah cmd.Wait (induk selesai); exitErr valid sesudahnya
	exitErr            string
	logRd              *os.File      // ujung baca pipa log
	logDone            chan struct{} // ditutup saat pipa log habis (semua penulis menutupnya)
	settleOnce         sync.Once     // menunggu sisa log hanya sekali (lihat finishLog)
	gone               chan struct{} // ditutup saat pgid dinolkan (grup terbukti kosong)
	goneOnce           sync.Once
	notedMu            sync.Mutex
	noted              map[int]time.Time // port listen sah (selain port tetap) -> kapan boleh dicatat lagi (agar tidak menulis tiap poll)
	retryUntil         time.Time         // sebelum waktu ini jangan menulis riwayat lagi (DB gagal); TIDAK ikut di-prune, hanya dihapus saat sukses
}

func (p *proc) parentDone() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// finished: induk sudah selesai DAN grup kosong. Begitu grup terbukti kosong, pgid dihapus supaya pgid
// yang didaur ulang sistem tidak kena sinyal. Ini memperkecil celah, bukan menutupnya sama sekali: antara
// grup kosong dan pgid dinolkan masih ada jeda (paling lama orphanPoll bila ada anggota yatim, atau sampai
// pemanggil berikutnya), dan PID harus berputar penuh dalam jeda itu agar grup asing sempat terkena.
func (p *proc) finished() bool {
	if !p.parentDone() {
		return false
	}
	pg := int(p.pgid.Load())
	if pg == 0 {
		return true
	}
	if groupAlive(pg) {
		return false
	}
	p.pgid.Store(0)
	p.goneOnce.Do(func() { close(p.gone) })
	return true
}

// signal mengirim sinyal ke seluruh grup; no-op bila grup sudah dinyatakan kosong. Pemeriksaan pgid dan
// kill tidak atomik: lihat catatan celah pada finished.
func (p *proc) signal(sig syscall.Signal) {
	if pg := int(p.pgid.Load()); pg > 0 { // pg 0 berarti sinyal ke grup kita sendiri: jangan
		_ = syscall.Kill(-pg, sig)
	}
}

// settleLog menunggu pipa log habis (paling lama d), supaya log lengkap sebelum status exited.
func (p *proc) settleLog(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.logDone:
	case <-t.C:
	}
}

// finishLog dipanggil saat proc exited: menunggu sisa log sekali (paling lama logSettle). Panggilan
// berikutnya tidak menunggu lagi, jadi proses yang lepas grup (setsid) tapi masih memegang stdout tidak
// membuat tiap poll status menunggu. Ujung baca pipa SENGAJA tidak ditutup di sini: menutupnya membuat
// proses lepas itu bisa ikut berhenti kena SIGPIPE/EPIPE (tergantung runtime proses itu; tidak dijamin).
// Goroutine penguras di Start terus menguras
// (ke ring log) sampai semua penulis menutup pipa (lalu menutup ujung baca sendiri, supaya FD tidak
// tertahan per project exited), atau sampai closeLog (Stop / Start ulang project).
func (p *proc) finishLog() {
	p.settleOnce.Do(func() { p.settleLog(logSettle) })
}

// closeLog melepas ujung baca pipa (menghentikan goroutine penguras walau ada penulis yang lepas dari grup).
// Dipanggil hanya oleh Stop dan Start ulang, yaitu saat project memang dihentikan atau diganti prosesnya.
func (p *proc) closeLog() {
	p.settleLog(200 * time.Millisecond)
	_ = p.logRd.Close()
	p.settleLog(time.Second) // tunggu penguras benar-benar selesai (flush sisa baris) sebelum pemanggil lanjut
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

	startMu sync.Mutex // menserialkan Start (cek batas + alokasi port + daftar proc), tanpa menahan mu
	closed  bool       // diset StopAll di bawah startMu: tidak ada proses baru sesudahnya
	mu      sync.Mutex // hanya melindungi peta procs/logs; tidak dipegang saat I/O
	procs   map[string]*proc
	logs    map[string]*logBuf // log bertahan antar restart supaya pelanggan SSE tidak putus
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

func (r *Runner) lookup(project string) *proc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.procs[project]
}

func (r *Runner) snapshot() map[string]*proc {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]*proc, len(r.procs))
	for k, v := range r.procs {
		m[k] = v
	}
	return m
}

func (r *Runner) logFor(project string) *logBuf {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.logs[project]
	if b == nil {
		b = newLogBuf()
		r.logs[project] = b
	}
	return b
}

// allowed: port berada di rentang dan tidak diblokir.
func (r *Runner) allowed(port int) bool {
	return port >= r.portMin && port <= r.portMax && !r.blocked(port)
}

// PortsOf mengembalikan port yang pernah dipakai project untuk dibagikan, walau project sedang stopped:
// port tetap tersimpan dan beberapa port listen sah terakhir (bisa berbeda bila app mengabaikan env PORT).
// Urutan: port tetap dulu, lalu port listen paling baru dulu; tanpa duplikat. Kosong bila belum ada.
// Galat database dicatat (slog.Warn) dan bagian itu dilewati, bukan ditelan diam-diam.
func (r *Runner) PortsOf(ctx context.Context, project string) []int {
	var out []int
	seen := map[int]bool{}
	add := func(p int) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if port, ok, err := r.ports.PortFor(ctx, project); err != nil {
		slog.Warn("gagal membaca port tetap project", "project", project, "err", err)
	} else if ok {
		add(port)
	}
	ls, err := r.ports.ListenPorts(ctx, project)
	if err != nil {
		slog.Warn("gagal membaca port listen project", "project", project, "err", err)
	}
	for _, p := range ls {
		add(p)
	}
	return out
}

// noteListens mencatat port listen sah (yang BEDA dari port tetap) ke store. Ports = semua port sah yang
// sedang listen pada poll ini; port yang sedang ditampilkan ada PALING AKHIR supaya menjadi yang terbaru
// di riwayat terbatas (store.MaxListenPorts), bukan yang tertua. Pencatatan hanya jalan bila ada port yang
// jatuh tempo (baru terlihat, atau sudah listenRefresh sejak dicatat); saat itu SEMUA port yang masih
// listen dicatat ulang, jadi port utama tidak tergeser port lain yang datang-pergi. Gagal menulis ke DB
// menunda semua percobaan berikutnya listenRetry (`retryUntil`, per proc; DB macet tidak memperlambat tiap
// poll walau port keluar-masuk) dan membatalkan sisa batch. Entri `noted` port yang tidak listen pada poll
// ini dibuang, jadi port yang tergeser lalu kembali dicatat segera; `retryUntil` sengaja tidak ikut dibuang.
// Catatan lama tidak dihapus saat app kembali memakai port tetap, supaya link di port lama tetap bisa dicabut.
func (r *Runner) noteListens(project string, p *proc, ports []int) {
	now := r.now()
	p.notedMu.Lock()
	// Buang entri port yang tidak listen pada poll ini: port yang tergeser dari riwayat lalu kembali listen
	// harus dicatat ulang SEGERA, bukan menunggu jatuh tempo lama.
	if len(p.noted) > 0 {
		cur := make(map[int]bool, len(ports))
		for _, port := range ports {
			cur[port] = true
		}
		for port := range p.noted {
			if !cur[port] {
				delete(p.noted, port)
			}
		}
	}
	if len(ports) == 0 {
		p.notedMu.Unlock()
		return
	}
	due := false
	if now.Before(p.retryUntil) { // DB baru gagal (atau penulisan sedang berjalan): tunda
		p.notedMu.Unlock()
		return
	}
	for _, port := range ports {
		if next, ok := p.noted[port]; !ok || !now.Before(next) {
			due = true
			break
		}
	}
	if !due {
		p.notedMu.Unlock()
		return
	}
	// Pasang jeda SEBELUM menulis (di bawah kunci yang sama dengan pemeriksaan): poll lain yang bersamaan
	// langsung melihatnya dan tidak ikut mencoba. Hanya batch yang sukses seluruhnya menghapusnya.
	p.retryUntil = now.Add(listenRetry)
	if p.noted == nil {
		p.noted = map[int]time.Time{}
	}
	p.notedMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), listenStoreLimit)
	defer cancel()
	for _, port := range ports {
		if err := r.ports.AddListenPort(ctx, project, port); err != nil {
			slog.Warn("gagal mencatat port listen", "project", project, "port", port, "err", err)
			return
		}
		p.notedMu.Lock()
		p.noted[port] = now.Add(listenRefresh)
		p.notedMu.Unlock()
	}
	p.notedMu.Lock()
	p.retryUntil = time.Time{}
	p.notedMu.Unlock()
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

// portFor mengembalikan port tetap project. Bila belum ada, atau port tersimpan kini tidak diizinkan
// (diblokir / di luar rentang), memilih port baru yang sah dan menyimpannya. Port tersimpan yang SAH dan sedang
// dipakai proses lain -> ErrPortInUse (tidak berpindah diam-diam); port tersimpan yang tak sah selalu diganti. Dipanggil di bawah startMu.
func (r *Runner) portFor(ctx context.Context, project string) (int, error) {
	listening, err := r.listeningPorts(ctx)
	if err != nil {
		return 0, err
	}
	old, ok, err := r.ports.PortFor(ctx, project)
	if err != nil {
		return 0, err
	}
	// Port lama yang tak sah (blocklist/di luar rentang) tak pernah dipakai lagi, walau sedang
	// dipakai proses lain: diganti port baru (putaran 9, butir 1). Port sah yang sedang dipakai
	// tetap ErrPortInUse.
	if ok && r.allowed(old) {
		if listening[old] {
			return 0, fmt.Errorf("%w: %d", ErrPortInUse, old)
		}
		return old, nil
	}
	for c := r.portMin; c <= r.portMax; c++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if r.blocked(c) || listening[c] {
			continue
		}
		switch err := r.ports.SetPort(ctx, project, c); {
		case err == nil:
			if ok {
				slog.Warn("port tetap project tidak lagi diizinkan, dipindah ke port baru",
					"project", project, "port_lama", old, "port_baru", c)
			}
			return c, nil
		case errors.Is(err, store.ErrPortTaken):
			// Dipegang project lain; coba kandidat berikutnya.
		default:
			return 0, err
		}
	}
	return 0, fmt.Errorf("tidak ada port bebas di rentang %d-%d", r.portMin, r.portMax)
}

// Start menjalankan project. shell != "" -> `sh -c shell`; selain itu argv langsung tanpa shell.
// commandID dicatat dan muncul di Status.CommandID.
func (r *Runner) Start(ctx context.Context, project, dir string, argv []string, shell, commandID string) error {
	if shell == "" && len(argv) == 0 {
		return errors.New("perintah kosong")
	}
	r.startMu.Lock()
	defer r.startMu.Unlock()
	if r.closed {
		return ErrClosed
	}

	// Proses yang induknya sudah selesai tetapi grupnya masih hidup tetap dihitung berjalan
	// (Stop-lah yang membersihkannya), jadi entri lama di sini pasti sudah benar-benar kosong.
	running := 0
	snap := r.snapshot()
	for name, p := range snap {
		if p.finished() {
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

	port, err := r.portFor(ctx, project)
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
	// Periksa dulu hal yang pasti membuat start gagal (binary tak ditemukan, folder hilang), SEBELUM log lama
	// dilepas: Start yang gagal tidak boleh memutus penulis lepas proses lama (pipa dilepas = SIGPIPE).
	if cmd.Err != nil { // nama tanpa slash tidak ditemukan di PATH
		return fmt.Errorf("jalankan %q: %w", command, cmd.Err)
	}
	if shell == "" && strings.Contains(argv[0], "/") { // exec.Command tidak memeriksa path berslash
		bin := argv[0]
		if !filepath.IsAbs(bin) {
			bin = filepath.Join(dir, bin) // path relatif dihitung dari folder project (cmd.Dir)
		}
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("jalankan %q: %w", command, err)
		}
	}
	// Galat asli (izin, tidak ada, dst.) ikut dibungkus (%w) supaya tercatat di journal lewat slog.Error di
	// pemanggil; klien hanya menerima pesan umum.
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("jalankan %q: folder project tidak bisa dipakai: %w", command, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("jalankan %q: %s bukan folder", command, dir)
	}

	// Lepas penguras proses lama LEBIH DULU, sebelum proses baru lahir (proses lama pasti sudah finished di
	// sini: kalau belum, ErrAlreadyRunning di atas). closeLog menunggu penguras selesai dan mem-flush sisa baris
	// tanpa newline, jadi log lama tidak bercampur dengan keluaran baru; jeda menunggunya (sampai ~1,2 detik
	// bila ada penulis lepas yang masih memegang pipa) terjadi sebelum ada proses baru yang bisa terlewat Stop.
	r.mu.Lock()
	old := r.procs[project]
	r.mu.Unlock()
	if old != nil {
		old.closeLog()
	}

	// Env duplikat: nilai terakhir menang (dedup oleh os/exec).
	cmd.Env = append(os.Environ(), "PORT="+strconv.Itoa(port), "HOST=127.0.0.1")
	// Pipa log milik sendiri (bukan goroutine salin os/exec): Wait tidak menunggu pipa, jadi anak
	// yang tertinggal tetap bisa menulis log setelah induk selesai. stdout+stderr satu pipa -> urutan terjaga.
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("buat pipa log: %w", err)
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return fmt.Errorf("jalankan %q: %w", command, err)
	}
	pw.Close() // yang tersisa hanya salinan di proses anak

	p := &proc{
		command: command, commandID: commandID, pid: cmd.Process.Pid, port: port,
		startedAt: r.now(), done: make(chan struct{}), logRd: pr, logDone: make(chan struct{}), gone: make(chan struct{}),
	}
	p.pgid.Store(int32(cmd.Process.Pid))
	lb := r.logFor(project)
	go func() {
		_, _ = io.Copy(lb, pr) // berhenti saat semua penulis menutup pipa (EOF), atau saat closeLog
		pr.Close()             // EOF: lepas FD (closeLog menutup lebih awal; Close ganda tidak berbahaya)
		lb.flush()
		close(p.logDone)
	}()
	poll := orphanPoll // dibaca di sini (bukan di goroutine) supaya tes yang mengubah orphanPoll tak berlomba dengan goroutine lama
	go func() {
		if err := cmd.Wait(); err != nil {
			p.exitErr = err.Error()
		}
		close(p.done)
		// Nolkan pgid segera setelah grup kosong (PGID bisa didaur ulang sistem). Bila anggota grup yatim
		// masih hidup, pantau ringan sampai kosong; Stop yang membunuhnya juga menutup p.gone.
		if p.finished() {
			return
		}
		tick := time.NewTicker(poll)
		defer tick.Stop()
		for {
			select {
			case <-p.gone:
				return
			case <-tick.C:
				if p.finished() {
					return
				}
			}
		}
	}()

	r.mu.Lock()
	r.procs[project] = p
	r.mu.Unlock()
	return nil
}

// CommandID mengembalikan ID perintah yang sedang/terakhir dijalankan project, atau "" bila belum pernah. Tanpa
// pindai port (beda dengan Status): nilainya tetap sejak Start, jadi aman dipanggil di jalur yang tak butuh port.
func (r *Runner) CommandID(project string) string {
	if p := r.lookup(project); p != nil {
		return p.commandID
	}
	return ""
}

// Status membaca keadaan project. Port sebenarnya diambil dari listener milik grup proses.
func (r *Runner) Status(ctx context.Context, project string) Status {
	p := r.lookup(project)
	if p == nil {
		return Status{Project: project, State: StateStopped}
	}
	return r.statusOf(project, p, func() ([]discover.Listener, error) { return r.scan(ctx) })
}

// ProjectOfPort mencari project runner yang memiliki port di snapshot listener ls: hanya listener 127.0.0.1 di
// port itu (alamat lain tak bisa dicapai nginx), dan pemiliknya ditentukan dari grup proses (PGID) listener,
// sama seperti statusOf; BUKAN dari Status.Port, jadi listener lain di port yang sama (mis. proses project lain di
// 127.0.0.1 saat project ini hanya blocked di [::1]) tidak salah dikenali. Kosong bila tak ada yang cocok
// (server manual, project exited, proses di luar grup). Tidak memindai ulang.
func (r *Runner) ProjectOfPort(ls []discover.Listener, port int) string {
	snap := r.snapshot()
	for _, l := range ls {
		if l.Port != port || l.Addr != "127.0.0.1" || l.PID <= 0 {
			continue
		}
		g, err := syscall.Getpgid(l.PID)
		if err != nil {
			continue
		}
		for name, p := range snap {
			if pg := int(p.pgid.Load()); pg != 0 && pg == g && !p.finished() {
				return name
			}
		}
	}
	return ""
}

// StatusAllWith membaca keadaan semua project yang dikenal runner dari snapshot listener milik pemanggil
// (hasil SATU kali pindai; runner tidak memindai lagi), supaya status dan data lain dalam satu request berasal
// dari pindaian yang sama. Project yang tak pernah dijalankan tidak ada di map; pemanggil memakai zero Status
// (= stopped). Key = nama project. scanErr diperlakukan sebagai galat pindai (project yang belum exited ->
// starting + catatan). Snapshot hanya membuat respons konsisten; ia tidak mencegah proses yang baru listen
// sesudah pindai (lihat batasan di spek, putaran 14).
func (r *Runner) StatusAllWith(ls []discover.Listener, scanErr error) map[string]Status {
	scan := func() ([]discover.Listener, error) { return ls, scanErr }
	snap := r.snapshot()
	out := make(map[string]Status, len(snap))
	for name, p := range snap {
		out[name] = r.statusOf(name, p, scan)
	}
	return out
}

// statusOf menghitung Status satu proc; scan dipanggil hanya bila proc belum exited.
func (r *Runner) statusOf(project string, p *proc, scan func() ([]discover.Listener, error)) Status {
	st := Status{Project: project, State: StateStopped}
	st.PID, st.Command, st.CommandID, st.Port = p.pid, p.command, p.commandID, p.port
	pg := int(p.pgid.Load())
	if p.finished() || pg == 0 {
		p.finishLog() // semua penulis sudah pergi: tunggu sisa log terbaca (sekali saja)
		st.State, st.ExitErr = StateExited, p.exitErr
		return st
	}

	ls, err := scan()
	if err != nil {
		st.State, st.Note = StateStarting, "gagal memindai port: "+err.Error()
		return st
	}
	var valid []int // listener loopback grup yang lolos rentang dan tidak diblokir
	ownPort := false
	blockedPort := 0
	for _, l := range ls {
		if l.PID <= 0 {
			continue
		}
		if g, err := syscall.Getpgid(l.PID); err != nil || g != pg {
			continue
		}
		if l.Addr == "127.0.0.1" {
			if l.Port == p.port {
				ownPort = true
			} else if r.allowed(l.Port) {
				valid = append(valid, l.Port)
			}
		} else if blockedPort == 0 {
			blockedPort = l.Port
		}
	}
	// Port sah selain port tetap dicatat walau port tetap juga listen (app bisa listen di dua port),
	// supaya "Cabut semua akses" tahu semuanya. Port yang ditampilkan dicatat paling akhir.
	noted := valid
	if !ownPort && len(valid) > 0 {
		noted = append(append([]int(nil), valid[1:]...), valid[0])
	}
	r.noteListens(project, p, noted) // juga saat kosong: membersihkan entri port yang sudah tidak listen
	switch {
	case ownPort: // utamakan port yang kita minta
		st.State, st.Port = StateRunning, p.port
	case len(valid) > 0:
		st.State, st.Port = StateRunning, valid[0]
	case blockedPort > 0:
		st.State, st.Port = StateBlocked, blockedPort
	default:
		st.State = StateStarting // listener loopback yang tidak sah diabaikan
		if r.now().Sub(p.startedAt) > startingNoteAfter {
			st.Note = "belum listen setelah 120 detik"
		}
	}
	return st
}

// Stop menghentikan seluruh grup proses: SIGTERM, lalu SIGKILL setelah masa tunggu (5 detik).
// Tidak terputus oleh batalnya ctx pemanggil. Aman dipanggil untuk project yang tidak berjalan.
func (r *Runner) Stop(ctx context.Context, project string) error {
	p := r.lookup(project)
	if p == nil {
		return nil
	}
	if err := r.terminate(ctx, p); err != nil {
		return err
	}
	// closeLog SEBELUM menghapus entri: Start yang datang sesudah Stop masih melihat proc ini dan ikut
	// menunggu penguranya selesai, jadi keluaran proses baru tidak bercampur dengan sisa baris proses lama.
	p.closeLog()
	r.mu.Lock()
	if r.procs[project] == p {
		delete(r.procs, project)
	}
	r.mu.Unlock()
	return nil
}

// MaxStopDuration dan MaxRestartDuration: PERKIRAAN batas atas lama Stop dan Restart di server, dipakai UI untuk
// menentukan batas waktu request (tes di internal/web membandingkan app.js dengan konstanta ini). Terdiri dari
// eskalasi SIGTERM -> SIGKILL (stopGrace + killWait + 1 dtk batas terminate), tunggu pipa log (logSettle), dan
// margin 1 dtk untuk pindai status dan pekerjaan kecil lain; Restart menambah batas Start. TIDAK termasuk waktu
// menunggu startMu bila Start/Stop project lain sedang berjalan, jadi ini perkiraan, bukan jaminan.
const (
	MaxStopDuration    = defaultStopGrace + killWait + time.Second + logSettle + time.Second
	MaxRestartDuration = MaxStopDuration + restartStartLimit
)

// terminate: SIGTERM ke grup, lalu SIGKILL bila belum habis setelah stopGrace. Konteks pemanggil
// (mis. tab ditutup) tidak boleh memotong eskalasi ini, jadi dilepas dari pembatalannya dan diberi batas sendiri.
func (r *Runner) terminate(ctx context.Context, p *proc) error {
	if p.finished() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.stopGrace+killWait+time.Second)
	// Batas terminate = 9 dtk bila stopGrace bawaan; MaxStopDuration (11 dtk) = batas ini + logSettle (closeLog) + margin 1 dtk.
	defer cancel()
	pg := int(p.pgid.Load())

	p.signal(syscall.SIGTERM)
	grace := time.NewTimer(r.stopGrace)
	defer grace.Stop()
	if waitGone(ctx, p, grace.C) {
		return nil
	}

	p.signal(syscall.SIGKILL)
	final := time.NewTimer(killWait)
	defer final.Stop()
	if waitGone(ctx, p, final.C) {
		return nil
	}
	return fmt.Errorf("grup proses %d belum mati setelah SIGKILL", pg)
}

// waitGone menunggu induk selesai dan seluruh anggota grup hilang, sampai limit berbunyi atau ctx selesai.
// Tidak membuat goroutine, jadi tidak ada yang bocor pada jalur proses mati cepat.
func waitGone(ctx context.Context, p *proc, limit <-chan time.Time) bool {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if p.finished() {
			return true
		}
		select {
		case <-limit:
			return p.finished()
		case <-ctx.Done():
			return p.finished()
		case <-tick.C:
		}
	}
}

// groupAlive: masih ada anggota hidup (bukan zombie) di grup proses pgid.
// Selama ada anggota, pgid tidak mungkin dipakai ulang oleh grup lain; celah hanya ada setelah grup kosong
// dan sebelum pgid dinolkan (lihat finished).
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

// Restart = Stop lalu Start; port tetap project membuatnya sama. Tidak terputus oleh batalnya ctx
// pemanggil: begitu Stop berhasil, Start tetap dijalankan.
func (r *Runner) Restart(ctx context.Context, project, dir string, argv []string, shell, commandID string) error {
	ctx = context.WithoutCancel(ctx)
	if err := r.Stop(ctx, project); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, restartStartLimit)
	defer cancel()
	return r.Start(ctx, project, dir, argv, shell, commandID)
}

// StopAll menghentikan semua proses secara paralel (dipakai saat gate shutdown).
func (r *Runner) StopAll() {
	r.startMu.Lock()
	r.closed = true // Start/Restart yang datang sesudah ini ditolak; yang sudah terdaftar masuk snapshot
	r.startMu.Unlock()
	snap := r.snapshot()
	var wg sync.WaitGroup
	for n := range snap {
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
	h, _, cancel := r.logFor(project).subscribe(false)
	cancel()
	return h
}

// Subscribe: riwayat (<=1000 baris) lalu channel baris baru. cancel melepas langganan dan menutup channel.
// Pelanggan yang lambat kehilangan baris; proses tidak pernah diblokir.
func (r *Runner) Subscribe(project string) (history []string, live <-chan string, cancel func()) {
	return r.logFor(project).subscribe(true)
}

// logBuf ring baris log + pelanggan; juga io.Writer yang memotong per baris.
type logBuf struct {
	mu      sync.Mutex
	lines   []string
	size    int // jumlah byte semua baris di lines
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
	b.size += len(line)
	// Buang yang tertua bila melebihi batas baris atau batas byte total.
	for len(b.lines) > maxLogLines || b.size > maxLogBytes {
		b.size -= len(b.lines[0])
		b.lines[0] = "" // lepas referensi string
		b.lines = b.lines[1:]
	}
	for _, ch := range b.subs {
		select {
		case ch <- line:
		default: // pelanggan lambat: buang baris ini
		}
	}
}

func (b *logBuf) historyLocked() []string {
	return append([]string(nil), b.lines...)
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
