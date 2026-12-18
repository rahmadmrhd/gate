// Package ownerauth: login pemilik (password argon2id + TOTP), sesi pemilik, dan batas percobaan per IP.
package ownerauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"devgate/internal/token"

	"golang.org/x/crypto/argon2"
)

var (
	// ErrRateLimited: IP sudah terlalu sering gagal; coba lagi nanti.
	ErrRateLimited = errors.New("terlalu banyak percobaan")
	// ErrBadCredentials: password atau kode salah (sengaja tidak dibedakan).
	ErrBadCredentials = errors.New("kredensial salah")
)

const (
	maxFailures   = 5
	failureWindow = 15 * time.Minute
	sessionTTL    = 24 * time.Hour
	totpStep      = 30 // detik

	// Parameter argon2id: 32 MiB, 3 putaran, 2 thread; cukup untuk VPS kecil.
	argonMem     = 32 * 1024
	argonTime    = 3
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

var (
	// loginSlots membatasi verifikasi argon2 dari Login publik yang jalan bersamaan (tiap satu ~32 MiB),
	// supaya banjir login tidak menghabiskan memori/CPU VPS.
	loginSlots = make(chan struct{}, 2)
	// ownerSlots: slot terpisah untuk CheckPassword (pemilik yang sudah login, mis. ubah custom command),
	// supaya banjir login publik tidak ikut memblokir pemilik, dan sebaliknya.
	ownerSlots = make(chan struct{}, 1)
	// slotWait: lama menunggu slot sebelum menyerah dengan ErrRateLimited (var supaya bisa dipercepat di tes).
	slotWait = 2 * time.Second
)

// acquireSlot menunggu slot verifikasi argon2; false bila tidak dapat dalam slotWait.
func acquireSlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	tm := time.NewTimer(slotWait)
	defer tm.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-tm.C:
		return false
	}
}

// verifyLimited menjalankan Verify di bawah batas slot; ok=false bila slot tidak didapat.
func verifyLimited(slots chan struct{}, hash, pw string) (match, ok bool) {
	if !acquireSlot(slots) {
		return false, false
	}
	defer func() { <-slots }()
	return Verify(hash, pw), true
}

// LimitKey menyeragamkan IP untuk batas percobaan: IPv4 apa adanya, IPv6 dipotong ke prefix /64
// (satu pengguna IPv6 biasa memegang seluruh /64, jadi per-alamat mudah dilewati). Bukan IP -> apa adanya.
func LimitKey(ip string) string {
	p := net.ParseIP(ip)
	if p == nil {
		return ip
	}
	if v4 := p.To4(); v4 != nil {
		if strings.Contains(ip, ":") { // bentuk ::ffff:a.b.c.d disamakan dengan IPv4 biasa
			return v4.String()
		}
		return ip
	}
	return p.Mask(net.CIDRMask(64, 128)).String()
}

// HashPassword membuat hash argon2id ter-encode (format PHC):
// $argon2id$v=19$m=...,t=...,p=...$salt$hash
func HashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMem, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMem, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

const (
	minHashSalt = 8  // byte; argon2 menganjurkan >= 8 (RFC 9106 menyarankan 16)
	minHashKey  = 16 // byte keluaran hash
)

// parseHash menguraikan hash PHC argon2id dan memeriksa bentuk serta batas parameternya dengan ketat
// (tanpa sisa karakter), tanpa menghitung argon2.
func parseHash(hash string) (m, t uint32, p uint8, salt, want []byte, ok bool) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return
	}
	if parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return
	}
	// Persis "m=<n>,t=<n>,p=<n>": sisa karakter (mis. "p=2,extra") membuat hash ditolak.
	kv := strings.Split(parts[3], ",")
	if len(kv) != 3 {
		return
	}
	num := func(s, key string, bits int) (uint64, bool) {
		v, found := strings.CutPrefix(s, key+"=")
		if !found || v == "" {
			return 0, false
		}
		n, err := strconv.ParseUint(v, 10, bits)
		return n, err == nil
	}
	mm, ok1 := num(kv[0], "m", 32)
	tt, ok2 := num(kv[1], "t", 32)
	pp, ok3 := num(kv[2], "p", 8)
	if !ok1 || !ok2 || !ok3 {
		return
	}
	// Batas waras supaya hash rusak tidak menghabiskan memori/CPU.
	if mm == 0 || mm > 1<<20 || tt == 0 || tt > 20 || pp == 0 {
		return
	}
	enc := base64.RawStdEncoding.Strict()
	var err error
	if salt, err = enc.DecodeString(parts[4]); err != nil || len(salt) < minHashSalt {
		return
	}
	if want, err = enc.DecodeString(parts[5]); err != nil || len(want) < minHashKey {
		return
	}
	return uint32(mm), uint32(tt), uint8(pp), salt, want, true
}

