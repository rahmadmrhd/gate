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

// waitersOf membaca jumlah pemanggil yang sudah ikut pemindaian yang sedang berjalan.
func waitersOf() int {
	flightMu.Lock()
	defer flightMu.Unlock()
	if current == nil {
		return 0
	}
	return current.waiters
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
	if c := calls.Load(); c != 1 {
		t.Fatalf("ss dijalankan %d kali, mau 1", c)
	}
	for i, r := range results {
		if len(r) != 1 || r[0].Port != 3000 {
			t.Fatalf("hasil %d: %+v", i, r)
		}
	}
	// Tanpa cache: panggilan berikutnya memindai lagi.
	scanOnce = func(context.Context) ([]Listener, error) {
		calls.Add(1)
		return nil, nil
	}
	if _, err := Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("panggilan baru harus memindai segar, calls=%d", c)
	}
}

func TestScanSharesError(t *testing.T) {
	old := scanOnce
	boom := errors.New("boom")
	scanOnce = func(context.Context) ([]Listener, error) { return nil, boom }
	defer func() { scanOnce = old }()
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
