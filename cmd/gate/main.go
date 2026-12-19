// Command gate: auth service untuk membuka server dev.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"devgate/internal/config"
	"devgate/internal/discover"
	"devgate/internal/links"
	"devgate/internal/ownerauth"
	"devgate/internal/runner"
	"devgate/internal/store"
	"devgate/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "pemakaian: gate serve|revoke-all|hash-password|totp-setup")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "hash-password":
		if err := hashPassword(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "gate hash-password:", err)
			os.Exit(1)
		}
		return
	case "totp-setup":
		if err := totpSetup(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "gate totp-setup:", err)
			os.Exit(1)
		}
		return
	case "revoke-all":
		if err := revokeAllCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "gate revoke-all:", err)
			os.Exit(1)
		}
		return
	case "serve":
		if err := serve(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "gate serve:", err)
			os.Exit(1)
		}
		return
	default:
		fmt.Fprintf(os.Stderr, "subcommand tidak dikenal: %s\n", os.Args[1])
	}
	os.Exit(2)
}

// hashPassword membaca satu baris password dari in dan mencetak hash argon2id satu baris.
func hashPassword(in *os.File, out io.Writer) error {
	if fi, err := in.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprint(os.Stderr, "Password: ")
		// Matikan echo lewat stty bila ada; gagal pun tidak apa-apa (hanya tampil di layar).
		off := exec.Command("stty", "-echo")
		off.Stdin = in
		if off.Run() == nil {
			defer func() {
				on := exec.Command("stty", "echo")
				on.Stdin = in
				_ = on.Run()
				fmt.Fprintln(os.Stderr)
			}()
		}
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" {
		return errors.New("password kosong")
	}
	h, err := ownerauth.HashPassword(pw)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, h)
	return err
}

// totpSetup membuat secret TOTP baru (20 byte acak, base32) dan mencetak secret serta URI otpauth.
func totpSetup(out io.Writer) error {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	fmt.Fprintf(out, "secret: %s\n", secret)
	fmt.Fprintf(out, "uri: otpauth://totp/Gate?secret=%s&issuer=Gate\n", secret)
	return nil
}

// revokeAllCmd: `gate revoke-all -config PATH` mencabut semua link dan sesi (dipakai saat upgrade nama cookie
// akses). Jalankan saat gate berhenti; database SQLite dibuka hanya untuk perintah ini.
func revokeAllCmd(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("revoke-all", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path file config JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return errors.New("flag -config wajib diisi")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	return revokeAll(cfg.DBPath, time.Now(), out)
}

// revokeAll mencabut semua link di database yang SUDAH ADA (tidak pernah membuat database kosong: path salah
// harus galat, bukan diam-diam "berhasil"), lalu mencetak path absolut yang dipakai dan jumlah yang terdampak.
func revokeAll(dbPath string, now time.Time, out io.Writer) error {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		if errors.Is(err, iofs.ErrNotExist) {
			return fmt.Errorf("database tidak ditemukan: %s (periksa db_path di config; tidak ada yang dicabut)", abs)
		}
		return err
	}
	st, err := store.Open(abs)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	sessions, err := st.ActiveSessions(ctx, now)
	if err != nil {
		return err
	}
	links, err := st.RevokeAllLinks(ctx, now)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "database: %s\n%d link dicabut, %d sesi aktif tak berlaku lagi\n", abs, links, sessions)
	return nil
}

// serve merangkai config, store, link, dan auth, lalu melayani satu http.Server
// yang memilih handler berdasarkan X-Forwarded-Host.
func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path file config JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cfgPath == "" {
		return errors.New("flag -config wajib diisi")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	svc := links.New(st, discover.Lookup, cfg.PortAllowed, time.Now)
	auth := ownerauth.New(cfg.PasswordHash, cfg.TOTPSecret, time.Now).WithStepStore(st)
	run := runner.New(cfg.MaxRunning, discover.Scan, st, cfg.PortMin, cfg.PortMax,
		func(p int) bool { return !cfg.PortAllowed(p) })
	handler := web.Dispatch(cfg, web.Gate(cfg, auth, svc, discover.Scan, run, st), web.DevHost(cfg, svc))

	// Konteks dasar dibatalkan saat shutdown supaya stream log (SSE) ikut berhenti.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	purgeDone := make(chan struct{})
	go func() { defer close(purgeDone); purgeLoop(ctx, st) }()
	defer func() { stop(); <-purgeDone }() // tunggu goroutine purge selesai sebelum store ditutup
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	fmt.Fprintln(os.Stderr, "gate: mendengarkan di", cfg.Listen)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	cancelBase()
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutCtx)
	run.StopAll() // hentikan semua proses project sebelum keluar
	return err
}

// purger adalah bagian store.Store untuk pembersihan berkala.
type purger interface {
	PurgeExpired(ctx context.Context, now time.Time) (int64, error)
}

// purgeLoop menghapus sesi dan link kedaluwarsa saat start lalu tiap jam, sampai ctx batal.
func purgeLoop(ctx context.Context, st purger) {
	purge := func() {
		n, err := st.PurgeExpired(ctx, time.Now())
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Warn("purge kedaluwarsa gagal", "err", err)
			}
		case n > 0:
			slog.Info("purge kedaluwarsa", "baris", n)
		}
	}
	purge()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			purge()
		}
	}
}
