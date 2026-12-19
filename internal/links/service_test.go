package links

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"devgate/internal/store"
)

// fakeEnv: jam palsu dan probe palsu (port -> project; port tak ada = mati).
type fakeEnv struct {
	mu       sync.Mutex
	t        time.Time
	projects map[int]string
}

func (e *fakeEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.t
}

func (e *fakeEnv) advance(d time.Duration) {
	e.mu.Lock()
	e.t = e.t.Add(d)
	e.mu.Unlock()
}

func (e *fakeEnv) set(port int, project string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if project == "" {
		delete(e.projects, port)
		return
	}
	e.projects[port] = project
}

func (e *fakeEnv) probe(_ context.Context, port int) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.projects[port]
	return p, ok
}

func newSvc(t *testing.T) (*Service, *fakeEnv) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	env := &fakeEnv{
		t:        time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
		projects: map[int]string{3000: "/home/dev/app-a", 4000: "/home/dev/app-b"},
	}
	allowed := func(p int) bool { return p >= 3000 && p <= 9999 && p != 5432 }
	return New(st, env.probe, allowed, env.now), env
}

var ctx = context.Background()

func TestShareFlowHappyPath(t *testing.T) {
	svc, env := newSvc(t)
	tok, l, err := svc.CreateShare(ctx, 3000, "teman")
	if err != nil {
		t.Fatal(err)
	}
	if l.Port != 3000 || l.Project != "/home/dev/app-a" || l.Label != "teman" || l.Kind != "share" || l.ID == 0 {
		t.Fatalf("link salah: %+v", l)
	}
	if !l.ExpiresAt.Equal(env.now().Add(24*time.Hour)) || !l.TokenExpiresAt.Equal(l.ExpiresAt) {
		t.Errorf("kedaluwarsa salah: %+v", l)
	}
	// share boleh dipakai berkali-kali
	for i := 0; i < 2; i++ {
		sid, exp, err := svc.Exchange(ctx, 3000, tok)
		if err != nil || sid == "" || sid == tok {
			t.Fatalf("exchange #%d: sid=%q err=%v", i, sid, err)
		}
		if !exp.Equal(env.now().Add(24 * time.Hour)) {
			t.Errorf("expires sesi %v", exp)
		}
		if err := svc.Authorize(ctx, 3000, sid); err != nil {
			t.Fatalf("authorize: %v", err)
		}
	}
	if err := svc.Authorize(ctx, 3000, "sesi-ngawur"); !errors.Is(err, ErrDenied) {
		t.Errorf("sesi ngawur: %v", err)
	}
	if err := svc.Authorize(ctx, 3000, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("sesi kosong: %v", err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, "token-ngawur"); !errors.Is(err, ErrDenied) {
		t.Errorf("token ngawur: %v", err)
	}
	list, err := svc.ListShare(ctx)
	if err != nil || len(list) != 1 || list[0].ID != l.ID {
		t.Errorf("ListShare: %v %v", list, err)
	}
}

func TestExpiresAfter24h(t *testing.T) {
	svc, env := newSvc(t)
	tok, _, _ := svc.CreateShare(ctx, 3000, "")
	sid, _, err := svc.Exchange(ctx, 3000, tok)
	if err != nil {
		t.Fatal(err)
	}
	env.advance(24*time.Hour + time.Second)
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("exchange setelah 24 jam: %v", err)
	}
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("authorize setelah 24 jam: %v", err)
	}
}

func TestSessionExpiryCappedByLink(t *testing.T) {
	svc, env := newSvc(t)
	start := env.now()
	tok, _, _ := svc.CreateShare(ctx, 3000, "")
	env.advance(23 * time.Hour)
	sid, exp, err := svc.Exchange(ctx, 3000, tok)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(start.Add(24 * time.Hour)) {
		t.Fatalf("expires = %v, mau jam ke-24 (%v)", exp, start.Add(24*time.Hour))
	}
	if err := svc.Authorize(ctx, 3000, sid); err != nil {
		t.Fatal(err)
	}
	env.advance(time.Hour + time.Second) // lewat jam ke-24
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("sesi harus habis di jam ke-24: %v", err)
	}
}

