package store

import (
	"context"
	"errors"
	"testing"
)

func TestCustomCRUD(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	a, err := s.AddCustom(ctx, "app", "dev tunnel", "npm run dev -- --host")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.AddCustom(ctx, "app", "seed", "php artisan db:seed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCustom(ctx, "lain", "x", "echo"); err != nil {
		t.Fatal(err)
	}
	if a == b || a == 0 {
		t.Fatalf("id: %d %d", a, b)
	}
	ls, err := s.ListCustom(ctx, "app")
	if err != nil || len(ls) != 2 || ls[0].ID != a || ls[1].Name != "seed" || ls[0].Project != "app" {
		t.Fatalf("list: %+v %v", ls, err)
	}
	if ls, _ := s.ListCustom(ctx, "kosong"); len(ls) != 0 {
		t.Fatalf("harus kosong: %+v", ls)
	}
	if err := s.UpdateCustom(ctx, a, "baru", "echo baru"); err != nil {
		t.Fatal(err)
	}
	c, err := s.CustomByID(ctx, a)
	if err != nil || c.Name != "baru" || c.Command != "echo baru" || c.Project != "app" {
		t.Fatalf("by id: %+v %v", c, err)
	}
	if err := s.DeleteCustom(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CustomByID(ctx, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setelah hapus: %v", err)
	}
	if ls, _ := s.ListCustom(ctx, "app"); len(ls) != 1 || ls[0].ID != b {
		t.Fatalf("sisa: %+v", ls)
	}
}

func TestCustomNotFound(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.UpdateCustom(ctx, 99, "a", "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update: %v", err)
	}
	if err := s.DeleteCustom(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.CustomByID(ctx, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("by id: %v", err)
	}
}
