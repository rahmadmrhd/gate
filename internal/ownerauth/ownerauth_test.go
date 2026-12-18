package ownerauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// Secret uji RFC 6238: ASCII "12345678901234567890" dalam base32.
const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestAuth(t *testing.T) (*Auth, *clock) {
	t.Helper()
	h, err := HashPassword("rahasia")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	return New(h, rfcSecret, c.now), c
}

func TestHashVerifyRoundTrip(t *testing.T) {
	h, err := HashPassword("rahasia")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=") || strings.ContainsAny(h, "\r\n") {
		t.Fatalf("format hash tidak sesuai: %q", h)
	}
	if !Verify(h, "rahasia") {
		t.Fatal("password benar ditolak")
	}
	if Verify(h, "salah") {
		t.Fatal("password salah diterima")
	}
	h2, _ := HashPassword("rahasia")
	if h == h2 {
		t.Fatal("salt harus acak")
	}
	for _, bad := range []string{"", "x", "$argon2id$", "$argon2id$v=19$m=1,t=1,p=1$!!$!!", "$bcrypt$v=19$m=1,t=1,p=1$YWE$YWE"} {
		if Verify(bad, "rahasia") {
			t.Fatalf("hash rusak diterima: %q", bad)
		}
	}
}

func TestTOTPMatchesRFC6238Vector(t *testing.T) {
	// RFC 6238 Lampiran B (SHA-1, 8 digit); 6 digit = 6 digit terakhirnya.
	cases := map[int64]string{
		59:         "287082",
		1111111109: "081804",
		1111111111: "050471",
		1234567890: "005924",
		2000000000: "279037",
	}
	for sec, want := range cases {
		if got := TOTPCode(rfcSecret, time.Unix(sec, 0)); got != want {
			t.Errorf("T=%d: got %s want %s", sec, got, want)
		}
	}
	// base32 huruf kecil dan berspasi tetap diterima; secret rusak -> kosong.
	if got := TOTPCode("gezd gnbv gy3t qojq gezd gnbv gy3t qojq", time.Unix(59, 0)); got != "287082" {
		t.Errorf("secret huruf kecil: %q", got)
	}
	if TOTPCode("!!!", time.Unix(59, 0)) != "" || TOTPCode("", time.Unix(59, 0)) != "" {
		t.Error("secret rusak/kosong harus menghasilkan string kosong")
	}
}

func TestLoginNeedsBothFactors(t *testing.T) {
	a, c := newTestAuth(t)
	code := TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("1.1.1.1", "rahasia", "000000"); err != ErrBadCredentials && code != "000000" {
		t.Fatalf("kode salah: %v", err)
	}
	if _, err := a.Login("1.1.1.1", "salah", code); err != ErrBadCredentials {
		t.Fatalf("password salah: %v", err)
	}
	// kode yang benar tidak hangus karena password salah
	id, err := a.Login("1.1.1.1", "rahasia", code)
	if err != nil || id == "" {
		t.Fatalf("login sah gagal: %v", err)
	}
	if !a.Valid(id) {
		t.Fatal("sesi tidak valid")
	}
	a.Logout(id)
	if a.Valid(id) {
		t.Fatal("sesi masih valid setelah logout")
	}
}

func TestEmptyTOTPSecretNeverLogsIn(t *testing.T) {
	h, _ := HashPassword("rahasia")
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	a := New(h, "", c.now)
	for _, code := range []string{"", "000000"} {
		if _, err := a.Login("1.1.1.1", "rahasia", code); err != ErrBadCredentials {
			t.Fatalf("secret kosong harus menolak: %v", err)
		}
	}
}

func TestLoginLockoutAfter5Failures(t *testing.T) {
	a, c := newTestAuth(t)
	for i := 0; i < 5; i++ {
		if _, err := a.Login("1.1.1.1", "salah", "000000"); err != ErrBadCredentials {
			t.Fatalf("percobaan %d: %v", i+1, err)
		}
	}
	code := TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != ErrRateLimited {
		t.Fatalf("percobaan ke-6 harus ErrRateLimited, dapat %v", err)
	}
	if err := a.CheckPassword("1.1.1.1", "rahasia"); err != ErrRateLimited {
		t.Fatalf("CheckPassword harus berbagi batas: %v", err)
	}
	// IP lain tidak terkena.
	if _, err := a.Login("2.2.2.2", "rahasia", code); err != nil {
		t.Fatalf("IP lain terkena: %v", err)
	}
	// Setelah 15 menit boleh lagi.
	c.add(15*time.Minute + time.Second)
	code = TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != nil {
		t.Fatalf("setelah jendela habis: %v", err)
	}
}

