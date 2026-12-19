package runner

import (
	"fmt"
	"os"
	"testing"
	"time"

	"devgate/internal/discover"
)

// I-1: app listen di port tetap DAN di port kedua: port kedua tetap dicatat (state tetap running di port tetap).
func TestSecondListenPortRecordedAlongsideFixed(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	other := tMin + 60
	lo := func(port int) discover.Listener { return discover.Listener{Port: port, Addr: "127.0.0.1", PID: pid} }
	fs.set(lo(fixed), lo(other))
	if st := r.Status(ctx(), "p"); st.State != StateRunning || st.Port != fixed {
		t.Fatalf("harus running di port tetap: %+v", st)
	}
	if ps := r.PortsOf(ctx(), "p"); fmt.Sprint(ps) != fmt.Sprint([]int{fixed, other}) {
		t.Fatalf("PortsOf=%v, mau [%d %d]", ps, fixed, other)
	}
}

// M-1: port yang masih listen dicatat ulang tiap listenRefresh (menjaga "seen" tetap baru), tidak tiap poll.
func TestListenPortRefreshedWhileStillListening(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	a, b := tMin+61, tMin+62
	fs.set(discover.Listener{Port: a, Addr: "127.0.0.1", PID: pid})
	r.Status(ctx(), "p")
	if got := fmt.Sprint(fp.listen["p"]); got != fmt.Sprint([]int{a}) {
		t.Fatalf("awal: %s", got)
	}
	fp.AddListenPort(ctx(), "p", b) // port lain mendorong a ke bawah: [b a]
	r.Status(ctx(), "p")            // belum waktunya mencatat ulang
	if got := fmt.Sprint(fp.listen["p"]); got != fmt.Sprint([]int{b, a}) {
		t.Fatalf("tidak boleh menulis tiap poll: %s", got)
	}
	clock = clock.Add(listenRefresh + time.Second)
	r.Status(ctx(), "p") // a masih listen: dicatat ulang sebagai yang terbaru
	if got := fmt.Sprint(fp.listen["p"]); got != fmt.Sprint([]int{a, b}) {
		t.Fatalf("port yang masih listen harus diperbarui: %s", got)
	}
}

// M-2: Stop pada project exited idempoten (tanpa galat) dan menjadikannya stopped.
func TestStopOnExitedIsIdempotent(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "exit 0", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	for i := 0; i < 2; i++ {
		if err := r.Stop(ctx(), "p"); err != nil {
			t.Fatalf("Stop #%d pada exited: %v", i+1, err)
		}
		if st := r.Status(ctx(), "p"); st.State != StateStopped {
			t.Fatalf("setelah Stop #%d: %+v", i+1, st)
		}
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("tanpa /proc/self/fd")
	}
	return len(es)
}

// M-3: ujung baca pipa log dilepas saat semua penulis selesai (EOF), tanpa menunggu Stop: FD tidak naik
// per project exited.
func TestLogPipeClosedAtEOF(t *testing.T) {
	r, _, _ := newTest(t, 30)
	before := openFDs(t)
	const n = 20
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("p%d", i)
		if err := r.Start(ctx(), name, t.TempDir(), nil, "echo hai", ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		p := r.lookup(fmt.Sprintf("p%d", i))
		select {
		case <-p.logDone:
		case <-time.After(5 * time.Second):
			t.Fatalf("p%d: log tidak selesai", i)
		}
	}
	waitFor(t, "FD kembali", func() bool { return openFDs(t) <= before+3 })
}
