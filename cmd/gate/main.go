// Command gate: auth service untuk membuka server dev.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"devgate/internal/ownerauth"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "pemakaian: gate serve|hash-password|totp-setup")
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
	case "serve":
		fmt.Fprintf(os.Stderr, "gate %s: belum diimplementasi\n", os.Args[1])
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