func TestWrongTOTPCountsTowardLockout(t *testing.T) {
	a, c := newTestAuth(t)
	good := TOTPCode(rfcSecret, c.now())
	bad := "000000"
	if good == bad {
		bad = "111111"
	}
	for i := 0; i < 5; i++ {
		if _, err := a.Login("1.1.1.1", "rahasia", bad); err != ErrBadCredentials {
			t.Fatalf("percobaan %d: %v", i+1, err)
		}
	}
	if _, err := a.Login("1.1.1.1", "rahasia", good); err != ErrRateLimited {
		t.Fatalf("harus terkunci: %v", err)
	}
}

func TestCheckPasswordSharesLimit(t *testing.T) {
	a, _ := newTestAuth(t)
	if err := a.CheckPassword("1.1.1.1", "rahasia"); err != nil {
		t.Fatalf("password benar: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := a.CheckPassword("1.1.1.1", "salah"); err != ErrBadCredentials {
			t.Fatalf("percobaan %d: %v", i+1, err)
		}
	}
	if err := a.CheckPassword("1.1.1.1", "rahasia"); err != ErrRateLimited {
		t.Fatalf("harus terkunci: %v", err)
	}
	if err := a.CheckPassword("2.2.2.2", "rahasia"); err != nil {
		t.Fatalf("IP lain: %v", err)
	}
}

func TestTOTPReplayRejected(t *testing.T) {
	a, c := newTestAuth(t)
	code := TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != nil {
		t.Fatalf("login pertama: %v", err)
	}
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != ErrBadCredentials {
		t.Fatalf("kode dipakai ulang harus ditolak: %v", err)
	}
	// Dari IP lain pun tetap ditolak (langkah terakhir global).
	if _, err := a.Login("2.2.2.2", "rahasia", code); err != ErrBadCredentials {
		t.Fatalf("replay dari IP lain: %v", err)
	}
	// Kode langkah sebelumnya (masih dalam toleransi) ikut ditolak.
	prev := TOTPCode(rfcSecret, c.now().Add(-30*time.Second))
	if _, err := a.Login("1.1.1.1", "rahasia", prev); err != ErrBadCredentials {
		t.Fatalf("kode langkah lama harus ditolak: %v", err)
	}
	// Langkah berikutnya diterima.
	c.add(30 * time.Second)
	if _, err := a.Login("3.3.3.3", "rahasia", TOTPCode(rfcSecret, c.now())); err != nil {
		t.Fatalf("langkah baru: %v", err)
	}
}

func TestTOTPToleranceOneStep(t *testing.T) {
	for _, tc := range []struct {
		offset time.Duration
		ok     bool
	}{
		{-30 * time.Second, true},
		{30 * time.Second, true},
		{-60 * time.Second, false},
		{60 * time.Second, false},
	} {
		a, c := newTestAuth(t)
		code := TOTPCode(rfcSecret, c.now().Add(tc.offset))
		_, err := a.Login("1.1.1.1", "rahasia", code)
		if (err == nil) != tc.ok {
			t.Errorf("offset %v: err=%v, ok diharapkan %v", tc.offset, err, tc.ok)
		}
	}
}

func TestSessionExpiresAfter24h(t *testing.T) {
	a, c := newTestAuth(t)
	id, err := a.Login("1.1.1.1", "rahasia", TOTPCode(rfcSecret, c.now()))
	if err != nil {
		t.Fatal(err)
	}
	c.add(24*time.Hour - time.Second)
	if !a.Valid(id) {
		t.Fatal("sesi harus masih valid sebelum 24 jam")
	}
	c.add(2 * time.Second)
	if a.Valid(id) {
		t.Fatal("sesi harus kedaluwarsa setelah 24 jam")
	}
	if a.Valid("") || a.Valid("tidak-ada") {
		t.Fatal("ID asing harus tidak valid")
	}
}

