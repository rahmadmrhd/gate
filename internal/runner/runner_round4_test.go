package runner

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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

// Putaran 6 M1: port X tergeser dari riwayat (8 port lain) lalu kembali listen: dicatat ulang SEGERA
// (entri `noted` dibuang saat X tidak listen), tanpa menunggu listenRefresh.
func TestDisplacedPortRecordedAgainWhenItReturns(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	lo := func(port int) discover.Listener { return discover.Listener{Port: port, Addr: "127.0.0.1", PID: pid} }
	x := tMin + 40
	fs.set(lo(x))
	r.Status(ctx(), "p")
	fs.set() // tidak ada yang listen: jalur ports kosong ikut membersihkan entri
	r.Status(ctx(), "p")
	for i := 1; i <= 8; i++ {
		clock = clock.Add(time.Second)
		fs.set(lo(tMin + 41 + i))
		r.Status(ctx(), "p")
	}
	for _, v := range fp.listen["p"] {
		if v == x {
			t.Fatalf("setup: X seharusnya sudah tergeser: %v", fp.listen["p"])
		}
	}
	clock = clock.Add(time.Second) // jauh di bawah listenRefresh
	fs.set(lo(x))
	r.Status(ctx(), "p")
	if ps := r.PortsOf(ctx(), "p"); len(ps) < 2 || ps[1] != x {
		t.Fatalf("X harus dicatat ulang segera dan jadi yang terbaru: %v", ps)
	}
}

