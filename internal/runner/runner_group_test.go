package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"devgate/internal/discover"
)

// childPID menunggu baris "child=<pid>" di log project dan mengembalikan pid-nya.
func childPID(t *testing.T, r *Runner, project string) int {
	t.Helper()
	var child int
	waitFor(t, "pid anak", func() bool {
		l, ok := hasLine(r.Log(project), func(s string) bool { return strings.HasPrefix(s, "child=") })
		if ok {
			child, _ = strconv.Atoi(strings.TrimPrefix(l, "child="))
		}
		return ok
	})
	return child
}

func waitParentDone(t *testing.T, r *Runner, project string) *proc {
	t.Helper()
	p := r.lookup(project)
	waitFor(t, "induk selesai", func() bool { return p.parentDone() })
	return p
}

// R1: induk selesai tetapi anak masih hidup -> project tetap berjalan, log anak tetap tertangkap,
// lalu exited hanya setelah grup kosong.
func TestOrphanChildKeepsProjectRunningAndLogs(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `(sleep 1.5; echo late) & exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	p := waitParentDone(t, r, "p")
	if st := r.Status(ctx(), "p"); st.State != StateStarting || p.pgid.Load() == 0 {
		t.Fatalf("anak masih hidup, state harus starting: %+v", st)
	}
	waitFor(t, "log dari anak setelah induk selesai", func() bool {
		_, ok := hasLine(r.Log("p"), func(s string) bool { return s == "late" })
		return ok
	})
	waitFor(t, "exited setelah grup kosong", func() bool { return r.Status(ctx(), "p").State == StateExited })
}

func TestOrphanChildFollowsListenerAndKeepsExitErr(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 2 & echo child=$!; exit 3`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	waitParentDone(t, r, "p")
	fs.set(discover.Listener{Port: fp.get("p"), Addr: "127.0.0.1", PID: child})
	if st := r.Status(ctx(), "p"); st.State != StateRunning {
		t.Fatalf("state harus mengikuti listener anak: %+v", st)
	}
	fs.set()
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	if e := r.Status(ctx(), "p").ExitErr; !strings.Contains(e, "exit status 3") {
		t.Fatalf("ExitErr induk harus tersimpan: %q", e)
	}
}

func TestOrphanChildCountsTowardMaxAndStopKillsIt(t *testing.T) {
	r, _, _ := newTest(t, 1)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 300 & echo child=$!; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	waitParentDone(t, r, "p")
	if err := r.Start(ctx(), "q", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrMaxReached) {
		t.Fatalf("anak yang tertinggal harus dihitung ke batas: %v", err)
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("project yang sama masih berjalan: %v", err)
	}
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	if alive(child) {
		t.Fatal("Stop harus membunuh anak yang tertinggal")
	}
	if err := r.Start(ctx(), "q", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatalf("slot harus kosong: %v", err)
	}
}

// R2: pembatalan konteks pemanggil tidak boleh memotong SIGTERM -> SIGKILL (proses diberi waktu bersih-bersih).
func TestStopIgnoresCallerCancellation(t *testing.T) {
	r, _, _ := newTest(t, 4)
	dir := t.TempDir()
	script := `trap 'sleep 0.5; echo cleaned > marker; exit 0' TERM; echo ready; while :; do sleep 0.1; done`
	if err := r.Start(ctx(), "p", dir, nil, script, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ready", func() bool { return len(r.Log("p")) > 0 })
	cctx, cancel := context.WithCancel(ctx())
	cancel()
	if err := r.Stop(cctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); err != nil {
		t.Fatalf("proses harus sempat bersih-bersih setelah SIGTERM: %v", err)
	}
}

func TestRestartWithCanceledContextStillStarts(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid1 := r.Status(ctx(), "p").PID
	cctx, cancel := context.WithCancel(ctx())
	cancel()
	if err := r.Restart(cctx, "p", t.TempDir(), nil, "sleep 30", "c2"); err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx(), "p")
	if st.PID == pid1 || !alive(st.PID) || st.CommandID != "c2" {
		t.Fatalf("Start setelah Stop harus tetap jalan: %+v", st)
	}
	if alive(pid1) {
		t.Fatal("proses lama masih hidup")
	}
}

// errPorts membungkus fakePorts dan menghitung SetPort; galat selain ErrPortTaken.
type errPorts struct {
	*fakePorts
	calls atomic.Int32
	err   error
}

func (e *errPorts) SetPort(context.Context, string, int) error {
	e.calls.Add(1)
	return e.err
}

