package token

import "testing"

func TestTokenUniqueAndHashStable(t *testing.T) {
	a, err := New()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := New()
	if a == b {
		t.Fatal("token harus unik")
	}
	if len(a) != 43 { // 32 byte base64url tanpa padding
		t.Errorf("panjang token %d, mau 43", len(a))
	}
	if Hash(a) != Hash(a) || Hash(a) == Hash(b) || len(Hash(a)) != 64 {
		t.Error("hash tidak stabil atau salah panjang")
	}
	if Hash("abc") != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Error("hash bukan SHA-256 hex")
	}
}
