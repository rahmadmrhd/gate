package main

import (
	"bytes"
	"context"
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
	if !strings.HasPrefix(out.String(), "1 link dicabut") {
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
	if err := revokeAll(db, now, &out); err != nil || !strings.HasPrefix(out.String(), "0 link dicabut") {
		t.Fatalf("ulang: %v %q", err, out.String())
	}
}