// R3: galat selain ErrPortTaken dikembalikan langsung, tanpa mencoba seluruh rentang.
func TestSetPortOtherErrorStopsImmediately(t *testing.T) {
	boom := errors.New("disk penuh")
	ep := &errPorts{fakePorts: newFakePorts(), err: boom}
	r := New(4, (&fakeScan{}).scan, ep, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if c := ep.calls.Load(); c != 1 {
		t.Fatalf("SetPort dipanggil %d kali, mau 1", c)
	}
	if st := r.Status(ctx(), "p"); st.State != StateStopped {
		t.Fatalf("tidak boleh ada proses: %+v", st)
	}
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// R4: port tersimpan yang kini diblokir / di luar rentang diganti port sah, lengkap dengan peringatan.
func TestStickyPortNoLongerAllowedIsReplaced(t *testing.T) {
	cases := map[string]struct {
		old     int
		blocked func(int) bool
	}{
		"di luar rentang": {old: 3000},
		"diblokir":        {old: tMin + 5, blocked: func(p int) bool { return p == tMin+5 }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			buf := captureSlog(t)
			fs, fp := &fakeScan{}, newFakePorts()
			fp.m["p"] = c.old
			r := New(4, fs.scan, fp, tMin, tMax, c.blocked)
			t.Cleanup(r.StopAll)
			if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
				t.Fatal(err)
			}
			got := fp.get("p")
			if got == c.old || got < tMin || got > tMax || (c.blocked != nil && c.blocked(got)) {
				t.Fatalf("port baru %d tidak sah (lama %d)", got, c.old)
			}
			log := buf.String()
			for _, want := range []string{"level=WARN", "project=p", "port_lama=" + strconv.Itoa(c.old), "port_baru=" + strconv.Itoa(got)} {
				if !strings.Contains(log, want) {
					t.Fatalf("log tanpa %q:\n%s", want, log)
				}
			}
		})
	}
}

// Putaran 9, butir 1: port tetap tak sah diganti walau sedang dipakai proses lain.
func TestStickyPortNotAllowedButInUseIsReplaced(t *testing.T) {
	fs, fp := &fakeScan{}, newFakePorts()
	fp.m["p"] = 3000 // di luar rentang
	fs.set(discover.Listener{Port: 3000, Addr: "127.0.0.1", PID: 1})
	r := New(4, fs.scan, fp, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatalf("port tak sah harus diganti, bukan galat: %v", err)
	}
	if got := fp.get("p"); got == 3000 || got < tMin || got > tMax {
		t.Fatalf("port baru tidak sah: %d", got)
	}
}

// Port tetap sah yang sedang dipakai proses lain tetap ErrPortInUse dan tidak berpindah.
func TestStickyPortAllowedButInUseStaysErrPortInUse(t *testing.T) {
	fs, fp := &fakeScan{}, newFakePorts()
	fp.m["p"] = tMin + 5
	fs.set(discover.Listener{Port: tMin + 5, Addr: "127.0.0.1", PID: 1})
	r := New(4, fs.scan, fp, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrPortInUse) {
		t.Fatalf("want ErrPortInUse, got %v", err)
	}
	if fp.get("p") != tMin+5 {
		t.Fatalf("port tidak boleh berpindah diam-diam: %d", fp.get("p"))
	}
}

// R5: urutan pemilihan port running.
func TestStatusPortSelection(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, own := r.Status(ctx(), "p").PID, fp.get("p")
	lo := func(port int) discover.Listener { return discover.Listener{Port: port, Addr: "127.0.0.1", PID: pid} }

	// Hanya listener tidak sah (di luar rentang): diabaikan, state tetap starting.
	fs.set(lo(3000), lo(80))
	if st := r.Status(ctx(), "p"); st.State != StateStarting {
		t.Fatalf("listener tak sah harus diabaikan: %+v", st)
	}
	// Tak sah di depan, sah di belakang: ambil yang sah pertama.
	other := tMin + 90
	fs.set(lo(3000), lo(other))
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != other {
		t.Fatalf("harus listener sah pertama: %+v", st)
	}
	// Port milik sendiri menang walau urutannya belakangan.
	fs.set(lo(other), lo(own))
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != own {
		t.Fatalf("port sendiri harus diutamakan: %+v", st)
	}
	// Port diblokir tidak sah.
	r.blocked = func(p int) bool { return p == other }
	fs.set(lo(other))
	if st := r.Status(ctx(), "p"); st.State != StateStarting {
		t.Fatalf("port diblokir harus diabaikan: %+v", st)
	}
}

