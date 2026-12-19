package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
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
	if _, err := s.RevokeByPort(ctx, 3000, t0.Add(time.Minute)); err != nil {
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

func TestSetPortTakenReturnsErrPortTaken(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.SetPort(ctx, "a", 3100); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPort(ctx, "b", 3100); !errors.Is(err, ErrPortTaken) {
		t.Fatalf("want ErrPortTaken, got %v", err)
	}
	// Galat lain (di sini: konteks batal) dikembalikan apa adanya, bukan ErrPortTaken.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.SetPort(cctx, "b", 3101); err == nil || errors.Is(err, ErrPortTaken) {
		t.Fatalf("galat lain harus apa adanya, got %v", err)
	}
}

func TestPurgeExpired(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	now := t0.Add(72 * time.Hour)
	mk := func(exp time.Time, hash string) int64 {
		l := mkLink(3000, "share", time.Hour)
		l.ExpiresAt = exp
		id, err := s.InsertLink(ctx, l, hash)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	live := mk(now.Add(time.Hour), "live")
	expiredRecent := mk(now.Add(-time.Hour), "recent") // kedaluwarsa < 1 hari: link tetap, sesi hilang
	expiredOld := mk(now.Add(-48*time.Hour), "old")    // kedaluwarsa > 1 hari: link ikut hilang
	revoked := mk(now.Add(time.Hour), "revoked")
	if err := s.Revoke(ctx, revoked, now); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		link int64
		h    string
		exp  time.Time
	}{
		{live, "s-live", now.Add(time.Hour)},
		{live, "s-live-expired", now.Add(-time.Minute)},
		{expiredRecent, "s-recent", now.Add(time.Hour)},
		{expiredOld, "s-old", now.Add(time.Hour)},
		{revoked, "s-revoked", now.Add(time.Hour)},
	} {
		if err := s.InsertSession(ctx, c.link, c.h, c.exp); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.PurgeExpired(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	// 4 sesi (live-expired, recent, old, revoked) + 1 link (old).
	if n != 5 {
		t.Fatalf("n=%d, mau 5", n)
	}
	if _, err := s.LinkBySession(ctx, "s-live", now); err != nil {
		t.Fatalf("sesi live harus tetap: %v", err)
	}
	var cnt int
	if err := s.db.QueryRow(`SELECT count(*) FROM sessions`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("sesi tersisa %d err=%v", cnt, err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM links`).Scan(&cnt); err != nil || cnt != 3 {
		t.Fatalf("link tersisa %d err=%v", cnt, err)
	}
	if n, _ := s.PurgeExpired(ctx, now); n != 0 {
		t.Fatalf("kedua kali harus 0, dapat %d", n)
	}
}

func TestInsertSessionCapsPerLink(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	a, _ := s.InsertLink(ctx, mkLink(3000, "share", time.Hour), "ha")
	b, _ := s.InsertLink(ctx, mkLink(3001, "share", time.Hour), "hb")
	if err := s.InsertSession(ctx, b, "b-0", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if err := s.InsertSession(ctx, a, fmt.Sprintf("a-%d", i), t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var cnt int
	if err := s.db.QueryRow(`SELECT count(*) FROM sessions WHERE link_id = ?`, a).Scan(&cnt); err != nil || cnt != 20 {
		t.Fatalf("sesi link a = %d err=%v, mau 20", cnt, err)
	}
	// Yang tertua (a-0..a-4) terbuang, yang terbaru tetap.
	if _, err := s.LinkBySession(ctx, "a-4", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a-4 harus terbuang: %v", err)
	}
	if _, err := s.LinkBySession(ctx, "a-5", t0); err != nil {
		t.Fatalf("a-5 harus tetap: %v", err)
	}
	if _, err := s.LinkBySession(ctx, "b-0", t0); err != nil {
		t.Fatalf("sesi link lain tidak boleh terpengaruh: %v", err)
	}
}

func TestLastTOTPStep(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if v, err := s.LastTOTPStep(ctx); err != nil || v != -1 {
		t.Fatalf("awal harus -1, dapat %d err=%v", v, err)
	}
	if err := s.SetLastTOTPStep(ctx, 58_000_000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLastTOTPStep(ctx, 58_000_001); err != nil {
		t.Fatal(err)
	}
	if v, err := s.LastTOTPStep(ctx); err != nil || v != 58_000_001 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM totp_state`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("tabel harus satu baris: %d err=%v", rows, err)
	}
}

func TestListenPorts(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if ps, err := s.ListenPorts(ctx, "a"); err != nil || len(ps) != 0 {
		t.Fatalf("belum ada: %v %v", ps, err)
	}
	for _, p := range []int{4000, 4001, 4002} {
		if err := s.AddListenPort(ctx, "a", p); err != nil {
			t.Fatal(err)
		}
	}
	// Tidak unik antar project, dan tidak saling mengganggu.
	if err := s.AddListenPort(ctx, "b", 4000); err != nil {
		t.Fatalf("port sama untuk project lain harus boleh: %v", err)
	}
	// Paling baru dulu; menambah ulang port lama memindahkannya ke depan tanpa duplikat.
	if err := s.AddListenPort(ctx, "a", 4000); err != nil {
		t.Fatal(err)
	}
	if ps, _ := s.ListenPorts(ctx, "a"); fmt.Sprint(ps) != "[4000 4002 4001]" {
		t.Fatalf("a: %v", ps)
	}
	if ps, _ := s.ListenPorts(ctx, "b"); fmt.Sprint(ps) != "[4000]" {
		t.Fatalf("b: %v", ps)
	}
}

// Dibatasi MaxListenPorts: yang paling lama dilihat dibuang, project lain tidak terpengaruh.
func TestListenPortsCapped(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.AddListenPort(ctx, "other", 9000); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MaxListenPorts+3; i++ {
		if err := s.AddListenPort(ctx, "a", 4000+i); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := s.ListenPorts(ctx, "a")
	if err != nil || len(ps) != MaxListenPorts {
		t.Fatalf("len=%d err=%v ps=%v", len(ps), err, ps)
	}
	if ps[0] != 4000+MaxListenPorts+2 || ps[len(ps)-1] != 4003 {
		t.Fatalf("urutan/pembuangan salah: %v", ps)
	}
	if ps, _ := s.ListenPorts(ctx, "other"); len(ps) != 1 {
		t.Fatalf("project lain terpengaruh: %v", ps)
	}
}

// Migrasi: DB lama dengan tabel project_listen_ports (satu port per project) tetap terbaca dan tabel lama dibuang.
func TestMigrateOldListenPortsTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE project_listen_ports (project TEXT NOT NULL PRIMARY KEY, port INTEGER NOT NULL)`,
		`INSERT INTO project_listen_ports VALUES ('a', 4000), ('b', 5000)`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()

	ctx := context.Background()
	for i := 0; i < 2; i++ { // dua kali: migrasi idempoten
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		wantA := "[4000]"
		if i == 1 {
			wantA = "[4001 4000]" // hasil AddListenPort dari iterasi pertama bertahan; tidak tertimpa migrasi
		}
		if ps, _ := s.ListenPorts(ctx, "a"); fmt.Sprint(ps) != wantA {
			t.Fatalf("open #%d a: %v", i, ps)
		}
		if ps, _ := s.ListenPorts(ctx, "b"); fmt.Sprint(ps) != "[5000]" {
			t.Fatalf("open #%d b: %v", i, ps)
		}
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'project_listen_ports'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("tabel lama harus hilang: n=%d err=%v", n, err)
		}
		if err := s.AddListenPort(ctx, "a", 4001); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ps, _ := s.ListenPorts(ctx, "a"); fmt.Sprint(ps) != "[4001 4000]" {
		t.Fatalf("a: %v", ps)
	}
}

func TestTokenKnownAnyStatus(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if ok, err := s.TokenKnown(ctx, "nope"); err != nil || ok {
		t.Fatalf("tak dikenal: ok=%v err=%v", ok, err)
	}
	id, err := s.InsertLink(ctx, mkLink(3000, "share", time.Hour), "h-known")
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.TokenKnown(ctx, "h-known"); !ok {
		t.Fatal("link aktif harus dikenal")
	}
	if err := s.Revoke(ctx, id, t0); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.TokenKnown(ctx, "h-known"); !ok {
		t.Fatal("link dicabut tetap dikenal")
	}
}

func TestRevokeAllLinks(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()
	mk := func(port int, h string) int64 {
		id, err := st.InsertLink(ctx, Link{Port: port, Project: "/p", Kind: "share",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour), TokenExpiresAt: now.Add(time.Hour)}, h)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := mk(3000, "h1"), mk(4000, "h2")
	for i, id := range []int64{a, b} {
		if err := st.InsertSession(ctx, id, "s"+string(rune('1'+i)), now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.RevokeAllLinks(ctx, now)
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for _, h := range []string{"s1", "s2"} {
		if _, err := st.LinkBySession(ctx, h, now); err == nil {
			t.Fatalf("sesi %s harus tak berlaku", h)
		}
	}
	if n, _ := st.RevokeAllLinks(ctx, now); n != 0 {
		t.Fatalf("ulang harus 0, dapat %d", n)
	}
}

func TestRevokeByPortAndProject(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()
	n := 0
	mk := func(port int, project string) int64 {
		n++
		id, err := st.InsertLink(ctx, Link{Port: port, Project: project, Kind: "share",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour), TokenExpiresAt: now.Add(time.Hour)}, "h"+string(rune('a'+n)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk(5173, "/p/app_1%")
	sub := mk(5173, "/p/app_1%/web")
	other := mk(5173, "/p/appX1Y")                                          // `_`/`%` bukan wildcard
	mirip := mk(5173, "/p/app_1%x")                                         // awalan sama, bukan subfolder
	port2 := mk(6000, "/p/app_1%")                                          // port lain
	got, err := st.RevokeByPortAndProject(ctx, 5173, "/p/app_1%/", "", now) // garis miring penutup dibuang
	if err != nil || got != 2 {
		t.Fatalf("dicabut %d err=%v", got, err)
	}
	ls, _ := st.ListActiveShare(ctx, now)
	left := map[int64]bool{}
	for _, l := range ls {
		left[l.ID] = true
	}
	if left[a] || left[sub] || !left[other] || !left[mirip] || !left[port2] {
		t.Fatalf("sisa: %v", left)
	}
	if got, err := st.RevokeByPortAndProject(ctx, 5173, "", "", now); err != nil || got != 0 {
		t.Fatalf("dir kosong tidak boleh mencocokkan apa pun: %d %v", got, err)
	}
	if got, _ := st.RevokeByPortAndProject(ctx, 5173, "/", "", now); got != 0 {
		t.Fatalf("root '/' dipangkas jadi kosong: %d", got)
	}
}

// Putaran 18, R1: kolom project_name. Cocok lewat nama walau cwd di luar folder; nama kosong tak pernah cocok.
func TestRevokeByPortAndProjectName(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()
	n := 0
	mk := func(port int, project, name string) int64 {
		n++
		id, err := st.InsertLink(ctx, Link{Port: port, Project: project, ProjectName: name, Kind: "share",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour), TokenExpiresAt: now.Add(time.Hour)}, "n"+string(rune('a'+n)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	inDir := mk(5173, "/p/a", "a")
	outsideNamed := mk(5173, "/srv/x", "a")
	outsideNoName := mk(5173, "/srv/y", "")
	otherProject := mk(5173, "/p/b", "b")
	otherPort := mk(6000, "/srv/x", "a")
	got, err := st.RevokeByPortAndProject(ctx, 5173, "/p/a", "a", now)
	if err != nil || got != 2 {
		t.Fatalf("dicabut %d err=%v", got, err)
	}
	ls, _ := st.ListActiveShare(ctx, now)
	left := map[int64]bool{}
	for _, l := range ls {
		left[l.ID] = true
	}
	if left[inDir] || left[outsideNamed] || !left[outsideNoName] || !left[otherProject] || !left[otherPort] {
		t.Fatalf("sisa: %v", left)
	}
	// Hanya nama (dir kosong) tetap mencabut yang bernama sama; nama kosong + dir kosong tidak mencabut apa pun.
	if got, _ := st.RevokeByPortAndProject(ctx, 5173, "", "b", now); got != 1 {
		t.Fatalf("hanya nama: %d", got)
	}
	if got, _ := st.RevokeByPortAndProject(ctx, 5173, "", "", now); got != 0 {
		t.Fatalf("kosong: %d", got)
	}
}

// Migrasi: database lama tanpa kolom project_name tetap terbuka; link lama bernama kosong dan tetap dicabut lewat cwd.
func TestOpenMigratesLinksWithoutProjectName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lama.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE links (
		id INTEGER PRIMARY KEY AUTOINCREMENT, port INTEGER NOT NULL, project TEXT NOT NULL,
		label TEXT NOT NULL DEFAULT '', token_hash TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL CHECK (kind IN ('share','owner')), created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL, token_expires_at INTEGER NOT NULL, token_used_at INTEGER, revoked_at INTEGER);
	INSERT INTO links (port, project, label, token_hash, kind, created_at, expires_at, token_expires_at)
		VALUES (5173, '/p/a', 'lama', 'h-lama', 'share', ?, ?, ?)`, time.Now().Unix(), time.Now().Add(time.Hour).Unix(), time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()
	for i := 0; i < 2; i++ { // dibuka dua kali: migrasi idempoten
		st, err := Open(path)
		if err != nil {
			t.Fatalf("buka #%d: %v", i, err)
		}
		ls, err := st.ListActiveShare(context.Background(), time.Now())
		if err != nil || len(ls) != 1 || ls[0].ProjectName != "" || ls[0].Project != "/p/a" {
			t.Fatalf("link lama: %+v %v", ls, err)
		}
		if i == 1 {
			if n, err := st.RevokeByPortAndProject(context.Background(), 5173, "/p/a", "a", time.Now()); err != nil || n != 1 {
				t.Fatalf("cabut link lama lewat cwd: %d %v", n, err)
			}
		}
		st.Close()
	}
}

// Putaran 20, V3: dua proses membuka database lama bersamaan -> yang kalah balapan melihat "duplicate column name";
// itu sukses, bukan galat Open.
func TestAddLinkProjectNameDuplicateColumnIsSuccess(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Skema baru sudah punya kolomnya: ALTER kedua menghasilkan "duplicate column name".
	if err := addLinkProjectName(st.db); err != nil {
		t.Fatalf("duplicate column name harus dianggap sukses: %v", err)
	}
	if err := migrateLinkProjectName(st.db); err != nil {
		t.Fatal(err)
	}
	// Galat lain tetap dilaporkan (tabel tidak ada).
	if _, err := st.db.Exec(`DROP TABLE links`); err != nil {
		t.Fatal(err)
	}
	if err := addLinkProjectName(st.db); err == nil {
		t.Fatal("galat selain duplicate column harus dikembalikan")
	}
}

// Putaran 21, W1: dua Open bersamaan pada DB lama: yang kalah balapan gagal "no such table" karena tabel lama sudah
// dibuang yang menang; itu sukses. Galat lain tetap dikembalikan.
func TestMigrateListenPortsRaceIsSuccess(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Tanpa tabel lama, langkah pemindahan gagal (jalur yang dialami pihak yang kalah).
	moveErr := moveListenPorts(st.db)
	if moveErr == nil {
		t.Fatal("moveListenPorts tanpa tabel lama harus gagal")
	}
	if err := listenPortsRaceOK(st.db, moveErr); err != nil {
		t.Fatalf("tabel lama sudah tidak ada = sukses: %v", err)
	}
	if err := listenPortsRaceOK(st.db, nil); err != nil {
		t.Fatal(err)
	}
	// Tabel lama masih ada: galat dikembalikan apa adanya.
	if _, err := st.db.Exec(`CREATE TABLE project_listen_ports (project TEXT NOT NULL PRIMARY KEY, port INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("galat lain")
	if err := listenPortsRaceOK(st.db, boom); !errors.Is(err, boom) {
		t.Fatalf("galat harus dikembalikan, dapat %v", err)
	}
	// Alur normal tetap memigrasikan dan idempoten.
	if _, err := st.db.Exec(`INSERT INTO project_listen_ports VALUES ('a', 4000)`); err != nil {
		t.Fatal(err)
	}
	if err := migrateListenPorts(st.db); err != nil {
		t.Fatal(err)
	}
	if err := migrateListenPorts(st.db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM project_listen_history WHERE project='a' AND port=4000`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

// Putaran 22, X2: beberapa Open bersamaan pada satu berkas DB lama (masih ada project_listen_ports) harus semuanya
// sukses, dan riwayat port tetap ada. Mengembalikan listenPortsRaceOK ke `return moveListenPorts(db)` membuat pihak
// yang kalah balapan gagal "no such table" (sifatnya peluang, jadi diulang banyak putaran).
func TestConcurrentOpenOnOldListenPortsDB(t *testing.T) {
	const rounds, opens = 60, 6
	dir := t.TempDir()
	for r := 0; r < rounds; r++ {
		path := filepath.Join(dir, fmt.Sprintf("lama%d.db", r))
		old, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`CREATE TABLE project_listen_ports (project TEXT NOT NULL PRIMARY KEY, port INTEGER NOT NULL)`,
			`INSERT INTO project_listen_ports VALUES ('a', 4000), ('b', 5000)`,
		} {
			if _, err := old.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		old.Close()

		var wg sync.WaitGroup
		start := make(chan struct{})
		stores := make([]*Store, opens)
		errs := make([]error, opens)
		for i := 0; i < opens; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				stores[i], errs[i] = Open(path)
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("putaran %d, Open #%d gagal: %v", r, i, err)
			}
		}
		ctx := context.Background()
		for _, c := range []struct {
			project string
			want    string
		}{{"a", "[4000]"}, {"b", "[5000]"}} {
			if ps, err := stores[0].ListenPorts(ctx, c.project); err != nil || fmt.Sprint(ps) != c.want {
				t.Fatalf("putaran %d, riwayat %s: %v %v", r, c.project, ps, err)
			}
		}
		for _, s := range stores {
			s.Close()
		}
	}
}
