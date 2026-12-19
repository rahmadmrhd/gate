package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"devgate/internal/discover"
	"devgate/internal/store"
)

const (
	tMin = 43000
	tMax = 43100
)

type fakePorts struct {
	mu        sync.Mutex
	m         map[string]int
	listen    map[string][]int // port listen, paling baru dulu
	listenErr error            // bila diisi, ListenPorts dan AddListenPort gagal dengan galat ini
	addCalls  int              // jumlah panggilan AddListenPort (termasuk yang gagal)
	addHook   func()           // bila diisi, dipanggil di awal AddListenPort (di luar kunci); tes memakainya untuk menahan penulisan
}

func newFakePorts() *fakePorts { return &fakePorts{m: map[string]int{}, listen: map[string][]int{}} }

func (f *fakePorts) ListenPorts(_ context.Context, p string) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listenErr != nil {
		return nil, f.listenErr
	}
	return append([]int(nil), f.listen[p]...), nil
}

func (f *fakePorts) AddListenPort(_ context.Context, p string, port int) error {
	if f.addHook != nil {
		f.addHook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addCalls++
	if f.listenErr != nil {
		return f.listenErr
	}
	out := []int{port}
	for _, v := range f.listen[p] {
		if v != port {
			out = append(out, v)
		}
	}
	if len(out) > 8 {
		out = out[:8]
	}
	f.listen[p] = out
	return nil
}

func (f *fakePorts) PortFor(_ context.Context, p string) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[p]
	return v, ok, nil
}

func (f *fakePorts) SetPort(_ context.Context, p string, port int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for other, v := range f.m {
		if other != p && v == port {
			return fmt.Errorf("port %d dipakai %s: %w", port, other, store.ErrPortTaken)
		}
	}
	f.m[p] = port
	return nil
}

func (f *fakePorts) get(p string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[p]
}

type fakeScan struct {
	mu sync.Mutex
	ls []discover.Listener
}

func (f *fakeScan) set(ls ...discover.Listener) {
	f.mu.Lock()
	f.ls = ls
	f.mu.Unlock()
}

func (f *fakeScan) scan(context.Context) ([]discover.Listener, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]discover.Listener(nil), f.ls...), nil
}

func newTest(t *testing.T, max int) (*Runner, *fakeScan, *fakePorts) {
	t.Helper()
	fs, fp := &fakeScan{}, newFakePorts()
	r := New(max, fs.scan, fp, tMin, tMax, nil)
	t.Cleanup(r.StopAll)
	return r, fs, fp
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout menunggu: %s", what)
}

func hasLine(lines []string, pred func(string) bool) (string, bool) {
	for _, l := range lines {
		if pred(l) {
			return l, true
		}
	}
	return "", false
}

// alive: proses ada dan bukan zombie.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || !strings.HasPrefix(strings.TrimSpace(s[i+1:]), "Z")
}

func ctx() context.Context { return context.Background() }

func TestStartRunsInProjectDirWithEnv(t *testing.T) {
	r, _, fp := newTest(t, 4)
	dir := t.TempDir()
	if err := r.Start(ctx(), "p", dir, nil, `echo "$PWD $PORT $HOST"; sleep 30`, ""); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	want := fmt.Sprintf("%s %d 127.0.0.1", real, fp.get("p"))
	waitFor(t, "log env", func() bool { return len(r.Log("p")) > 0 })
	if got := r.Log("p")[0]; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if p := fp.get("p"); p < tMin || p > tMax {
		t.Fatalf("port %d di luar rentang", p)
	}
}

func TestStartArgvRunsWithoutShell(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), []string{"echo", "a;b $HOME"}, "", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "log argv", func() bool { return len(r.Log("p")) > 0 })
	if got := r.Log("p")[0]; got != "a;b $HOME" {
		t.Fatalf("argv ditafsir shell: %q", got)
	}
}

