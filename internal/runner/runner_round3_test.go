package runner

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"devgate/internal/discover"
)

// safeBuf: bytes.Buffer yang aman dipakai dari banyak goroutine (handler slog bisa dipanggil dari mana saja).
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLog mengganti slog bawaan selama tes.
func captureLog(t *testing.T) *safeBuf {
	t.Helper()
	buf := &safeBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// Putaran perbaikan 3, butir 2: beberapa port listen disimpan; PortsOf = port tetap, lalu port listen
// paling baru dulu, tanpa duplikat.
func TestPortsOfReturnsSeveralListenPorts(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	a, b := tMin+50, tMin+60
	// Dua listener loopback sah sekaligus: keduanya dicatat.
	fs.set(
		discover.Listener{Port: a, Addr: "127.0.0.1", PID: pid},
		discover.Listener{Port: b, Addr: "127.0.0.1", PID: pid},
	)
	if st := r.Status(ctx(), "p"); st.State != StateRunning {
		t.Fatalf("got %+v", st)
	}
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	ps := r.PortsOf(ctx(), "p")
	// Port yang ditampilkan (a, listener pertama) dicatat paling akhir, jadi paling baru (putaran 5, butir A).
	if len(ps) != 3 || ps[0] != fixed || !(ps[1] == a && ps[2] == b) {
		t.Fatalf("PortsOf=%v, mau [%d %d %d]", ps, fixed, a, b)
	}
	// Port listen yang sama dengan port tetap tidak menggandakan hasil.
	if err := fp.AddListenPort(ctx(), "p", fixed); err != nil {
		t.Fatal(err)
	}
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 3 {
		t.Fatalf("duplikat: %v", ps)
	}
}

// Port listen yang berganti antar proses (app pindah port) menambah daftar, bukan menimpa.
func TestListenPortsAccumulateAcrossRestarts(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	for i, port := range []int{tMin + 70, tMin + 71} {
		if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
			t.Fatal(err)
		}
		fs.set(discover.Listener{Port: port, Addr: "127.0.0.1", PID: r.Status(ctx(), "p").PID})
		if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != port {
			t.Fatalf("putaran %d: %+v", i, st)
		}
		if err := r.Stop(ctx(), "p"); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := fp.ListenPorts(ctx(), "p")
	if fmt.Sprint(got) != fmt.Sprint([]int{tMin + 71, tMin + 70}) {
		t.Fatalf("ListenPorts=%v", got)
	}
}

// Putaran perbaikan 3, butir 2: galat DB dicatat lewat slog.Warn (bukan ditelan); PortsOf tetap memberi
// bagian yang bisa dibaca, dan pencatatan yang gagal diulang pada poll berikutnya.
func TestPortStoreErrorsAreLogged(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	other := tMin + 80
	fs.set(discover.Listener{Port: other, Addr: "127.0.0.1", PID: pid})

	buf := captureLog(t)
	fp.listenErr = errors.New("disk penuh")
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != other {
		t.Fatalf("Status tetap harus jalan walau DB galat: %+v", st)
	}
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 1 || ps[0] != fixed {
		t.Fatalf("PortsOf=%v", ps)
	}
	out := buf.String()
	for _, want := range []string{"gagal mencatat port listen", "gagal membaca port listen project", "disk penuh"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log kurang %q:\n%s", want, out)
		}
	}
	// DB pulih: setelah jeda coba-ulang, poll berikutnya mencatat ulang (kegagalan tidak dianggap tercatat).
	fp.listenErr = nil
	clock = clock.Add(listenRetry + time.Second)
	r.Status(ctx(), "p")
	if got, _ := fp.ListenPorts(ctx(), "p"); len(got) != 1 || got[0] != other {
		t.Fatalf("tidak dicatat ulang: %v", got)
	}
}

// Putaran perbaikan 3, butir 6: proses yang lepas grup (setsid) tapi masih memegang stdout TIDAK boleh mati
// kena SIGPIPE hanya karena Status dipanggil sesudah project exited; lognya tetap dikuras.
func TestDetachedLogHolderSurvivesStatus(t *testing.T) {
	r, _, _ := newTest(t, 4)
	script := `setsid sh -c 'while :; do echo tick; sleep 0.1; done' & echo child=$!; exit 0`
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	defer syscall.Kill(child, syscall.SIGKILL)

	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	ticks := func() int {
		n := 0
		for _, l := range r.Log("p") {
			if l == "tick" {
				n++
			}
		}
		return n
	}
	before := ticks()
	for i := 0; i < 5; i++ { // beberapa poll Status, termasuk sesudah masa settle pertama
		r.Status(ctx(), "p")
		time.Sleep(150 * time.Millisecond)
	}
	if !alive(child) {
		t.Fatal("proses lepas mati: pipa log tidak boleh ditutup oleh Status")
	}
	waitFor(t, "log proses lepas terus dikuras", func() bool { return ticks() > before+2 })
}

// Putaran perbaikan 3, butir 6: pipa ditutup saat Stop dan saat Start ulang (ujung baca lama dilepas),
// dan goroutine penguras tidak bocor.
func TestDetachedLogDrainStopsOnStopAndRestart(t *testing.T) {
	r, _, _ := newTest(t, 4)
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()
	script := `setsid sh -c 'while :; do echo tick; sleep 0.05; done' & echo child=$!; exit 0`

	// Stop menutup ujung baca; penulis lepas berhenti (SIGPIPE) dan penguras selesai.
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	c1 := childPID(t, r, "p")
	defer syscall.Kill(c1, syscall.SIGKILL)
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	p1 := r.lookup("p")
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "penguras lama selesai setelah Stop", func() bool {
		select {
		case <-p1.logDone:
			return true
		default:
			return false
		}
	})
	waitFor(t, "proses lepas mati setelah ujung baca ditutup", func() bool { return !alive(c1) })

	// Start ulang tanpa Stop (proc lama sudah exited): ujung baca lama ikut dilepas.
	if err := r.Start(ctx(), "p", t.TempDir(), nil, script, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited #2", func() bool { return r.Status(ctx(), "p").State == StateExited })
	p2 := r.lookup("p")
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "penguras lama selesai setelah Start ulang", func() bool {
		select {
		case <-p2.logDone:
			return true
		default:
			return false
		}
	})
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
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