// Putaran 6 M2 (diperbaiki di putaran 7): proses baru lahir SESUDAH penguras lama dilepas. Dicek tanpa sleep
// tipis: begitu marker (PID proses baru) terlihat, penguras lama HARUS sudah selesai (logDone tertutup);
// dengan closeLog sesudah cmd.Start (urutan lama) marker muncul puluhan ms sebelum penguras lama dilepas.
func TestRestartSpawnsNewProcessAfterOldLogReleased(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `setsid sleep 30 & echo child=$!; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	defer syscall.Kill(child, syscall.SIGKILL)
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })
	old := r.lookup("p")

	marker := filepath.Join(t.TempDir(), "marker")
	done := make(chan error, 1)
	go func() {
		// Tulis atomik (echo ke berkas lain lalu mv) supaya isi marker tidak pernah terbaca setengah.
		done <- r.Start(ctx(), "p", t.TempDir(), nil, "echo $$ > "+marker+".tmp; mv "+marker+".tmp "+marker+"; sleep 30", "")
	}()
	var pid []byte
	waitFor(t, "isi marker", func() bool {
		b, err := os.ReadFile(marker)
		pid = bytes.TrimSpace(b)
		return err == nil && len(pid) > 0
	})
	select {
	case <-old.logDone:
	default:
		t.Fatal("proses baru sudah lahir sebelum penguras lama dilepas")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	st := r.Status(ctx(), "p")
	if fmt.Sprint(st.PID) != string(pid) || st.State == StateExited || st.State == StateStopped {
		t.Fatalf("proses terdaftar harus proses yang hidup: status=%+v marker=%q", st, pid)
	}
}

// Putaran 7: Start yang pasti gagal (binary tak ada, folder hilang) TIDAK boleh memutus penulis lepas proses
// lama: pipa log lama tetap terbuka dan lognya tetap mengalir.
func TestFailedStartKeepsDetachedWriterAlive(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil,
		`setsid sh -c 'while true; do echo tick; sleep 0.05; done' & echo child=$!; exit 0`, ""); err != nil {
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
	for name, start := range map[string]func() error{
		"path absolut tak ada":     func() error { return r.Start(ctx(), "p", t.TempDir(), []string{"/tidak/ada/binary-ini"}, "", "") },
		"nama tanpa slash tak ada": func() error { return r.Start(ctx(), "p", t.TempDir(), []string{"perintah-tidak-ada-xyz"}, "", "") },
		"path relatif tak ada":     func() error { return r.Start(ctx(), "p", t.TempDir(), []string{"bin/tidak-ada"}, "", "") },
		"folder hilang":            func() error { return r.Start(ctx(), "p", "/tidak/ada/folder-ini", nil, "echo x", "") },
		"dir berupa berkas": func() error {
			f := filepath.Join(t.TempDir(), "berkas")
			os.WriteFile(f, nil, 0o644)
			return r.Start(ctx(), "p", f, nil, "echo x", "")
		},
	} {
		if err := start(); err == nil {
			t.Fatalf("%s: Start harus gagal", name)
		}
		before := ticks()
		waitFor(t, name+": log penulis lepas masih mengalir", func() bool { return ticks() > before })
		if !alive(child) {
			t.Fatalf("%s: penulis lepas mati karena Start yang gagal", name)
		}
	}
}

// Putaran 7: DB macet + port keluar-masuk -> paling banyak satu percobaan tulis per listenRetry (jeda tidak
// ikut terhapus oleh prune entri port yang tidak listen).
func TestListenRetryNotResetByPortFlapping(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	other := tMin + 95
	fp.mu.Lock()
	fp.listenErr = fmt.Errorf("db macet")
	fp.mu.Unlock()
	for i := 0; i < 5; i++ {
		fs.set(discover.Listener{Port: other, Addr: "127.0.0.1", PID: pid})
		r.Status(ctx(), "p")
		fs.set() // port keluar: prune entri
		r.Status(ctx(), "p")
		clock = clock.Add(time.Second)
	}
	fp.mu.Lock()
	calls := fp.addCalls
	fp.listenErr = nil
	fp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("5 detik flapping dengan DB macet: %d percobaan tulis, mau 1", calls)
	}
	clock = clock.Add(listenRetry)
	fs.set(discover.Listener{Port: other, Addr: "127.0.0.1", PID: pid})
	r.Status(ctx(), "p")
	if got := fmt.Sprint(fp.listen["p"]); got != fmt.Sprint([]int{other}) {
		t.Fatalf("setelah jeda dan DB pulih port harus tercatat: %s", got)
	}
}

// Putaran 6 M3: Stop menutup penguras SEBELUM menghapus entri, sehingga Start 60 ms sesudah Stop mulai
// (penguras lama masih ditunggu) tidak menghasilkan baris tercampur.
func TestStartRightAfterStopDoesNotMixLog(t *testing.T) {
	r, _, _ := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, `setsid sleep 30 & echo child=$!; printf partial; exit 0`, ""); err != nil {
		t.Fatal(err)
	}
	child := childPID(t, r, "p")
	defer syscall.Kill(child, syscall.SIGKILL)
	waitFor(t, "exited", func() bool { return r.Status(ctx(), "p").State == StateExited })

	stopped := make(chan struct{})
	go func() { _ = r.Stop(ctx(), "p"); close(stopped) }()
	time.Sleep(60 * time.Millisecond)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "echo new; sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	<-stopped
	waitFor(t, "baris baru", func() bool {
		_, ok := hasLine(r.Log("p"), func(s string) bool { return s == "new" || s == "partialnew" })
		return ok
	})
	if _, bad := hasLine(r.Log("p"), func(s string) bool { return s == "partialnew" }); bad {
		t.Fatalf("baris log bercampur: %v", r.Log("p"))
	}
}

// Putaran 8 (M6): path relatif berslash yang ADA dan executable di folder project tetap bisa dijalankan
// (mis. `bin/rails server` di project Rails): pemeriksaan sebelum closeLog tidak boleh menolaknya.
func TestStartRelativeSlashBinaryInProjectDirWorks(t *testing.T) {
	r, _, _ := newTest(t, 4)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "x"), []byte("#!/bin/sh\necho jalan-dari-bin; sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx(), "p", dir, []string{"bin/x", "server"}, "", ""); err != nil {
		t.Fatalf("bin/x di folder project harus jalan: %v", err)
	}
	waitFor(t, "log dari bin/x", func() bool {
		_, ok := hasLine(r.Log("p"), func(s string) bool { return s == "jalan-dari-bin" })
		return ok
	})
}

// Putaran 8 (M5): dua poll bersamaan saat DB macet menghasilkan SATU percobaan tulis: jeda dipasang sebelum
// penulisan, jadi poll yang datang selagi penulisan pertama berjalan tidak ikut mencoba.
func TestConcurrentPollsDuringDBFailureWriteOnce(t *testing.T) {
	r, fs, fp := newTest(t, 4)
	if err := r.Start(ctx(), "p", t.TempDir(), nil, "sleep 30", ""); err != nil {
		t.Fatal(err)
	}
	pid := r.Status(ctx(), "p").PID
	fs.set(discover.Listener{Port: tMin + 96, Addr: "127.0.0.1", PID: pid})

	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	fp.mu.Lock()
	fp.listenErr = fmt.Errorf("db macet")
	fp.addHook = func() {
		entered <- struct{}{}
		select { // batas waktu: bila jeda tidak terpasang, poll kedua tidak membuat tes menggantung
		case <-release:
		case <-time.After(2 * time.Second):
		}
	}
	fp.mu.Unlock()

	first := make(chan struct{})
	go func() { r.Status(ctx(), "p"); close(first) }()
	<-entered            // penulisan pertama sedang berjalan (tertahan)
	r.Status(ctx(), "p") // poll kedua bersamaan: harus lewat tanpa menulis
	close(release)
	<-first
	fp.mu.Lock()
	calls := fp.addCalls
	fp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("dua poll bersamaan saat DB macet: %d percobaan tulis, mau 1", calls)
	}
	select {
	case <-entered:
		t.Fatal("ada percobaan tulis kedua")
	default:
	}
}
