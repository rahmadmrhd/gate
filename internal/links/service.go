// Package links berisi aturan bisnis link akses dan sesi: buat, tukar,
// otorisasi, dan cabut. Semua penolakan akses dilebur menjadi ErrDenied
// supaya penolakan tidak membocorkan alasan (port mati, project beda, dll).
package links

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"devgate/internal/store"
	"devgate/internal/token"
)

const (
	linkTTL       = 24 * time.Hour // umur link dan batas atas umur sesi
	ownerTokenTTL = 60 * time.Second
)

// ErrDenied adalah satu-satunya error untuk semua penolakan akses.
var ErrDenied = errors.New("links: akses ditolak")

// ErrUnavailable dikembalikan saat membuat link untuk port yang tidak boleh
// dibagikan atau tidak sedang melayani project terbaca.
var ErrUnavailable = errors.New("links: port tidak tersedia")

// Probe mengembalikan project (folder kerja penuh) yang sedang melayani port.
// ok=false bila port mati, tidak bind ke 127.0.0.1, atau cwd tak terbaca.
type Probe func(ctx context.Context, port int) (project string, ok bool)

// Service memegang aturan link dan sesi.
type Service struct {
	st          *store.Store
	probe       Probe
	portAllowed func(int) bool
	now         func() time.Time
}

// New membuat Service. now diinjeksi supaya tes bisa memakai jam palsu.
func New(st *store.Store, probe Probe, portAllowed func(int) bool, now func() time.Time) *Service {
	return &Service{st: st, probe: probe, portAllowed: portAllowed, now: now}
}

// create membuat link baru setelah memastikan port boleh dan sedang melayani project.
func (s *Service) create(ctx context.Context, port int, label, kind string, tokenTTL time.Duration) (string, store.Link, error) {
	if !s.portAllowed(port) {
		return "", store.Link{}, ErrUnavailable
	}
	project, ok := s.probe(ctx, port)
	if !ok || project == "" {
		return "", store.Link{}, ErrUnavailable
	}
	tok, err := token.New()
	if err != nil {
		return "", store.Link{}, err
	}
	now := s.now()
	l := store.Link{
		Port: port, Project: project, Label: label, Kind: kind,
		CreatedAt: now, ExpiresAt: now.Add(linkTTL), TokenExpiresAt: now.Add(tokenTTL),
	}
	id, err := s.st.InsertLink(ctx, l, token.Hash(tok))
	if err != nil {
		return "", store.Link{}, err
	}
	l.ID = id
	return tok, l, nil
}

// CreateShare membuat link bagikan 24 jam; token-nya berlaku selama link.
func (s *Service) CreateShare(ctx context.Context, port int, label string) (string, store.Link, error) {
	return s.create(ctx, port, label, "share", linkTTL)
}

// CreateOwner membuat link pemilik: token berlaku 60 detik dan sekali pakai.
func (s *Service) CreateOwner(ctx context.Context, port int) (string, error) {
	tok, _, err := s.create(ctx, port, "", "owner", ownerTokenTTL)
	return tok, err
}

// sameProject memastikan port masih melayani project yang sama dengan link.
func (s *Service) sameProject(ctx context.Context, l store.Link) bool {
	project, ok := s.probe(ctx, l.Port)
	return ok && project == l.Project
}

// Exchange menukar token jadi sesi baru. Semua kegagalan menjadi ErrDenied.
func (s *Service) Exchange(ctx context.Context, port int, tok string) (string, time.Time, error) {
	return s.ExchangeWithSession(ctx, port, tok, "")
}

// ExchangeWithSession seperti Exchange, tetapi bila cur (cookie akses yang dibawa request) adalah sesi sah
// milik link yang sama dengan token, TIDAK dibuat sesi baru: sid kosong dan err nil, pemanggil cukup
// mengalihkan ke URL bersih. Cookie yang ada tidak diperpanjang, jadi umur sesi tak pernah melewati link.
// Ini menjaga batas sesi per link (maxSessionsPerLink) dari habis oleh pengunjung yang membuka link
// bagikan berulang kali.
func (s *Service) ExchangeWithSession(ctx context.Context, port int, tok, cur string) (string, time.Time, error) {
	now := s.now()
	if !s.portAllowed(port) { // lapis tambahan bila daftar blokir berubah setelah link dibuat
		return "", time.Time{}, ErrDenied
	}
	l, err := s.st.RedeemToken(ctx, token.Hash(tok), port, now)
	if err != nil || !s.sameProject(ctx, l) {
		return "", time.Time{}, ErrDenied
	}
	if cur != "" {
		if cl, err := s.st.LinkBySession(ctx, token.Hash(cur), now); err == nil && cl.ID == l.ID {
			return "", time.Time{}, nil
		}
	}
	sid, err := token.New()
	if err != nil {
		return "", time.Time{}, ErrDenied
	}
	exp := now.Add(linkTTL)
	if l.ExpiresAt.Before(exp) {
		exp = l.ExpiresAt
	}
	if err := s.st.InsertSession(ctx, l.ID, token.Hash(sid), exp); err != nil {
		return "", time.Time{}, ErrDenied
	}
	return sid, exp, nil
}

// Authorize nil bila sesi valid untuk port ini dan port masih melayani project yang sama.
func (s *Service) Authorize(ctx context.Context, port int, sessionID string) error {
	if !s.portAllowed(port) {
		return ErrDenied
	}
	l, err := s.st.LinkBySession(ctx, token.Hash(sessionID), s.now())
	if err != nil || l.Port != port || !s.sameProject(ctx, l) {
		return ErrDenied
	}
	return nil
}

// KnownToken: tok adalah token Gate yang pernah diterbitkan (apa pun statusnya sekarang). Galat database
// dikembalikan apa adanya: pemanggil TIDAK boleh menganggapnya "bukan token Gate" (itu meloloskan request
// yang membawa token), melainkan menolak request.
func (s *Service) KnownToken(ctx context.Context, tok string) (bool, error) {
	return s.st.TokenKnown(ctx, token.Hash(tok))
}

// Revoke mencabut satu link.
func (s *Service) Revoke(ctx context.Context, id int64) error {
	return s.st.Revoke(ctx, id, s.now())
}

// RevokeAll mencabut semua link (share dan owner) pada satu port.
func (s *Service) RevokeAll(ctx context.Context, port int) error {
	return s.st.RevokeByPort(ctx, port, s.now())
}

// RevokeProject mencabut link pada satu port yang dibuat untuk project di folder dir (cwd persis atau di
// bawahnya; juga jalur dir setelah symlink diselesaikan, karena cwd proses selalu jalur nyata). Link project lain
// di port yang sama tidak tersentuh. Mengembalikan jumlah link yang dicabut (0 bila project tak punya link).
func (s *Service) RevokeProject(ctx context.Context, port int, dir string) (int64, error) {
	dirs := []string{dir}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		dirs = append(dirs, real)
	}
	var total int64
	for _, d := range dirs {
		n, err := s.st.RevokeByPortAndProject(ctx, port, d, s.now())
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// ListShare mendaftar link bagikan yang masih aktif.
func (s *Service) ListShare(ctx context.Context) ([]store.Link, error) {
	return s.st.ListActiveShare(ctx, s.now())
}
