package main

import (
	"bytes"
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devgate/internal/store"
)

func TestRevokeAllRevokesLinksAndSessions(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gate.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	id, err := st.InsertLink(ctx, store.Link{Port: 3000, Project: "/p", Kind: "share",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), TokenExpiresAt: now.Add(time.Hour)}, "hash-link")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertSession(ctx, id, "hash-sesi", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkBySession(ctx, "hash-sesi", now); err != nil {
		t.Fatalf("sesi harus sah sebelum dicabut: %v", err)
	}
	st.Close()

	var out bytes.Buffer
	if err := revokeAll(db, now, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "database: "+db+"\n") || !strings.Contains(out.String(), "1 link dicabut, 1 sesi aktif") {
		t.Fatalf("keluaran: %q", out.String())
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.LinkBySession(ctx, "hash-sesi", now); err == nil {
		t.Fatal("sesi harus tak berlaku setelah revoke-all")
	}
	// Dijalankan lagi: tidak ada yang tersisa.
	out.Reset()
	st.Close()
	if err := revokeAll(db, now, &out); err != nil || !strings.Contains(out.String(), "0 link dicabut, 0 sesi aktif") {
		t.Fatalf("ulang: %v %q", err, out.String())
	}
}

// O1: database tidak ada -> galat (exit non-nol di main) dan TIDAK membuat berkas database kosong.
func TestRevokeAllMissingDBFailsWithoutCreating(t *testing.T) {
	db := filepath.Join(t.TempDir(), "tidak-ada.db")
	var out bytes.Buffer
	err := revokeAll(db, time.Now(), &out)
	if err == nil || !strings.Contains(err.Error(), "database tidak ditemukan") || !strings.Contains(err.Error(), db) {
		t.Fatalf("harus galat menyebut path absolut: %v", err)
	}
	if _, serr := os.Stat(db); !errors.Is(serr, iofs.ErrNotExist) {
		t.Fatalf("database kosong tidak boleh dibuat: %v", serr)
	}
	if out.Len() != 0 {
		t.Fatalf("tak boleh mencetak sukses: %q", out.String())
	}
}

// Path relatif dicetak absolut.
func TestRevokeAllPrintsAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
	var out bytes.Buffer
	if err := revokeAll("gate.db", time.Now(), &out); err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.Abs("gate.db"); !strings.Contains(out.String(), "database: "+want+"\n") {
		t.Fatalf("path absolut tidak tercetak: %q", out.String())
	}
}
