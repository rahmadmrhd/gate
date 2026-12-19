package runner

import (
	"fmt"
	"os"
	"syscall"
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

// Putaran 5 A1: 9 port sah listen sekaligus (riwayat maksimum 8): port yang ditampilkan dicatat paling akhir
// sehingga tetap ada, dan port tetap tetap ada di PortsOf.
func TestNineListenersKeepShownAndFixedPort(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid, fixed := r.Status(ctx(), "p").PID, fp.get("p")
	var ls []discover.Listener
	for i := 0; i < 9; i++ {
		ls = append(ls, discover.Listener{Port: tMin + 70 + i, Addr: "127.0.0.1", PID: pid})
	}
	fs.set(ls...)
	st := r.Status(ctx(), "p")
	shown := tMin + 70
	if st.State != StateRunning || st.Port != shown {
		t.Fatalf("got %+v", st)
	}
	ps := r.PortsOf(ctx(), "p")
	has := func(p int) bool {
		for _, v := range ps {
			if v == p {
				return true
			}
		}
		return false
	}
	if !has(shown) || !has(fixed) {
		t.Fatalf("PortsOf=%v harus memuat port tampil %d dan port tetap %d", ps, shown, fixed)
	}
	if ps[0] != fixed || ps[1] != shown {
		t.Fatalf("urutan: port tetap, lalu port tampil (terbaru): %v", ps)
	}
}

// Putaran 5 A2: port utama terus listen sementara 8+ port lain datang-pergi dalam < 5 menit: port utama
// tidak tergeser dari riwayat (SEMUA port yang masih listen dicatat ulang saat ada port baru).
func TestMainPortSurvivesChurnOfOtherPorts(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	main := tMin + 80
	lo := func(port int) discover.Listener { return discover.Listener{Port: port, Addr: "127.0.0.1", PID: pid} }
	for i := 1; i <= 10; i++ {
		clock = clock.Add(10 * time.Second) // seluruh churn < 5 menit
		fs.set(lo(main), lo(main+i))
		r.Status(ctx(), "p")
	}
	found := false
	for _, v := range fp.listen["p"] {
		found = found || v == main
	}
	if !found {
		t.Fatalf("port utama tergeser dari riwayat: %v", fp.listen["p"])
	}
}

// Putaran 5 C: gagal menulis DB menunda percobaan ulang 30 detik (tidak menulis tiap poll); setelah jeda dan DB
// pulih, port tercatat.
func TestListenWriteFailureBacksOff(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	other := tMin + 90
	fs.set(discover.Listener{Port: other, Addr: "127.0.0.1", PID: pid})
	fp.mu.Lock()
	fp.listenErr = fmt.Errorf("db macet")
	fp.mu.Unlock()
	for i := 0; i < 5; i++ {
		r.Status(ctx(), "p")
	}
	fp.mu.Lock()
	calls := fp.addCalls
	fp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("5 poll dalam jeda coba-ulang harus menulis sekali, dapat %d", calls)
	}
	fp.mu.Lock()
	fp.listenErr = nil
	fp.mu.Unlock()
	clock = clock.Add(listenRetry + time.Second)
	r.Status(ctx(), "p")
	if got := fmt.Sprint(fp.listen["p"]); got != fmt.Sprint([]int{other}) {
		t.Fatalf("setelah jeda dan DB pulih port harus tercatat: %s", got)
	}
}

// Putaran 5 B: sisa baris tanpa newline dari proses lama di-flush SEBELUM keluaran proses baru, sehingga
// tidak bercampur ("partialnew").
func TestRestartDoesNotMixPartialLineWithNewOutput(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `setsid sleep 30 & echo child=$!; printf partial; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	defer syscall.Kill(child, syscall.SIGKILL)
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "echo new; sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "baris baru", func() bool {
		_, ok := hasLine(r.Log("p"), func(s string) bool { return s == "new" || s == "partialnew" })
		return ok
	})
	if _, bad := hasLine(r.Log("p"), func(s string) bool { return s == "partialnew" }); bad {
		t.Fatalf("baris log bercampur: %v", r.Log("p"))
	}
	if _, ok := hasLine(r.Log("p"), func(s string) bool { return s == "partial" }); !ok {
		t.Fatalf("sisa baris lama harus di-flush sebagai baris sendiri: %v", r.Log("p"))
	}
}
