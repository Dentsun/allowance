package agents_test

import (
	"crypto/sha256"
	"regexp"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/agents"
)

var keyShape = regexp.MustCompile(`^alw_[0-9A-Za-z]{43}$`)

func TestNewKey_ShapeHashAndPrefix(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		k, err := agents.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		if !keyShape.MatchString(k.Plain) {
			t.Fatalf("key %q is not alw_ plus 43 base62 characters", k.Plain)
		}
		if k.Prefix != k.Plain[:8] {
			t.Errorf("prefix %q, want %q", k.Prefix, k.Plain[:8])
		}
		if want := sha256.Sum256([]byte(k.Plain)); string(k.Hash) != string(want[:]) {
			t.Error("hash is not the SHA-256 of the key")
		}
		if seen[k.Plain] {
			t.Fatal("two keys were equal")
		}
		seen[k.Plain] = true
	}
}

func TestHashKey_RejectsWrongShapeBeforeHashing(t *testing.T) {
	for _, in := range []string{"", "alw_", "alw_short", "xyz_" + string(make([]byte, 43)), "alw_" + string(make([]byte, 5000))} {
		if _, ok := agents.HashKey(in); ok {
			t.Errorf("HashKey(%.12q) accepted a malformed key", in)
		}
	}
	k, _ := agents.NewKey()
	if h, ok := agents.HashKey(k.Plain); !ok || string(h) != string(k.Hash) {
		t.Error("a real key did not hash to its stored hash")
	}
}

func TestNormalizeHost(t *testing.T) {
	ok := map[string]string{"Shop.Example.COM": "shop.example.com", " seller ": "seller", "a-b.example": "a-b.example", "x402.example.org": "x402.example.org"}
	for in, want := range ok {
		if got, err := agents.NormalizeHost(in); err != nil || got != want {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "host:8080", "https://host", "host/path", "user@host", "ho st", "-host", "host-", "a..b", "[::1]", "127.0.0.1", "10.0.0.1", "169.254.169.254", "2130706433", "0x7f.0.0.1", "0x7f.0.0.0x1", "0x", "münchen.example", ".host", "host.", "h?x", "h#x"} {
		if got, err := agents.NormalizeHost(in); err == nil {
			t.Errorf("NormalizeHost(%q) = %q, want an error", in, got)
		}
	}
}

func TestNormalizeCategory(t *testing.T) {
	if got, err := agents.NormalizeCategory(" Gambling "); err != nil || got != "gambling" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, in := range []string{"", "  ", "a\nb"} {
		if _, err := agents.NormalizeCategory(in); err == nil {
			t.Errorf("NormalizeCategory(%q) accepted", in)
		}
	}
}

func TestNormalizeName(t *testing.T) {
	if got, err := agents.NormalizeName("  Scout 1 "); err != nil || got != "Scout 1" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, in := range []string{"", "   ", "a\tb", string(make([]byte, 1)), strings.Repeat("x", 101)} {
		if _, err := agents.NormalizeName(in); err == nil {
			t.Errorf("NormalizeName(%.12q) accepted", in)
		}
	}
	if _, err := agents.NormalizeName(strings.Repeat("é", 100)); err != nil {
		t.Errorf("100 characters of 2 bytes each was refused: %v", err)
	}
}