// R6: setelah Stop (di Restart), grup lama benar-benar hilang sebelum port dipindai, jadi tidak ada
// ErrPortInUse palsu dari listener anak yang sedang sekarat.
func TestRestartWaitsGroupGoneBeforeScanningPorts(t *testing.T) {
	fp := newFakePorts()
	var child atomic.Int32
	port := tMin + 7
	fp.m["p"] = port
	scan := func(context.Context) ([]discover.Listener, error) {
		if c := int(child.Load()); c > 0 && alive(c) {
			return []discover.Listener{{Port: port, Addr: "127.0.0.1", PID: c}}, nil
		}
		return nil, nil
	}
	r := New(4, scan, fp, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 300 & echo child=$!; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child.Store(int32(childPID(t, r, "p")))
	waitParentDone(t, r, "p")
	if err := r.Restart(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatalf("Restart gagal (ErrPortInUse palsu?): %v", err)
	}
	if alive(int(child.Load())) {
		t.Fatal("anak lama masih hidup")
	}
}

// R7: grup yang terbukti kosong tidak pernah disinyal lagi.
func TestFinishedGroupNeverSignaledAgain(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 1 & exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	p := r.lookup("p")
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	if pg := p.pgid.Load(); pg != 0 {
		t.Fatalf("pgid harus 0 setelah grup kosong, %d", pg)
	}
	// Jika penjagaan hilang, Kill(-0) berarti grup proses tes ini; SIGCONT tidak berbahaya.
	p.signal(syscall.SIGCONT)
	p.signal(syscall.SIGTERM) // no-op karena pgid 0
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
}

// R8: Stop pada proses yang cepat mati tidak meninggalkan goroutine.
func TestStopLeavesNoGoroutines(t *testing.T) {
	r, _, _ := newTest(t, 30)
	r.stopGrace = time.Hour // goroutine yang menunggu grace.C akan bertahan sejam bila bocor
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("p%d", i)
		if err := r.Start(ctx(), name, t.TempDir(), nil, "sleep 30", ""); err != nil {
			t.Fatal(err)
		}
		if err := r.Stop(ctx(), name); err != nil {
			t.Fatal(err)
		}
	}
	var after int
	for i := 0; i < 100; i++ {
		after = runtime.NumGoroutine()
		if after <= before+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine bocor: sebelum %d, sesudah %d", before, after)
}

// R9: buffer log dibatasi byte totalnya, bukan hanya jumlah baris.
func TestLogBufferCappedByBytes(t *testing.T) {
	b := newLogBuf()
	line := strings.Repeat("x", 50_000)
	for i := 0; i < 100; i++ {
		fmt.Fprintf(b, "%s%03d\n", line, i)
	}
	h, _, _ := b.subscribe(false)
	total := 0
	for _, l := range h {
		total += len(l)
	}
	if total > maxLogBytes || len(h) == 0 {
		t.Fatalf("total %d byte (%d baris), batas %d", total, len(h), maxLogBytes)
	}
	if !strings.HasSuffix(h[len(h)-1], "099") || len(h) < 15 {
		t.Fatalf("baris terbaru harus tetap ada, len=%d last=%q", len(h), h[len(h)-1][len(h[len(h)-1])-3:])
	}
	if b.size != total {
		t.Fatalf("size tercatat %d, sebenarnya %d", b.size, total)
	}
}

// R10: commandID dicatat dan PortsOf mengembalikan port tetap walau stopped.
func TestCommandIDAndPortOf(t *testing.T) {
	r, _, fp := newTest(t, 4)
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 0 {
		t.Fatalf("belum ada port: %v", ps)
	}
	if st := r.Status(ctx(), "p"); st.CommandID != "" {
		t.Fatalf("stopped harus tanpa CommandID: %+v", st)
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "exit 0", "cmd-7"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	if st := r.Status(ctx(), "p"); st.CommandID != "cmd-7" {
		t.Fatalf("CommandID harus bertahan setelah exited: %+v", st)
	}
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx(), "p")
	if st.State != StateStopped || st.CommandID != "" {
		t.Fatalf("setelah Stop: %+v", st)
	}
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 1 || ps[0] != fp.get("p") {
		t.Fatalf("PortsOf=%v want [%d]", ps, fp.get("p"))
	}
}

// Tidak ada goroutine/proses yang ikut mati karena Start dua kali pada nama yang sama dari goroutine berbeda.
func TestConcurrentStartSameProjectOnlyOneWins(t *testing.T) {
	r, _, _ := newTest(t, 4)
	var wg sync.WaitGroup
	var ok, dup atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrAlreadyRunning):
				dup.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || dup.Load() != 7 {
		t.Fatalf("ok=%d dup=%d", ok.Load(), dup.Load())
	}
}

