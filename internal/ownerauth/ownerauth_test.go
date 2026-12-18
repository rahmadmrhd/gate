package ownerauth

import (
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
