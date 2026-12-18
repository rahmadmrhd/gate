package discover

import (
	"os"
	"reflect"
	"testing"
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
