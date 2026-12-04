package account

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"  Some.One+tag@Example.COM ": "some.one+tag@example.com",
		"a@b.co":                      "a@b.co",
		"o'neil@mail.example.org":     "o'neil@mail.example.org",
		"x@xn--bcher-kva.xn--p1ai":    "x@xn--bcher-kva.xn--p1ai",
	} {
		if got, err := NormalizeEmail(in); err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", "a", "a@", "@b.com", "a@b", "a@@b.com", "a@b@c.com", "a b@c.com", "a\n@c.com", ".a@b.com", "a.@b.com",
		"a..b@c.com", "a@-b.com", "a@b-.com", "a@b..com", "a@b.com.", "a@b.c", "a@1.2.3.4", "Name <a@b.com>",
		"é@b.com", "a@exámple.com", "K@b.com", strings.Repeat("a", 65) + "@b.com", "a@" + strings.Repeat("b.", 130) + "com",
	} {
		if got, err := NormalizeEmail(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	for _, bad := range []string{"short", "password123", "aaaaaaaaaaaa", "someone@example.com", strings.Repeat("a1", 65)} {
		if CheckPassword(bad, "someone@example.com") == "" {
			t.Errorf("%q accepted", bad)
		}
	}
	if msg := CheckPassword("correct horse battery", "someone@example.com"); msg != "" {
		t.Error(msg)
	}
}

func TestHasher(t *testing.T) {
	h, ctx := NewHasher(2), context.Background()
	a, err := h.Hash(ctx, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := h.Hash(ctx, "correct horse battery"); a == b {
		t.Error("hashes are not salted")
	}
	if ok, err := h.Verify(ctx, "correct horse battery", a); !ok || err != nil {
		t.Error("right password refused", err)
	}
	if ok, _ := h.Verify(ctx, "wrong horse battery", a); ok {
		t.Error("wrong password accepted")
	}
	if ok, err := h.Verify(ctx, "anything at all", ""); ok || err != nil {
		t.Error("missing account must simply not match", err)
	}
}

func TestVault(t *testing.T) {
	v, err := NewVault(strings.Repeat("11", 32), strings.Repeat("22", 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed := v.Seal("a@b.com")
	if bytes.Contains(sealed, []byte("a@b.com")) {
		t.Fatal("plaintext stored")
	}
	if got, err := v.Open(sealed, v.Index("a@b.com")); err != nil || got != "a@b.com" {
		t.Fatal(got, err)
	}
	if _, err := v.Open(sealed, v.Index("c@d.com")); err == nil {
		t.Error("ciphertext accepted under another account")
	}
	for _, k := range []string{"", "zz", strings.Repeat("11", 16)} {
		if _, err := NewVault(k, strings.Repeat("22", 32)); err == nil {
			t.Errorf("key %q accepted", k)
		}
	}
}
