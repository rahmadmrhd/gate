package runner

import (
	"errors"
	"sync"
	"syscall"
	"testing"
	"time"

	"devgate/internal/discover"
)

// Putaran perbaikan 2, butir 1: app mengabaikan env PORT dan listen di port lain -> port itu dicatat,
// bertahan setelah stop, dan PortsOf mengembalikan port tetap + port listen terakhir.
func TestPortsOfIncludesLastListenPortAfterStop(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	other := tMin + 77
	fs.set(discover.Listener{Port: other, Addr: "127.0.0.1", PID: pid})
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != other {
		t.Fatalf("got %+v", st)
	}
	if got, ok, _ := fp.LastListenPort(ctx(), "p"); !ok || got != other {
		t.Fatalf("port listen tidak dicatat: %d %v", got, ok)
	}
	if err := r.Stop(ctx(), "p"); err != nil {
		t.Fatal(err)
	}
	ps := r.PortsOf(ctx(), "p")
	if len(ps) != 2 || ps[0] != fixed || ps[1] != other {
		t.Fatalf("PortsOf=%v, mau [%d %d]", ps, fixed, other)
	}
}

// Listener di port tetap sendiri tidak dicatat (tidak menimpa port listen lama), dan tanpa duplikat.
func TestPortsOfNoDuplicateWhenListenEqualsFixed(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	fs.set(discover.Listener{Port: fixed, Addr: "127.0.0.1", PID: pid})
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != fixed {
		t.Fatalf("got %+v", st)
	}
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 1 || ps[0] != fixed {
		t.Fatalf("PortsOf=%v", ps)
	}
	// Sudah pernah di port lain: tetap tercatat walau kini kembali ke port tetap.
	fp.SetLastListenPort(ctx(), "p", fixed+5)
	if ps := r.PortsOf(ctx(), "p"); len(ps) != 2 || ps[1] != fixed+5 {
		t.Fatalf("PortsOf=%v", ps)
	}
}

// Butir 2: pgid dinolkan segera setelah grup kosong, tanpa menunggu ada yang memanggil Status/Stop.
func TestPgidZeroedWithoutAnyoneAsking(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "exit 0", ""); err != nil {
		t.Fatal(err)
	}
	p := r.lookup("p")
	waitFor(t, "pgid dinolkan oleh goroutine Wait", func() bool { return p.pgid.Load() == 0 })
}

// Butir 2: bila anggota grup yatim masih hidup saat induk selesai, pemantau menolkan pgid begitu grup kosong
// (tanpa ada pemanggil Status/Stop), lalu goroutine pemantau berhenti.
func TestOrphanMonitorZeroesPgidWhenGroupEmpties(t *testing.T) {
	old := orphanPoll
	orphanPoll = 20 * time.Millisecond
	defer func() { orphanPoll = old }()

	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `sleep 0.6 & exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	p := waitParentDone(t, r, "p")
	if p.pgid.Load() == 0 {
		t.Fatal("anak masih hidup: pgid belum boleh nol")
	}
	waitFor(t, "pgid nol setelah anak mati", func() bool { return p.pgid.Load() == 0 })
	select {
	case <-p.gone:
	case <-time.After(time.Second):
		t.Fatal("p.gone harus tertutup")
	}
}

// Butir 4: proses yang lepas grup (setsid) tapi masih memegang stdout tidak membuat tiap poll menunggu.
func TestStatusDoesNotWaitRepeatedlyForDetachedLogHolder(t *testing.T) {
	r, _, _ := newTest(t, 4)
	// setsid -> sleep keluar dari grup tetapi mewarisi stdout; induk selesai dan grup kosong.
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `setsid sleep 30 & echo child=$!; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	defer syscall.Kill(child, syscall.SIGKILL)

	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	start := time.Now()
	for i := 0; i < 5; i++ {
		if st := r.Status(ctx(), "p"); st.State != StateExited {
			t.Fatalf("got %+v", st)
		}
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("5 poll exited memakan %v: tidak boleh menunggu log lagi", d)
	}
}

// Butir 5: sesudah StopAll, Start dan Restart ditolak (ErrClosed); tidak ada proses baru lahir saat shutdown.
func TestStartRejectedAfterStopAll(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	r.StopAll()
	if err := r.Start(ctx(), "q", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start sesudah StopAll: %v", err)
	}
	if err := r.Restart(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); !errors.Is(err, ErrClosed) {
		t.Fatalf("Restart sesudah StopAll: %v", err)
	}
	if st := r.Status(ctx(), "p"); st.State != StateStopped {
		t.Fatalf("p harus stopped: %+v", st)
	}
}

// Butir 5: Restart yang sedang berjalan saat StopAll tidak meninggalkan proses baru.
func TestRestartRacingStopAllLeavesNothingRunning(t *testing.T) {
	for i := 0; i < 10; i++ {
		r, _, _ := newTest(t, 4)
		dir := t.TempDir()
		if err := r.Start(ctx(), "p", dir, nil, "sleep 30", ""); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = r.Restart(ctx(), "p", dir, nil, "sleep 30", "") }()
		go func() { defer wg.Done(); r.StopAll() }()
		wg.Wait()
		// Pada titik ini tidak boleh ada proc hidup yang tersisa (Start sesudah closed ditolak).
		for name, p := range r.snapshot() {
			if !p.finished() {
				t.Fatalf("iterasi %d: %s masih hidup sesudah StopAll", i, name)
			}
		}
	}
}
