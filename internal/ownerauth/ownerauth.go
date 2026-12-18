// Package ownerauth: login pemilik (password argon2id + TOTP), sesi pemilik, dan batas percobaan per IP.
package ownerauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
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

// Verify mencocokkan password dengan hash ter-encode. Hash rusak -> false.
func Verify(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var version int
	if n, err := fmt.Sscanf(parts[2], "v=%d", &version); n != 1 || err != nil || version != argon2.Version {
		return false
	}
	var m, t uint32
	var p uint8
	if n, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); n != 3 || err != nil {
		return false
	}
	// Batas waras supaya hash rusak tidak menghabiskan memori/CPU.
	if m == 0 || m > 1<<20 || t == 0 || t > 20 || p == 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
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

// Auth menyimpan sesi pemilik dan catatan percobaan gagal.
// shortcut: sesi in-memory, login ulang setelah restart; simpan ke SQLite bila perlu
type Auth struct {
	hash string
	key  []byte // kosong bila secret TOTP rusak: login selalu gagal
	now  func() time.Time

	mu       sync.Mutex
	sessions map[string]time.Time   // hash ID sesi -> kedaluwarsa
	attempts map[string][]time.Time // IP -> waktu percobaan dalam jendela
	lastStep int64                  // langkah TOTP terakhir yang terpakai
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
	at, err := a.reserve(ip)
	if err != nil {
		return err
	}
	if !Verify(a.hash, password) {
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
	at, err := a.reserve(ip)
	if err != nil {
		return "", err
	}
	pwOK := Verify(a.hash, password) // selalu dihitung: waktu tidak membocorkan faktor mana yang salah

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
