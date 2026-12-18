package projects

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func mk(t *testing.T, paths ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, p := range paths {
		full := filepath.Join(root, p)
		if p[len(p)-1] == '/' {
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func names(ps []Project) []string {
	var n []string
	for _, p := range ps {
		n = append(n, p.Name)
	}
	return n
}

func TestScanSkipsHiddenAndFiles(t *testing.T) {
	root := mk(t, "a/", "b/", ".hid/", "file.txt")
	ps, err := Scan(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(ps); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
}

func TestScanSkipsExcludeDirs(t *testing.T) {
	root := mk(t, "a/", "wt/")
	ps, _ := Scan(root, []string{"wt"})
	if got := names(ps); len(got) != 1 || got[0] != "a" {
		t.Fatalf("got %v", got)
	}
	if _, err := Resolve(root, "wt", []string{"wt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exclude harus ditolak: %v", err)
	}
}

func TestScanDropsSymlinkEscapingRoot(t *testing.T) {
	root := mk(t, "ok/")
	outside := t.TempDir()
	os.Symlink(outside, filepath.Join(root, "evil"))
	os.Symlink(filepath.Join(root, "ok"), filepath.Join(root, "inside"))
	ps, _ := Scan(root, nil)
	got := names(ps)
	if len(got) != 2 || got[0] != "inside" || got[1] != "ok" {
		t.Fatalf("got %v", got)
	}
	if _, err := Resolve(root, "evil", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("symlink keluar harus ditolak: %v", err)
	}
}

func TestScanSymlinkToSiblingPrefixDir(t *testing.T) {
	// "/tmp/x/root-lain" berawalan sama dengan "/tmp/x/root" tapi bukan anaknya.
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.Mkdir(root, 0o755)
	os.Mkdir(filepath.Join(base, "root-lain"), 0o755)
	os.Symlink(filepath.Join(base, "root-lain"), filepath.Join(root, "x"))
	if _, err := Resolve(root, "x", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("harus ditolak: %v", err)
	}
}

func TestResolveRejectsTraversal(t *testing.T) {
	root := mk(t, "a/b/", ".hid/", "f.txt")
	for _, n := range []string{"../x", "a/b", "", ".", "..", ".hid", "f.txt", "nope", "a/../a"} {
		if _, err := Resolve(root, n, nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", n, err)
		}
	}
	p, err := Resolve(root, "a", nil)
	if err != nil || p.Name != "a" {
		t.Fatalf("a harus lolos: %v %v", p, err)
	}
}