func TestCookieOfOtherPortDenied(t *testing.T) {
	svc, _ := newSvc(t)
	tok, _, _ := svc.CreateShare(ctx, 3000, "")
	sid, _, err := svc.Exchange(ctx, 3000, tok)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Authorize(ctx, 4000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("cookie port A di port B: %v", err)
	}
	// token port A tidak bisa ditukar di port B
	if _, _, err := svc.Exchange(ctx, 4000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("exchange port salah: %v", err)
	}
}

func TestPortReusedByOtherProjectDenied(t *testing.T) {
	svc, env := newSvc(t)
	tok, _, _ := svc.CreateShare(ctx, 3000, "")
	sid, _, _ := svc.Exchange(ctx, 3000, tok)
	env.set(3000, "/home/dev/proyek-lain")
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("authorize: %v", err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("exchange: %v", err)
	}
	// project asli kembali: akses pulih
	env.set(3000, "/home/dev/app-a")
	if err := svc.Authorize(ctx, 3000, sid); err != nil {
		t.Errorf("setelah project kembali: %v", err)
	}
}

func TestProbeNotOkDenied(t *testing.T) {
	svc, env := newSvc(t)
	tok, _, _ := svc.CreateShare(ctx, 3000, "")
	sid, _, _ := svc.Exchange(ctx, 3000, tok)
	env.set(3000, "") // proses mati / cwd tak terbaca
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("authorize: %v", err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("exchange: %v", err)
	}
}

func TestRevokeStopsAccess(t *testing.T) {
	svc, _ := newSvc(t)
	tok, l, _ := svc.CreateShare(ctx, 3000, "")
	sid, _, _ := svc.Exchange(ctx, 3000, tok)
	if err := svc.Revoke(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Errorf("setelah revoke: %v", err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("exchange setelah revoke: %v", err)
	}
	if list, _ := svc.ListShare(ctx); len(list) != 0 {
		t.Errorf("ListShare masih berisi: %v", list)
	}

	// RevokeAll: semua link di satu port, port lain aman
	t1, _, _ := svc.CreateShare(ctx, 3000, "a")
	t2, _, _ := svc.CreateShare(ctx, 3000, "b")
	t3, _, _ := svc.CreateShare(ctx, 4000, "c")
	s1, _, _ := svc.Exchange(ctx, 3000, t1)
	s2, _, _ := svc.Exchange(ctx, 3000, t2)
	s3, _, _ := svc.Exchange(ctx, 4000, t3)
	if _, err := svc.RevokeAll(ctx, 3000); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{s1, s2} {
		if err := svc.Authorize(ctx, 3000, s); !errors.Is(err, ErrDenied) {
			t.Errorf("RevokeAll: %v", err)
		}
	}
	if err := svc.Authorize(ctx, 4000, s3); err != nil {
		t.Errorf("port lain ikut tercabut: %v", err)
	}
}

func TestCreateShareRejectsBlockedOrDeadPort(t *testing.T) {
	svc, env := newSvc(t)
	env.set(5432, "/x")  // hidup tapi diblokir
	env.set(80, "/y")    // di luar rentang
	env.set(2999, "/z")  // di luar rentang
	env.set(10000, "/w") // di luar rentang
	for _, p := range []int{5432, 80, 2999, 10000, 3001 /* mati */, 0, -1} {
		if _, _, err := svc.CreateShare(ctx, p, ""); err == nil {
			t.Errorf("CreateShare port %d harus gagal", p)
		}
		if _, err := svc.CreateOwner(ctx, p); err == nil {
			t.Errorf("CreateOwner port %d harus gagal", p)
		}
	}
}

func TestOwnerTokenSingleUse(t *testing.T) {
	svc, env := newSvc(t)
	tok, err := svc.CreateOwner(ctx, 3000)
	if err != nil {
		t.Fatal(err)
	}
	sid, exp, err := svc.Exchange(ctx, 3000, tok)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(env.now().Add(24 * time.Hour)) {
		t.Errorf("expires sesi owner %v", exp)
	}
	if err := svc.Authorize(ctx, 3000, sid); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("pakai kedua kali: %v", err)
	}
	// sesi pertama tetap hidup
	if err := svc.Authorize(ctx, 3000, sid); err != nil {
		t.Errorf("sesi ikut mati: %v", err)
	}
	// owner tidak muncul di daftar share
	if list, _ := svc.ListShare(ctx); len(list) != 0 {
		t.Errorf("owner bocor ke ListShare: %v", list)
	}
}

