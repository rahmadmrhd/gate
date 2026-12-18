package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// mkLink membuat Link dengan umur link 24 jam dan umur token sesuai argumen.
func mkLink(port int, kind string, tokenTTL time.Duration) Link {
	return Link{
		Port: port, Project: "/home/dev/app", Label: "x", Kind: kind,
		CreatedAt: t0, ExpiresAt: t0.Add(24 * time.Hour), TokenExpiresAt: t0.Add(tokenTTL),
	}
}

func TestRedeemOwnerTokenOnlyOnce(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.InsertLink(ctx, mkLink(3000, "owner", 60*time.Second), "h1"); err != nil {
		t.Fatal(err)
	}
	var ok, notFound int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.RedeemToken(ctx, "h1", 3000, t0.Add(time.Second))
			switch {
			case err == nil:
				atomic.AddInt32(&ok, 1)
			case errors.Is(err, ErrNotFound):
				atomic.AddInt32(&notFound, 1)
			default:
				t.Errorf("galat tak terduga: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || notFound != 7 {
		t.Fatalf("ok=%d notFound=%d, mau 1 dan 7", ok, notFound)
	}
}

func TestRedeemShareTokenManyTimesUntilExpiry(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "h1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.RedeemToken(ctx, "h1", 3000, t0.Add(time.Hour)); err != nil {
			t.Fatalf("penukaran ke-%d: %v", i, err)
		}
	}
	if _, err := s.RedeemToken(ctx, "h1", 3000, t0.Add(24*time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setelah kedaluwarsa mau ErrNotFound, dapat %v", err)
	}
}

func TestRedeemWrongPortFails(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	s.InsertLink(ctx, mkLink(3000, "owner", 60*time.Second), "h1")
	if _, err := s.RedeemToken(ctx, "h1", 3001, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("port salah mau ErrNotFound, dapat %v", err)
	}
	// Tebakan port salah tidak boleh menghabiskan token.
	if _, err := s.RedeemToken(ctx, "h1", 3000, t0); err != nil {
		t.Fatalf("port benar harus tetap bisa: %v", err)
	}
}

func TestRedeemRejectsBadHashExpiredAndRevoked(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	id, _ := s.InsertLink(ctx, mkLink(3000, "owner", 60*time.Second), "h1")
	if _, err := s.RedeemToken(ctx, "salah", 3000, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("hash salah: %v", err)
	}
	if _, err := s.RedeemToken(ctx, "h1", 3000, t0.Add(60*time.Second)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("token kedaluwarsa: %v", err)
	}
	if err := s.Revoke(ctx, id, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RedeemToken(ctx, "h1", 3000, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("link dicabut: %v", err)
	}
}

func TestSessionDeniedAfterRevoke(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	id, _ := s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "h1")
	if err := s.InsertSession(ctx, id, "s1", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	l, err := s.LinkBySession(ctx, "s1", t0.Add(time.Minute))
	if err != nil || l.ID != id || l.Port != 3000 || l.Project != "/home/dev/app" {
		t.Fatalf("sesi valid ditolak: %+v %v", l, err)
	}
	if err := s.Revoke(ctx, id, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkBySession(ctx, "s1", t0.Add(3*time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setelah cabut mau ErrNotFound, dapat %v", err)
	}
}

func TestSessionDeniedAfterLinkExpiry(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	id, _ := s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "h1")
	// Sesi sengaja dibuat lebih panjang dari link: link tetap yang menentukan.
	s.InsertSession(ctx, id, "s1", t0.Add(48*time.Hour))
	if _, err := s.LinkBySession(ctx, "s1", t0.Add(24*time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("link kedaluwarsa: %v", err)
	}
	// Sesi sendiri kedaluwarsa.
	id2, _ := s.InsertLink(ctx, mkLink(3001, "share", 24*time.Hour), "h2")
	s.InsertSession(ctx, id2, "s2", t0.Add(time.Hour))
	if _, err := s.LinkBySession(ctx, "s2", t0.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sesi kedaluwarsa: %v", err)
	}
	if _, err := s.LinkBySession(ctx, "tak-ada", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sesi tak dikenal: %v", err)
	}
}

func TestRevokeByPortRevokesShareAndOwner(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	a, _ := s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "ha")
	b, _ := s.InsertLink(ctx, mkLink(3000, "owner", 60*time.Second), "hb")
	c, _ := s.InsertLink(ctx, mkLink(4000, "share", 24*time.Hour), "hc")
	s.InsertSession(ctx, a, "sa", t0.Add(time.Hour))
	s.InsertSession(ctx, b, "sb", t0.Add(time.Hour))
	s.InsertSession(ctx, c, "sc", t0.Add(time.Hour))
	if err := s.RevokeByPort(ctx, 3000, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(2 * time.Minute)
	for _, h := range []string{"sa", "sb"} {
		if _, err := s.LinkBySession(ctx, h, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("sesi %s harus ditolak: %v", h, err)
		}
	}
	if _, err := s.LinkBySession(ctx, "sc", now); err != nil {
		t.Fatalf("port lain tidak boleh ikut dicabut: %v", err)
	}
	if _, err := s.RedeemToken(ctx, "hb", 3000, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("token owner port itu harus mati: %v", err)
	}
}

func TestListActiveShareHidesOwnerRevokedExpired(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ok, _ := s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "h1")
	s.InsertLink(ctx, mkLink(3001, "owner", 60*time.Second), "h2")
	rev, _ := s.InsertLink(ctx, mkLink(3002, "share", 24*time.Hour), "h3")
	s.Revoke(ctx, rev, t0)
	old := mkLink(3003, "share", 24*time.Hour)
	old.CreatedAt, old.ExpiresAt = t0.Add(-48*time.Hour), t0.Add(-24*time.Hour)
	s.InsertLink(ctx, old, "h4")

	got, err := s.ListActiveShare(ctx, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != ok || got[0].Kind != "share" || got[0].RevokedAt != nil {
		t.Fatalf("daftar tak sesuai: %+v", got)
	}
}

func TestPortStickyAndUnique(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, ok, err := s.PortFor(ctx, "/p/a"); err != nil || ok {
		t.Fatalf("belum ada: ok=%v err=%v", ok, err)
	}
	if err := s.SetPort(ctx, "/p/a", 3100); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := s.PortFor(ctx, "/p/a"); err != nil || !ok || p != 3100 {
		t.Fatalf("p=%d ok=%v err=%v", p, ok, err)
	}
	// Port yang sama untuk project lain harus ditolak.
	if err := s.SetPort(ctx, "/p/b", 3100); err == nil {
		t.Fatal("port ganda harus ditolak")
	}
	// Project yang sama boleh pindah ke port bebas.
	if err := s.SetPort(ctx, "/p/a", 3200); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PortFor(ctx, "/p/a"); p != 3200 {
		t.Fatalf("p=%d", p)
	}
}

func TestOpenFileAndMemoryReopen(t *testing.T) {
	path := t.TempDir() + "/gate.db"
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.InsertLink(ctx, mkLink(3000, "share", 24*time.Hour), "h1")
	s.Close()
	s2, err := Open(path) // skema sudah ada: tidak boleh galat
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, _ := s2.ListActiveShare(ctx, t0)
	if len(got) != 1 {
		t.Fatalf("data hilang setelah buka ulang: %+v", got)
	}
}