// ValidHash: hash berformat argon2id yang sah dengan parameter dalam batas (tanpa menghitung argon2).
func ValidHash(hash string) bool {
	_, _, _, _, _, ok := parseHash(hash)
	return ok
}

// minSecretBytes: panjang minimum secret TOTP (80 bit; 16 karakter base32 = 10 byte).
const minSecretBytes = 10

// ValidSecret: secret TOTP base32 yang bisa dibaca dan cukup panjang (>= 10 byte).
func ValidSecret(s string) bool {
	key, ok := decodeSecret(s)
	return ok && len(key) >= minSecretBytes
}

// Verify mencocokkan password dengan hash ter-encode. Hash rusak -> false.
func Verify(hash, pw string) bool {
	m, t, p, salt, want, ok := parseHash(hash)
	if !ok {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// decodeSecret membaca secret base32 (huruf besar/kecil, spasi, dan padding diabaikan).
func decodeSecret(s string) ([]byte, bool) {
	s = strings.ToUpper(strings.NewReplacer(" ", "", "-", "", "=", "").Replace(s))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil || len(key) == 0 {
		return nil, false
	}
	return key, true
}

// hotp: RFC 4226, 6 digit, HMAC-SHA1.
func hotp(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", bin%1_000_000)
}

func stepOf(t time.Time) int64 { return t.Unix() / totpStep }

// TOTPCode menghitung kode TOTP 6 digit (RFC 6238, SHA-1, 30 detik). Secret rusak -> "".
func TOTPCode(secretBase32 string, t time.Time) string {
	key, ok := decodeSecret(secretBase32)
	if !ok || t.Unix() < 0 {
		return ""
	}
	return hotp(key, uint64(stepOf(t)))
}

// StepStore menyimpan langkah TOTP terakhir yang terpakai, supaya anti-replay tahan restart.
type StepStore interface {
	LastTOTPStep(ctx context.Context) (int64, error)
	SetLastTOTPStep(ctx context.Context, step int64) error
}

const stepStoreTimeout = 3 * time.Second

// Auth menyimpan sesi pemilik dan catatan percobaan gagal.
// shortcut: sesi in-memory, login ulang setelah restart; simpan ke SQLite bila perlu
type Auth struct {
	hash string
	key  []byte // kosong bila secret TOTP rusak: login selalu gagal
	now  func() time.Time

	mu        sync.Mutex
	sessions  map[string]time.Time   // hash ID sesi -> kedaluwarsa
	attempts  map[string][]time.Time // IP -> waktu percobaan dalam jendela
	lastStep  int64                  // langkah TOTP terakhir yang terpakai
	steps     StepStore              // opsional; nil = hanya di memori
	lastSweep time.Time              // terakhir attempts dibersihkan
}

// WithStepStore memasang penyimpanan langkah TOTP dan memuat langkah terakhir darinya.
// Galat muat dianggap -1 (dicatat); galat simpan saat login hanya dicatat.
func (a *Auth) WithStepStore(s StepStore) *Auth {
	if s == nil {
		return a
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepStoreTimeout)
	defer cancel()
	step, err := s.LastTOTPStep(ctx)
	if err != nil {
		slog.Warn("ownerauth: gagal memuat langkah TOTP terakhir", "err", err)
		step = -1
	}
	// Langkah tersimpan yang jauh di depan jam sekarang (jam VPS pernah melompat maju, atau data rusak) akan
	// menolak semua kode sampai waktu menyusul: abaikan. Toleransi +1 = kode dari langkah depan yang sah.
	if cur := stepOf(a.now()); step > cur+1 {
		slog.Warn("ownerauth: langkah TOTP tersimpan lebih maju dari jam sekarang, diabaikan",
			"tersimpan", step, "sekarang", cur)
		step = -1
	}
	a.mu.Lock()
	a.steps = s
	a.lastStep = step
	a.mu.Unlock()
	return a
}

// New membuat Auth. Secret TOTP yang rusak/kosong membuat Login selalu gagal (tidak pernah turun ke password saja).
func New(hash, totpSecret string, now func() time.Time) *Auth {
	key, _ := decodeSecret(totpSecret)
	return &Auth{
		hash:     hash,
		key:      key,
		now:      now,
		sessions: map[string]time.Time{},
		attempts: map[string][]time.Time{},
		lastStep: -1,
	}
}

// reserve mencatat satu percobaan untuk ip sebelum verifikasi (supaya percobaan paralel
// tetap terhitung) dan mengembalikan waktunya, atau ErrRateLimited bila sudah penuh.
func (a *Auth) reserve(ip string) (time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	// Buang entri yang jendelanya sudah habis supaya map tidak tumbuh tanpa batas.
	if d := now.Sub(a.lastSweep); d >= time.Minute || (len(a.attempts) > 1000 && d >= time.Second) {
		for k, list := range a.attempts {
			if len(list) == 0 || now.Sub(list[len(list)-1]) >= failureWindow {
				delete(a.attempts, k)
			}
		}
		a.lastSweep = now
	}
	recent := a.attempts[ip][:0]
	for _, t := range a.attempts[ip] {
		if now.Sub(t) < failureWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= maxFailures {
		a.attempts[ip] = recent
		return time.Time{}, ErrRateLimited
	}
	a.attempts[ip] = append(recent, now)
	return now, nil
}

// release membatalkan satu percobaan yang ternyata sukses. Wajib dipanggil dengan a.mu terkunci.
func (a *Auth) release(ip string, at time.Time) {
	list := a.attempts[ip]
	for i, t := range list {
		if t.Equal(at) {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(a.attempts, ip)
	} else {
		a.attempts[ip] = list
	}
}

// CheckPassword memverifikasi password saja (step-up custom command). Berbagi batas percobaan per IP dengan Login.
func (a *Auth) CheckPassword(ip, password string) error {
	ip = LimitKey(ip)
	at, err := a.reserve(ip)
	if err != nil {
		return err
	}
	match, ok := verifyLimited(ownerSlots, a.hash, password)
	if !ok { // tidak sempat diverifikasi: bukan kegagalan pengguna, jangan dihitung
		a.mu.Lock()
		a.release(ip, at)
		a.mu.Unlock()
		return ErrRateLimited
	}
	if !match {
		return ErrBadCredentials
	}
	a.mu.Lock()
	a.release(ip, at)
	a.mu.Unlock()
	return nil
}

// Login memeriksa password dan kode TOTP, lalu membuat sesi 24 jam.
// Kegagalan salah satu faktor dihitung ke batas percobaan IP; kode dari langkah yang sudah dipakai ditolak.
func (a *Auth) Login(ip, password, totp string) (string, error) {
	ip = LimitKey(ip)
	at, err := a.reserve(ip)
	if err != nil {
		return "", err
	}
	pwOK, ok := verifyLimited(loginSlots, a.hash, password) // selalu dihitung: waktu tidak membocorkan faktor mana yang salah
	if !ok {
		a.mu.Lock()
		a.release(ip, at)
		a.mu.Unlock()
		return "", ErrRateLimited
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	step, codeOK := a.matchTOTP(totp)
	if !pwOK || !codeOK {
		return "", ErrBadCredentials
	}
	id, err := token.New()
	if err != nil {
		a.release(ip, at)
		return "", err
	}
	a.lastStep = step
	if a.steps != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stepStoreTimeout)
		if err := a.steps.SetLastTOTPStep(ctx, step); err != nil {
			slog.Warn("ownerauth: gagal menyimpan langkah TOTP", "err", err)
		}
		cancel()
	}
	a.release(ip, at)
	now := a.now()
	for h, exp := range a.sessions { // buang sesi kedaluwarsa agar map tidak membengkak
		if !now.Before(exp) {
			delete(a.sessions, h)
		}
	}
	a.sessions[token.Hash(id)] = now.Add(sessionTTL)
	return id, nil
}

// matchTOTP mencari langkah (±1) yang cocok dengan kode dan belum terpakai. Wajib dipanggil dengan a.mu terkunci.
func (a *Auth) matchTOTP(code string) (int64, bool) {
	if len(a.key) == 0 || len(code) != 6 {
		return 0, false
	}
	cur := stepOf(a.now())
	found, ok := int64(0), false
	for s := cur - 1; s <= cur+1; s++ {
		if s < 0 || s <= a.lastStep {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(hotp(a.key, uint64(s))), []byte(code)) == 1 {
			found, ok = s, true
		}
	}
	return found, ok
}

// Valid: sesi ada dan belum kedaluwarsa.
func (a *Auth) Valid(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	h := token.Hash(sessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[h]
	if !ok {
		return false
	}
	if !a.now().Before(exp) {
		delete(a.sessions, h)
		return false
	}
	return true
}

// Logout menghapus sesi.
func (a *Auth) Logout(sessionID string) {
	a.mu.Lock()
	delete(a.sessions, token.Hash(sessionID))
	a.mu.Unlock()
}