func TestOwnerTokenExpiresAfter60s(t *testing.T) {
	svc, env := newSvc(t)
	tok, _ := svc.CreateOwner(ctx, 3000)
	env.advance(61 * time.Second)
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Errorf("token owner lewat 60 detik: %v", err)
	}
}

func TestOwnerTokenUnderParallelExchange(t *testing.T) {
	svc, _ := newSvc(t)
	tok, err := svc.CreateOwner(ctx, 3000)
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	var ok, denied atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := svc.Exchange(ctx, 3000, tok); err == nil {
				ok.Add(1)
			} else if errors.Is(err, ErrDenied) {
				denied.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || denied.Load() != n-1 {
		t.Fatalf("sukses=%d ditolak=%d, mau 1 dan %d", ok.Load(), denied.Load(), n-1)
	}
}

func TestPortBlockedLaterDeniesExistingLink(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	env := &fakeEnv{t: time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC), projects: map[int]string{3000: "/home/dev/app-a"}}
	blocked := false
	svc := New(st, env.probe, func(p int) bool { return !blocked && p == 3000 }, env.now)
	tok, _, err := svc.CreateShare(ctx, 3000, "x")
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := svc.Exchange(ctx, 3000, tok)
	if err != nil {
		t.Fatal(err)
	}
	blocked = true // daftar blokir diubah setelah link dibuat
	if err := svc.Authorize(ctx, 3000, sid); !errors.Is(err, ErrDenied) {
		t.Fatalf("Authorize harus ditolak, dapat %v", err)
	}
	if _, _, err := svc.Exchange(ctx, 3000, tok); !errors.Is(err, ErrDenied) {
		t.Fatalf("Exchange harus ditolak, dapat %v", err)
	}
}

// Butir 8: KnownToken mengenali token yang pernah diterbitkan walau sudah dicabut/terpakai, dan menolak yang lain.
func TestKnownTokenAnyStatus(t *testing.T) {
	svc, _ := newSvc(t)
	if ok, err := svc.KnownToken(ctx, "bukan-token"); err != nil || ok {
		t.Fatalf("token asing tidak boleh dikenal: ok=%v err=%v", ok, err)
	}
	tok, l, err := svc.CreateShare(ctx, 3000, "x")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.KnownToken(ctx, tok); err != nil || !ok {
		t.Fatalf("token aktif harus dikenal: ok=%v err=%v", ok, err)
	}
	if err := svc.Revoke(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.KnownToken(ctx, tok); err != nil || !ok {
		t.Fatalf("token dicabut tetap dikenal: ok=%v err=%v", ok, err)
	}
}

// Putaran perbaikan 3, butir 5: galat database dikembalikan, bukan ditelan jadi "tidak dikenal".
func TestKnownTokenReturnsDBError(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil, func(int) bool { return true }, time.Now)
	st.Close()
	if ok, err := svc.KnownToken(ctx, "apa-saja"); err == nil || ok {
		t.Fatalf("galat DB harus dikembalikan: ok=%v err=%v", ok, err)
	}
}