func TestParallelAttemptsRespectLimit(t *testing.T) {
	a, _ := newTestAuth(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	bad := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.Login("1.1.1.1", "salah", "000000"); err == ErrBadCredentials {
				mu.Lock()
				bad++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if bad != 5 {
		t.Fatalf("hanya 5 percobaan boleh diproses, dapat %d", bad)
	}
}

func TestLimitKey(t *testing.T) {
	for in, want := range map[string]string{
		"1.2.3.4":                 "1.2.3.4",
		"::ffff:1.2.3.4":          "1.2.3.4",
		"2001:db8:1:2:aaaa::1":    "2001:db8:1:2::",
		"2001:db8:1:2:bbbb:c:d:e": "2001:db8:1:2::",
		"2001:db8:1:3::1":         "2001:db8:1:3::",
		"bukan-ip":                "bukan-ip",
		"":                        "",
	} {
		if got := LimitKey(in); got != want {
			t.Errorf("LimitKey(%q) = %q; mau %q", in, got, want)
		}
	}
}

func TestIPv6SamePrefixSharesLimit(t *testing.T) {
	a, c := newTestAuth(t)
	for i := 0; i < 5; i++ {
		ip := fmt.Sprintf("2001:db8:1:2::%x", i+1) // alamat beda, prefix /64 sama
		if _, err := a.Login(ip, "salah", "000000"); err != ErrBadCredentials {
			t.Fatalf("percobaan %d: %v", i+1, err)
		}
	}
	code := TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("2001:db8:1:2:ffff::9", "rahasia", code); err != ErrRateLimited {
		t.Fatalf("prefix sama harus terkunci: %v", err)
	}
	if _, err := a.Login("2001:db8:1:3::1", "rahasia", code); err != nil {
		t.Fatalf("prefix lain terkena: %v", err)
	}
}

// penuhiSlot mengisi semua slot argon di kumpulan slots dan mempersingkat waktu tunggu selama tes.
func penuhiSlot(t *testing.T, slots chan struct{}) (lepas func()) {
	t.Helper()
	oldWait := slotWait
	slotWait = 20 * time.Millisecond
	for i := 0; i < cap(slots); i++ {
		slots <- struct{}{}
	}
	var once sync.Once
	lepas = func() {
		once.Do(func() {
			for i := 0; i < cap(slots); i++ {
				<-slots
			}
		})
	}
	t.Cleanup(func() { lepas(); slotWait = oldWait })
	return lepas
}

func TestArgonSlotsFullRateLimitedWithoutConsumingAttempts(t *testing.T) {
	a, c := newTestAuth(t)
	lepasLogin := penuhiSlot(t, loginSlots)
	lepasOwner := penuhiSlot(t, ownerSlots)
	code := TOTPCode(rfcSecret, c.now())
	for i := 0; i < 8; i++ { // lebih dari batas 5: percobaan yang tak sempat diverifikasi tidak dihitung
		if _, err := a.Login("1.1.1.1", "rahasia", code); err != ErrRateLimited {
			t.Fatalf("Login slot penuh: %v", err)
		}
		if err := a.CheckPassword("1.1.1.1", "rahasia"); err != ErrRateLimited {
			t.Fatalf("CheckPassword slot penuh: %v", err)
		}
	}
	lepasOwner()
	lepasLogin()
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != nil {
		t.Fatalf("setelah slot lega: %v", err)
	}
	if len(a.attempts) != 0 {
		t.Fatalf("attempts harus bersih: %v", a.attempts)
	}
}

func TestAttemptsMapPruned(t *testing.T) {
	a, c := newTestAuth(t)
	a.mu.Lock()
	for i := 0; i < 1500; i++ {
		a.attempts[fmt.Sprintf("ip-%d", i)] = []time.Time{c.now()}
	}
	a.mu.Unlock()
	c.add(failureWindow + time.Second)
	if _, err := a.reserve("9.9.9.9"); err != nil {
		t.Fatal(err)
	}
	if n := len(a.attempts); n != 1 {
		t.Fatalf("entri kedaluwarsa harus dibuang, sisa %d", n)
	}
}

type fakeStepStore struct {
	mu      sync.Mutex
	step    int64
	loadErr error
	saveErr error
	saves   int
}

func (f *fakeStepStore) LastTOTPStep(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.step, f.loadErr
}

func (f *fakeStepStore) SetLastTOTPStep(_ context.Context, s int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	if f.saveErr != nil {
		return f.saveErr
	}
	f.step = s
	return nil
}

func TestStepStoreSurvivesRestart(t *testing.T) {
	st := &fakeStepStore{step: -1}
	a, c := newTestAuth(t)
	if a.WithStepStore(st) != a {
		t.Fatal("WithStepStore harus mengembalikan Auth yang sama")
	}
	code := TOTPCode(rfcSecret, c.now())
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != nil {
		t.Fatal(err)
	}
	if st.step != stepOf(c.now()) || st.saves != 1 {
		t.Fatalf("langkah harus tersimpan: step=%d saves=%d", st.step, st.saves)
	}
	// "restart": Auth baru dengan store yang sama.
	b := New(a.hash, rfcSecret, c.now).WithStepStore(st)
	if _, err := b.Login("1.1.1.1", "rahasia", code); err != ErrBadCredentials {
		t.Fatalf("kode yang baru dipakai harus ditolak setelah restart: %v", err)
	}
	c.add(30 * time.Second)
	if _, err := b.Login("1.1.1.1", "rahasia", TOTPCode(rfcSecret, c.now())); err != nil {
		t.Fatalf("langkah baru: %v", err)
	}
}

func TestStepStoreErrors(t *testing.T) {
	// galat muat -> -1, kode tetap bisa dipakai
	a, c := newTestAuth(t)
	a.WithStepStore(&fakeStepStore{step: 1 << 40, loadErr: errors.New("db mati")})
	if a.lastStep != -1 {
		t.Fatalf("galat muat harus jadi -1, dapat %d", a.lastStep)
	}
	// galat simpan -> login tetap sukses
	st := &fakeStepStore{step: -1, saveErr: errors.New("disk penuh")}
	a2, c2 := newTestAuth(t)
	a2.WithStepStore(st)
	if _, err := a2.Login("1.1.1.1", "rahasia", TOTPCode(rfcSecret, c2.now())); err != nil {
		t.Fatalf("galat simpan tidak boleh menggagalkan login: %v", err)
	}
	if st.saves != 1 {
		t.Fatalf("harus mencoba menyimpan, saves=%d", st.saves)
	}
	_ = c
}

func TestValidHashAndSecret(t *testing.T) {
	h, _ := HashPassword("x")
	if !ValidHash(h) {
		t.Fatal("hash sah ditolak")
	}
	for _, bad := range []string{"", "h", "$argon2id$", "$argon2i$v=19$m=65536,t=3,p=2$YWFhYQ$YWFhYQ",
		"$argon2id$v=18$m=65536,t=3,p=2$YWFhYQ$YWFhYQ", "$argon2id$v=19$m=0,t=3,p=2$YWFhYQ$YWFhYQ",
		"$argon2id$v=19$m=65536,t=99,p=2$YWFhYQ$YWFhYQ", "$argon2id$v=19$m=65536,t=3,p=2$!!$YWFhYQ",
		"$argon2id$v=19$m=65536,t=3,p=2$YWFhYQ$"} {
		if ValidHash(bad) {
			t.Errorf("hash tak sah diterima: %q", bad)
		}
	}
	if !ValidSecret(rfcSecret) || !ValidSecret("gezd gnbv-gy3t qojq") {
		t.Fatal("secret sah ditolak")
	}
	for _, bad := range []string{"", "s", "!!!!", "1890"} {
		if ValidSecret(bad) {
			t.Errorf("secret tak sah diterima: %q", bad)
		}
	}
}

// Butir 14: slot Login publik dan slot CheckPassword pemilik terpisah; satu penuh tidak memblokir yang lain.
func TestOwnerAndLoginSlotsAreIndependent(t *testing.T) {
	a, c := newTestAuth(t)
	code := TOTPCode(rfcSecret, c.now())

	lepas := penuhiSlot(t, loginSlots) // banjir login publik
	if err := a.CheckPassword("2.2.2.2", "rahasia"); err != nil {
		t.Fatalf("CheckPassword tidak boleh terblokir slot Login: %v", err)
	}
	if _, err := a.Login("1.1.1.1", "rahasia", code); err != ErrRateLimited {
		t.Fatalf("Login harus tertahan: %v", err)
	}
	lepas()

	lepas = penuhiSlot(t, ownerSlots) // pemilik sedang memverifikasi
	if _, err := a.Login("3.3.3.3", "rahasia", code); err != nil {
		t.Fatalf("Login tidak boleh terblokir slot pemilik: %v", err)
	}
	if err := a.CheckPassword("2.2.2.2", "rahasia"); err != ErrRateLimited {
		t.Fatalf("CheckPassword harus tertahan: %v", err)
	}
	lepas()
}

// Butir 9: langkah TOTP tersimpan yang jauh di depan jam sekarang diabaikan (tidak mengunci pemilik).
func TestStepStoreFutureStepIgnored(t *testing.T) {
	a, c := newTestAuth(t)
	cur := stepOf(c.now())
	st := &fakeStepStore{step: cur + 1000}
	a.WithStepStore(st)
	if a.lastStep != -1 {
		t.Fatalf("langkah masa depan harus diabaikan, lastStep=%d", a.lastStep)
	}
	if _, err := a.Login("1.1.1.1", "rahasia", TOTPCode(rfcSecret, c.now())); err != nil {
		t.Fatalf("login harus bisa walau store berisi langkah masa depan: %v", err)
	}
	if st.step != cur {
		t.Fatalf("login berhasil harus menimpa langkah tersimpan: %d, mau %d", st.step, cur)
	}
	// Batas: cur+1 masih dipercaya (kode sah dari langkah depan), cur+2 diabaikan.
	b, _ := newTestAuth(t)
	b.WithStepStore(&fakeStepStore{step: cur + 1})
	if b.lastStep != cur+1 {
		t.Fatalf("cur+1 harus dimuat, lastStep=%d", b.lastStep)
	}
	d, _ := newTestAuth(t)
	d.WithStepStore(&fakeStepStore{step: cur + 2})
	if d.lastStep != -1 {
		t.Fatalf("cur+2 harus diabaikan, lastStep=%d", d.lastStep)
	}
}

// Butir 10: hash PHC dibaca ketat; sampah di akhir dan salt/hash terlalu pendek ditolak.
func TestParseHashStrict(t *testing.T) {
	salt := "c2FsdHNhbHRzYWx0"                // 12 byte
	key := "aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNo" // 24 byte
	ok := "$argon2id$v=19$m=32768,t=3,p=2$" + salt + "$" + key
	if !ValidHash(ok) {
		t.Fatal("hash sah ditolak")
	}
	for name, bad := range map[string]string{
		"sampah di versi":     "$argon2id$v=19xxx$m=32768,t=3,p=2$" + salt + "$" + key,
		"sampah di parameter": "$argon2id$v=19$m=32768,t=3,p=2,extra$" + salt + "$" + key,
		"sampah di akhir p":   "$argon2id$v=19$m=32768,t=3,p=2x$" + salt + "$" + key,
		"urutan parameter":    "$argon2id$v=19$t=3,m=32768,p=2$" + salt + "$" + key,
		"tanda plus":          "$argon2id$v=19$m=+32768,t=3,p=2$" + salt + "$" + key,
		"salt 7 byte":         "$argon2id$v=19$m=32768,t=3,p=2$eHh4eHh4eA$" + key,
		"hash 15 byte":        "$argon2id$v=19$m=32768,t=3,p=2$" + salt + "$eHh4eHh4eHh4eHh4eHh4",
		"p di luar uint8":     "$argon2id$v=19$m=32768,t=3,p=256$" + salt + "$" + key,
		"padding base64":      "$argon2id$v=19$m=32768,t=3,p=2$" + salt + "=$" + key,
	} {
		if ValidHash(bad) {
			t.Errorf("%s: hash tak sah diterima: %q", name, bad)
		}
	}
	// 8 byte salt dan 16 byte hash tepat di batas: sah.
	if !ValidHash("$argon2id$v=19$m=32768,t=3,p=2$eHh4eHh4eHg$eHh4eHh4eHh4eHh4eHh4eA") {
		t.Error("batas bawah salt 8 byte / hash 16 byte harus sah")
	}
}

func TestValidSecretMinLength(t *testing.T) {
	for _, bad := range []string{"GEZDGNBVGY3TQO", "GEZDGNBVGY3TQ", "MFRGGZDF"} { // 8, 8, 5 byte
		if ValidSecret(bad) {
			t.Errorf("secret pendek diterima: %q", bad)
		}
	}
	for _, good := range []string{"GEZDGNBVGY3TQOJQ", "gezd gnbv-gy3t qojq", rfcSecret} { // 10, 10, 20 byte
		if !ValidSecret(good) {
			t.Errorf("secret sah ditolak: %q", good)
		}
	}
}