func TestStopKillsWholeProcessGroup(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 300 & echo child=$!; wait`, ""); err != nil {
		t.Fatal(err)
	}
	var child int
	waitFor(t, "pid anak", func() bool {
		l, ok := hasLine(r.Log("p"), func(s string) bool { return strings.HasPrefix(s, "child=") })
		if ok {
			child, _ = strconv.Atoi(strings.TrimPrefix(l, "child="))
		}
		return ok
	})
	if !alive(child) {
		t.Fatal("anak harus hidup sebelum Stop")
	}
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	if alive(child) {
		t.Fatal("anak masih hidup setelah Stop")
	}
	if st := r.Status(ctx(), "p"); st.State != StateStopped {
		t.Fatalf("state %s", st.State)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	r, _, _ := newTest(t, 4)
	r.stopGrace = 300 * time.Millisecond
	// Mengabaikan SIGTERM (dan anaknya mewarisi): hanya SIGKILL yang bisa mematikan.
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `trap '' TERM; echo ready; while :; do sleep 1; done`, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ready", func() bool { return len(r.Log("p")) > 0 })
	pid := r.Status(ctx(), "p").PID
	start := time.Now()
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("Stop terlalu lama")
	}
	if alive(pid) {
		t.Fatal("proses masih hidup")
	}
}

func TestStartRejectsWhenMaxReached(t *testing.T) {
	r, _, _ := newTest(t, 2)
	for _, n := range []string{"a", "b"} {
		if err := r.Start(ctx(), n, t.TempDir(), nil, "sleep 30", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Start(ctx(), "c", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrMaxReached) {
		t.Fatalf("want ErrMaxReached, got %v", err)
	}
	if st := r.Status(ctx(), "c"); st.State != StateStopped {
		t.Fatalf("c harus stopped, %s", st.State)
	}
	if err := r.Stop(ctx(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(), "c", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatalf("slot kosong harus bisa dipakai: %v", err)
	}
}

func TestStartTwiceRejected(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("want ErrAlreadyRunning, got %v", err)
	}
}

func TestStatusBlockedWhenListenerOn0000(t *testing.T) {
	for _, addr := range []string{"0.0.0.0", "::1", "*"} {
		t.Run(addr, func(t *testing.T) {
			r, fs, _ := newTest(t, 4)
			if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
				t.Fatal(err)
			}
			pid := r.Status(ctx(), "p").PID
			fs.set(discover.Listener{Port: 5555, Addr: addr, PID: pid})
			st := r.Status(ctx(), "p")
			if st.State != StateBlocked || st.Port != 5555 {
				t.Fatalf("got %+v", st)
			}
		})
	}
}

func TestStatusRunningWhenLoopbackListenerInGroup(t *testing.T) {
	r, fs, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx(), "p")
	if st.State != StateStarting {
		t.Fatalf("awal harus starting, %s", st.State)
	}
	// Listener milik proses lain (di luar grup) tidak dihitung.
	fs.set(discover.Listener{Port: tMin + 50, Addr: "127.0.0.1", PID: os.Getpid()})
	if st := r.Status(ctx(), "p"); st.State != StateStarting {
		t.Fatalf("listener di luar grup harus diabaikan, %+v", st)
	}
	fs.set(discover.Listener{Port: tMin + 51, Addr: "127.0.0.1", PID: st.PID})
	st = r.Status(ctx(), "p")
	if st.State != StateRunning || st.Port != tMin+51 {
		t.Fatalf("got %+v", st)
	}
}

func TestLogKeepsLast1000Lines(t *testing.T) {
	r, _, _ := newTest(t, 4)
	script := `i=1; while [ $i -le 1500 ]; do echo line$i; i=$((i+1)); done`
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "selesai", func() bool { return r.Status(ctx(), "p").State == StateExited })
	lg := r.Log("p")
	if len(lg) != 1000 || lg[0] != "line501" || lg[999] != "line1500" {
		t.Fatalf("len=%d first=%q last=%q", len(lg), lg[0], lg[len(lg)-1])
	}
}

func TestExitedStatusKeepsError(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "echo boom; exit 3", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	st := r.Status(ctx(), "p")
	if !strings.Contains(st.ExitErr, "exit status 3") {
		t.Fatalf("ExitErr=%q", st.ExitErr)
	}
	if lg := r.Log("p"); len(lg) != 1 || lg[0] != "boom" {
		t.Fatalf("log=%v", lg)
	}
	// Setelah selesai, project boleh dijalankan lagi.
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "exit 0", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited 2", func() bool { return r.Status(ctx(), "p").State == StateExited })
	if e := r.Status(ctx(), "p").ExitErr; e != "" {
		t.Fatalf("exit 0 tidak boleh berisi galat: %q", e)
	}
}

func TestPortStickyAcrossRestart(t *testing.T) {
	r, _, fp := newTest(t, 4)
	script := `echo port=$PORT; sleep 30`
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	first := fp.get("p")
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	// Project lain mengambil port berikutnya, bukan port milik p.
	if err := r.Start(ctx(), "other", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	if fp.get("other") == first {
		t.Fatal("port tetap p direbut project lain")
	}
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	if fp.get("p") != first {
		t.Fatalf("port berubah %d -> %d", first, fp.get("p"))
	}
	waitFor(t, "log port", func() bool {
		_, ok := hasLine(r.Log("p"), func(s string) bool { return s == fmt.Sprintf("port=%d", first) })
		return ok
	})
}

func TestStartFailsWhenStickyPortTaken(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	fp.m["p"] = 43010
	fs.set(discover.Listener{Port: 43010, Addr: "127.0.0.1", PID: 1})
	err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", "")
	if !errors.Is(err, ErrPortInUse) {
		t.Fatalf("want ErrPortInUse, got %v", err)
	}
	if fp.get("p") != 43010 {
		t.Fatalf("port berpindah ke %d", fp.get("p"))
	}
	if st := r.Status(ctx(), "p"); st.State != StateStopped {
		t.Fatalf("tidak boleh ada proses: %+v", st)
	}
}

func TestPortAssignmentSkipsTakenAndBlocked(t *testing.T) {
	fs, fp := &fakeScan{}, newFakePorts()
	r := New(4, fs.scan, fp, tMin, tMax, func(p int) bool { return p == tMin+3 })
	t.Cleanup(r.StopAll)
	fp.m["other"] = tMin                                               // dipegang project lain
	fs.set(discover.Listener{Port: tMin + 1, Addr: "0.0.0.0", PID: 1}) // sedang listen
	// tMin+2 bebas, tMin+3 diblokir.
	if err := r.Start(ctx(), "a", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	if fp.get("a") != tMin+2 {
		t.Fatalf("a dapat %d", fp.get("a"))
	}
	if err := r.Start(ctx(), "b", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	if fp.get("b") != tMin+4 {
		t.Fatalf("b dapat %d (tMin+3 diblokir)", fp.get("b"))
	}
}

func TestRestartKeepsPort(t *testing.T) {
	r, _, fp := newTest(t, 4)
	script := `echo port=$PORT; sleep 30`
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	pid1 := r.Status(ctx(), "p").PID
	port := fp.get("p")
	waitFor(t, "baris pertama", func() bool { return len(r.Log("p")) == 1 })
	if err := r.Restart(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx(), "p")
	if st.PID == pid1 || fp.get("p") != port {
		t.Fatalf("pid %d->%d port %d->%d", pid1, st.PID, port, fp.get("p"))
	}
	if alive(pid1) {
		t.Fatal("proses lama masih hidup")
	}
	waitFor(t, "dua baris port", func() bool { return len(r.Log("p")) >= 2 })
	for _, l := range r.Log("p") {
		if l != fmt.Sprintf("port=%d", port) {
			t.Fatalf("log %q", l)
		}
	}
}

func TestSubscribeGetsHistoryThenLive(t *testing.T) {
	r, _, _ := newTest(t, 4)
	dir := t.TempDir()
	script := `echo one; echo two; while [ ! -f go ]; do sleep 0.05; done; echo three; sleep 30`
	if err := r.Start(ctx(), "p", dir, nil, script, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dua baris", func() bool { return len(r.Log("p")) == 2 })
	hist, live, cancel := r.Subscribe("p")
	defer cancel()
	if len(hist) != 2 || hist[0] != "one" || hist[1] != "two" {
		t.Fatalf("hist=%v", hist)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-live:
		if l != "three" {
			t.Fatalf("live=%q", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tidak ada baris live")
	}
}

func TestSubscribeCancelReleases(t *testing.T) {
	r, _, _ := newTest(t, 4)
	_, live, cancel := r.Subscribe("p")
	lb := r.logs["p"]
	if len(lb.subs) != 1 {
		t.Fatalf("subs=%d", len(lb.subs))
	}
	cancel()
	cancel() // idempoten
	if _, open := <-live; open {
		t.Fatal("channel harus tertutup")
	}
	if len(lb.subs) != 0 {
		t.Fatalf("langganan bocor: %d", len(lb.subs))
	}
	lb.Write([]byte("x\n")) // tidak boleh panic
}

func TestSlowSubscriberDoesNotBlock(t *testing.T) {
	b := newLogBuf()
	_, _, cancel := b.subscribe(true) // tidak pernah dibaca
	defer cancel()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5000; i++ {
			fmt.Fprintf(b, "baris %d\n", i)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("penulis terblokir oleh pelanggan lambat")
	}
}

func TestLogSplitsLinesAndFlushesPartial(t *testing.T) {
	b := newLogBuf()
	b.Write([]byte("a\r\nb"))
	b.Write([]byte("c\nd"))
	b.flush()
	h, _, _ := b.subscribe(false)
	if strings.Join(h, "|") != "a|bc|d" {
		t.Fatalf("h=%q", h)
	}
}

func TestStartingNoteAfter120s(t *testing.T) {
	r, fs, _ := newTest(t, 4)
	clock := time.Unix(1_700_000_000, 0)
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(119 * time.Second)
	if st := r.Status(ctx(), "p"); st.State != StateStarting || st.Note != "" {
		t.Fatalf("got %+v", st)
	}
	clock = clock.Add(2 * time.Second)
	st := r.Status(ctx(), "p")
	if st.State != StateStarting || st.Note != "belum listen setelah 120 detik" {
		t.Fatalf("got %+v", st)
	}
	if !alive(st.PID) {
		t.Fatal("proses tidak boleh dibunuh")
	}
	// Begitu listen, catatan hilang.
	fs.set(discover.Listener{Port: tMin + 52, Addr: "127.0.0.1", PID: st.PID})
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Note != "" {
		t.Fatalf("got %+v", st)
	}
}

func TestStopAllStopsEverything(t *testing.T) {
	r, _, _ := newTest(t, 4)
	var pids []int
	for _, n := range []string{"a", "b", "c"} {
		if err := r.Start(ctx(), n, t.TempDir(), nil, "sleep 300", ""); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, r.Status(ctx(), n).PID)
	}
	r.StopAll()
	for i, pid := range pids {
		if alive(pid) {
			t.Fatalf("pid %d (%d) hidup", pid, i)
		}
	}
}

func TestStartRejectsEmptyCommand(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "", ""); err == nil {
		t.Fatal("perintah kosong harus ditolak")
	}
}

func TestStartMissingBinaryFails(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), []string{"/tidak/ada/bin"}, "", ""); err == nil {
		t.Fatal("harus gagal")
	}
	if st := r.Status(ctx(), "p"); st.State != StateStopped {
		t.Fatalf("got %+v", st)
	}
}

// Putaran 19, T1: pemilik port ditentukan dari grup proses listener 127.0.0.1, bukan dari Status.Port.
func TestProjectOfPortUsesProcessGroupOfLoopbackListener(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "a", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(), "b", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pa, pb := r.Status(ctx(), "a").PID, r.Status(ctx(), "b").PID
	ls := []discover.Listener{
		{Port: 5173, Addr: "::1", PID: pa},                // a hanya di ::1 (blocked)
		{Port: 5173, Addr: "127.0.0.1", PID: pb},          // b di loopback port yang sama
		{Port: 3002, Addr: "127.0.0.1", PID: pa},          // port kedua a
		{Port: 7000, Addr: "127.0.0.1", PID: os.Getpid()}, // proses di luar runner
		{Port: 7001, Addr: "127.0.0.1", PID: 0},           // PID tak terbaca
	}
	for port, want := range map[int]string{5173: "b", 3002: "a", 7000: "", 7001: "", 9999: ""} {
		if got := r.ProjectOfPort(ls, port); got != want {
			t.Fatalf("port %d: got %q, mau %q", port, got, want)
		}
	}
	// Project yang sudah berhenti tidak lagi memiliki port.
	if err := r.Stop(ctx(), "b"); err != nil {
		t.Fatal(err)
	}
	if got := r.ProjectOfPort(ls, 5173); got != "" {
		t.Fatalf("project exited masih dianggap pemilik: %q", got)
	}
}