// Putaran 9, butir 2: cookie akses sah milik link yang sama -> tak ada sesi baru; sesi pertama tidak
// terdorong keluar oleh batas 20 sesi walau link dibuka berulang kali.
func TestExchangeReusesSessionOfSameLink(t *testing.T) {
	svc, _ := newSvc(t)
	tok, _, err := svc.CreateShare(ctx, 3000, "teman")
	if err != nil {
		t.Fatal(err)
	}
	sid, _, err := svc.Exchange(ctx, 3000, tok)
	if err != nil || sid == "" {
		t.Fatalf("exchange awal: %q %v", sid, err)
	}
	for i := 0; i < 30; i++ { // > 20
		got, exp, err := svc.ExchangeWithSession(ctx, 3000, tok, sid)
		if err != nil || got != "" || !exp.IsZero() {
			t.Fatalf("pakai ulang #%d: sid=%q exp=%v err=%v", i, got, exp, err)
		}
	}
	if err := svc.Authorize(ctx, 3000, sid); err != nil {
		t.Fatalf("sesi pertama harus tetap sah: %v", err)
	}

	// Cookie ngawur / kosong: sesi baru.
	for _, cur := range []string{"", "sesi-ngawur"} {
		got, _, err := svc.ExchangeWithSession(ctx, 3000, tok, cur)
		if err != nil || got == "" || got == sid {
			t.Fatalf("cur=%q harus sesi baru: %q %v", cur, got, err)
		}
	}

	// Sesi milik link LAIN (port sama) tidak dipakai ulang untuk token ini.
	tok2, _, _ := svc.CreateShare(ctx, 3000, "lain")
	sid2, _, _ := svc.Exchange(ctx, 3000, tok2)
	got, _, err := svc.ExchangeWithSession(ctx, 3000, tok, sid2)
	if err != nil || got == "" {
		t.Fatalf("sesi link lain harus menghasilkan sesi baru: %q %v", got, err)
	}

	// Token tak sah tetap ditolak walau cookie sah.
	if _, _, err := svc.ExchangeWithSession(ctx, 3000, "token-ngawur", sid); !errors.Is(err, ErrDenied) {
		t.Fatalf("token ngawur: %v", err)
	}
	// Link dicabut: pakai ulang tidak meloloskan.
	if _, err := svc.RevokeAll(ctx, 3000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ExchangeWithSession(ctx, 3000, tok, sid); !errors.Is(err, ErrDenied) {
		t.Fatalf("link dicabut: %v", err)
	}
}

// Putaran 18, R1: RevokeProject mencocokkan cwd (folder atau subfolder) ATAU nama project yang tercatat di link;
// link project lain di port yang sama dan link lama tanpa nama dengan cwd di luar folder tidak tersentuh.
func TestRevokeProjectMatchesCwdOrRecordedName(t *testing.T) {
	svc, env := newSvc(t)
	mk := func(cwd, name, label string) {
		t.Helper()
		env.set(3000, cwd)
		if _, _, err := svc.CreateShareFor(ctx, 3000, label, name); err != nil {
			t.Fatal(err)
		}
	}
	mk("/home/dev/projects/a", "a", "cwd-a")
	mk("/home/dev/projects/a/web", "a", "sub-a")
	mk("/srv/luar/a-build", "a", "luar-bernama-a") // cwd di luar folder project, nama tercatat
	mk("/srv/luar/a-lama", "", "luar-tanpa-nama")  // link lama/manual: cwd di luar folder, tanpa nama
	mk("/home/dev/projects/b", "b", "b")
	mk("/srv/luar/b-build", "b", "luar-bernama-b")
	n, err := svc.RevokeProject(ctx, 3000, "/home/dev/projects/a", "a")
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	ls, _ := svc.ListShare(ctx)
	left := map[string]bool{}
	for _, l := range ls {
		left[l.Label] = true
	}
	if len(left) != 3 || !left["luar-tanpa-nama"] || !left["b"] || !left["luar-bernama-b"] {
		t.Fatalf("sisa: %v", left)
	}
	// Tanpa dir dan tanpa nama: tidak mencabut apa pun.
	if n, err := svc.RevokeProject(ctx, 3000, "", ""); err != nil || n != 0 {
		t.Fatalf("kosong: %d %v", n, err)
	}
	// RevokeAll per port mengembalikan jumlah.
	if n, err := svc.RevokeAll(ctx, 3000); err != nil || n != 3 {
		t.Fatalf("per port: %d %v", n, err)
	}
}

// Link menyimpan nama project yang diberikan saat dibuat (share dan owner); CreateShare/CreateOwner lama = kosong.
func TestLinkRecordsProjectName(t *testing.T) {
	svc, _ := newSvc(t)
	if _, l, err := svc.CreateShareFor(ctx, 3000, "x", "app-a"); err != nil || l.ProjectName != "app-a" {
		t.Fatalf("share: %+v %v", l, err)
	}
	if _, l, err := svc.CreateShare(ctx, 3000, "y"); err != nil || l.ProjectName != "" {
		t.Fatalf("share tanpa nama: %+v %v", l, err)
	}
	if _, err := svc.CreateOwnerFor(ctx, 4000, "app-b"); err != nil {
		t.Fatal(err)
	}
	ls, err := svc.ListShare(ctx)
	if err != nil || len(ls) != 2 {
		t.Fatalf("%v %v", ls, err)
	}
	names := map[string]string{}
	for _, l := range ls {
		names[l.Label] = l.ProjectName
	}
	if names["x"] != "app-a" || names["y"] != "" {
		t.Fatalf("nama dari store: %v", names)
	}
}