// R11: StatusAllWith membaca semua project dari SATU snapshot tanpa memindai sendiri.
func TestStatusAllWithUsesOneSnapshot(t *testing.T) {
	fs := &fakeScan{}
	var calls atomic.Int32
	scan := func(c context.Context) ([]discover.Listener, error) {
		calls.Add(1)
		return fs.scan(c)
	}
	fp := newFakePorts()
	r := New(4, scan, fp, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	for _, n := range []string{"a", "b", "c"} {
		if err := r.Start(ctx(), n, t.TempDir(), nil, "sleep 30", "id-"+n); err != nil {
			t.Fatal(err)
		}
	}
	pidB := r.Status(ctx(), "b").PID
	fs.set(discover.Listener{Port: fp.get("b"), Addr: "127.0.0.1", PID: pidB})
	calls.Store(0)
	ls, err := scan(ctx()) // satu pindaian oleh pemanggil
	all := r.StatusAllWith(ls, err)
	if c := calls.Load(); c != 1 {
		t.Fatalf("scan dipanggil %d kali, mau 1 (milik pemanggil)", c)
	}
	if len(all) != 3 {
		t.Fatalf("len=%d: %+v", len(all), all)
	}
	if all["b"].State != StateRunning || all["a"].State != StateStarting || all["c"].CommandID != "id-c" {
		t.Fatalf("hasil: %+v", all)
	}
	if _, ok := all["tak-pernah"]; ok {
		t.Fatal("project tak dikenal tidak boleh ada")
	}
	// Status tunggal tetap sama dengan entri StatusAllWith.
	if one := r.Status(ctx(), "b"); !reflect.DeepEqual(one, all["b"]) {
		t.Fatalf("Status %+v != StatusAllWith %+v", one, all["b"])
	}
}

func TestStatusAllWithExitedNeedsNoListeners(t *testing.T) {
	fs := &fakeScan{}
	var calls atomic.Int32
	r := New(4, func(c context.Context) ([]discover.Listener, error) { calls.Add(1); return fs.scan(c) }, newFakePorts(), tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "exit 0", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	calls.Store(0)
	if all := r.StatusAllWith(nil, errors.New("scan gagal")); all["p"].State != StateExited || calls.Load() != 0 {
		t.Fatalf("exited tak bergantung pada galat pindai: all=%+v calls=%d", all, calls.Load())
	}
}

// Putaran 13, G2: StatusAllWith memakai snapshot pemanggil dan tidak memindai sendiri.
func TestStatusAllWithDoesNotScan(t *testing.T) {
	var calls atomic.Int32
	r, _, _ := newTest(t, 4)
	r.scan = func(context.Context) ([]discover.Listener, error) { calls.Add(1); return nil, nil }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	calls.Store(0)
	pid := r.Status(ctx(), "p").PID
	calls.Store(0)
	all := r.StatusAllWith([]discover.Listener{{Port: tMin + 3, Addr: "127.0.0.1", PID: pid}}, nil)
	if calls.Load() != 0 {
		t.Fatalf("StatusAllWith tidak boleh memindai: %d", calls.Load())
	}
	if all["p"].State != StateRunning || all["p"].Port != tMin+3 {
		t.Fatalf("status dari snapshot: %+v", all["p"])
	}
	// Galat pindai dari pemanggil -> starting + catatan.
	if all := r.StatusAllWith(nil, errors.New("scan gagal")); all["p"].State != StateStarting || all["p"].Note == "" {
		t.Fatalf("galat pindai: %+v", all["p"])
	}
}

// Putaran 17, Q2: CommandID tanpa pindai port.
func TestCommandIDNeedsNoScan(t *testing.T) {
	var calls atomic.Int32
	r, _, _ := newTest(t, 4)
	r.scan = func(context.Context) ([]discover.Listener, error) { calls.Add(1); return nil, nil }
	if got := r.CommandID("tak-ada"); got != "" {
		t.Fatalf("project tak dikenal: %q", got)
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", "custom:7"); err != nil {
		t.Fatal(err)
	}
	calls.Store(0)
	if got := r.CommandID("p"); got != "custom:7" || calls.Load() != 0 {
		t.Fatalf("CommandID=%q scan=%d", got, calls.Load())
	}
}
