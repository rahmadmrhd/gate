package discover

import (
	"context"
	"errors"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(t *testing.T) []Listener {
	t.Helper()
	b, err := os.ReadFile("testdata/ss.txt")
	if err != nil {
		t.Fatal(err)
	}
	return ParseSS(string(b))
}

func TestParseSS(t *testing.T) {
	ls := fixture(t)
	if len(ls) != 9 {
		t.Fatalf("jumlah listener = %d, mau 9", len(ls))
	}
	want := []Listener{
		{Port: 5173, Addr: "0.0.0.0", PID: 2201, Cmd: "vite"},
		{Port: 3000, Addr: "127.0.0.1", PID: 1234, Cmd: "node"},
		{Port: 3000, Addr: "::1", PID: 1234, Cmd: "node"},
		{Port: 4321, Addr: "::1", PID: 3302, Cmd: "astro"},
		{Port: 22, Addr: "*"},
		{Port: 22, Addr: "0.0.0.0"},
		{Port: 5432, Addr: "127.0.0.1", PID: 900, Cmd: "postgres"},
		{Port: 53, Addr: "127.0.0.53"},
		{Port: 8080, Addr: "127.0.0.1", PID: 11, Cmd: "a"},
	}
	if !reflect.DeepEqual(ls, want) {
		t.Fatalf("hasil parse beda:\n got %+v\nwant %+v", ls, want)
	}
}

func TestParseSSIgnoresGarbage(t *testing.T) {
	if ls := ParseSS("\nLISTEN 0 1\nLISTEN 0 1 x y\nLISTEN 0 1 1.2.3.4:abc 0.0.0.0:*\n"); len(ls) != 0 {
		t.Fatalf("mau kosong, dapat %+v", ls)
	}
}

func TestEligibleOnlyLoopbackAllowedPorts(t *testing.T) {
	allowed := func(p int) bool { return p >= 3000 && p <= 9999 && p != 5432 }
	got := Eligible(fixture(t), allowed)
	var ports []int
	for _, l := range got {
		if l.Addr != "127.0.0.1" {
			t.Errorf("addr tak boleh lolos: %+v", l)
		}
		ports = append(ports, l.Port)
	}
	// 3000 (sekali saja walau ada IPv4+IPv6) dan 8080; 5173/4321 (non-loopback), 22, 5432, 53 tidak.
	if !reflect.DeepEqual(ports, []int{3000, 8080}) {
		t.Fatalf("ports = %v", ports)
	}
}

func TestEligibleOneEntryPerPort(t *testing.T) {
	ls := []Listener{{Port: 3000, Addr: "127.0.0.1", PID: 1}, {Port: 3000, Addr: "127.0.0.1", PID: 2}}
	if got := Eligible(ls, func(int) bool { return true }); len(got) != 1 || got[0].PID != 1 {
		t.Fatalf("got %+v", got)
	}
}

// Putaran 18, S2: dua soket 127.0.0.1 di satu port; yang pertama tanpa project, yang kedua berproject -> pilih yang
// berproject (Eligible dan Lookup), apa pun urutan keluaran `ss`.
func TestEligibleAndLookupPreferSocketWithProject(t *testing.T) {
	all := func(int) bool { return true }
	for name, ls := range map[string][]Listener{
		"kosong dulu": {{Port: 3060, Addr: "127.0.0.1", PID: 11}, {Port: 3060, Addr: "127.0.0.1", PID: 12, Project: "/x/nama"}},
		"nama dulu":   {{Port: 3060, Addr: "127.0.0.1", PID: 12, Project: "/x/nama"}, {Port: 3060, Addr: "127.0.0.1", PID: 11}},
		"tiga soket":  {{Port: 3060, Addr: "127.0.0.1", PID: 10}, {Port: 3061, Addr: "127.0.0.1", PID: 1}, {Port: 3060, Addr: "127.0.0.1", PID: 12, Project: "/x/nama"}, {Port: 3060, Addr: "127.0.0.1", PID: 13, Project: "/x/lain"}},
	} {
		got := Eligible(ls, all)
		n := 0
		for _, l := range got {
			if l.Port == 3060 {
				n++
				if l.Project != "/x/nama" {
					t.Errorf("%s: Eligible memilih %+v", name, l)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: harus satu entri per port, dapat %d", name, n)
		}
		if p, ok := lookupIn(ls, 3060); !ok || p != "/x/nama" {
			t.Errorf("%s: lookupIn = %q %v", name, p, ok)
		}
	}
	// Semua soket tanpa project: tetap tidak ok; non-loopback diabaikan.
	if _, ok := lookupIn([]Listener{{Port: 3060, Addr: "127.0.0.1"}, {Port: 3060, Addr: "0.0.0.0", Project: "/x/y"}}, 3060); ok {
		t.Error("tanpa soket loopback berproject, Lookup harus gagal")
	}
}

func TestDisplayName(t *testing.T) {
	cases := map[string]string{
		"/home/dev/projects/app": "app",
		"/srv/x/":                "x",
		"":                       "(tanpa nama)",
	}
	for in, want := range cases {
		if got := DisplayName(in); got != want {
			t.Errorf("DisplayName(%q) = %q, mau %q", in, got, want)
		}
	}
}

// waitersOf membaca jumlah pemanggil yang sudah ikut pemindaian (yang berjalan maupun yang menunggu giliran).
func waitersOf() int {
	flightMu.Lock()
	defer flightMu.Unlock()
	n := 0
	if running != nil {
		n += running.waiters
	}
	if pending != nil {
		n += pending.waiters
	}
	return n
}

// waitIdle menunggu tidak ada pemindaian berjalan/menunggu. Pemindaian `pending` yang semua pemanggilnya sudah
// menyerah tetap berjalan; tanpa menunggu, ia bocor ke tes berikutnya dan memakai scanOnce palsu tes itu.
func waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		flightMu.Lock()
		idle := running == nil && pending == nil
		flightMu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("pemindaian tidak kunjung selesai")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestScanCoalescesConcurrentCalls(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	old := scanOnce
	scanOnce = func(context.Context) ([]Listener, error) {
		calls.Add(1)
		<-release
		return []Listener{{Port: 3000, Addr: "127.0.0.1"}}, nil
	}
	defer func() { scanOnce = old }()
	defer waitIdle(t)

	const n = 20
	var wg sync.WaitGroup
	results := make([][]Listener, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ls, err := Scan(context.Background())
			if err != nil {
				t.Error(err)
			}
			results[i] = ls
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for waitersOf() < n {
		if time.Now().After(deadline) {
			t.Fatalf("hanya %d pemanggil yang ikut", waitersOf())
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	// Satu pemanggil pertama memulai pemindaian; 19 lainnya datang saat itu berjalan dan berbagi
	// SATU pemindaian berikutnya (bukan hasil pemindaian yang sudah berjalan): total 2, bukan 20.
	if c := calls.Load(); c != 2 {
		t.Fatalf("ss dijalankan %d kali, mau 2", c)
	}
	for i, r := range results {
		if len(r) != 1 || r[0].Port != 3000 {
			t.Fatalf("hasil %d: %+v", i, r)
		}
	}
	// Tanpa cache: panggilan berikutnya memindai lagi.
	waitIdle(t)
	scanOnce = func(context.Context) ([]Listener, error) {
		calls.Add(1)
		return nil, nil
	}
	if _, err := Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := calls.Load(); c != 3 {
		t.Fatalf("panggilan baru harus memindai segar, calls=%d", c)
	}
}

func TestScanSharesError(t *testing.T) {
	old := scanOnce
	boom := errors.New("boom")
	scanOnce = func(context.Context) ([]Listener, error) { return nil, boom }
	defer func() { scanOnce = old }()
	defer waitIdle(t)
	if _, err := Scan(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}

func TestScanCallerCancelDoesNotAffectOthers(t *testing.T) {
	release := make(chan struct{})
	old := scanOnce
	scanOnce = func(context.Context) ([]Listener, error) {
		<-release
		return []Listener{{Port: 1}}, nil
	}
	defer func() { scanOnce = old }()
	defer waitIdle(t)

	cctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { _, err := Scan(cctx); canceled <- err }()
	other := make(chan error, 1)
	go func() { _, err := Scan(context.Background()); other <- err }()
	for waitersOf() < 2 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("pemanggil batal harus context.Canceled, dapat %v", err)
	}
	close(release)
	if err := <-other; err != nil {
		t.Fatalf("pemanggil lain harus tetap sukses: %v", err)
	}
}

// Pemanggil yang datang saat pemindaian berjalan tidak boleh menerima hasil pemindaian itu (bisa basi):
// ia harus memperoleh pemindaian yang dimulai setelah panggilannya.
func TestScanNeverReturnsResultStartedBeforeCall(t *testing.T) {
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	old := scanOnce
	scanOnce = func(context.Context) ([]Listener, error) {
		n := int(calls.Add(1))
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		return []Listener{{Port: n}}, nil // Port = nomor pemindaian
	}
	defer func() { scanOnce = old }()
	defer waitIdle(t)

	first := make(chan []Listener, 1)
	go func() { ls, _ := Scan(context.Background()); first <- ls }()
	<-firstStarted
	late := make(chan []Listener, 1)
	go func() { ls, _ := Scan(context.Background()); late <- ls }()
	for waitersOf() < 2 {
		time.Sleep(time.Millisecond)
	}
	close(releaseFirst)
	if ls := <-first; len(ls) != 1 || ls[0].Port != 1 {
		t.Fatalf("pemanggil pertama: %+v", ls)
	}
	if ls := <-late; len(ls) != 1 || ls[0].Port != 2 {
		t.Fatalf("pemanggil susulan harus dapat pemindaian ke-2, dapat %+v", ls)
	}
}
