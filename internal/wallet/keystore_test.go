package wallet_test

import (
	"bytes"
	"testing"

	"github.com/Dentsun/allowance/internal/wallet"
)

var master = bytes.Repeat([]byte("m"), 32) //nolint:gosec // test value

func newKeystore(t *testing.T, purpose string) wallet.Keystore {
	t.Helper()
	ks, err := wallet.NewKeystore(master, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

func TestKeystore_RoundTrip(t *testing.T) {
	ks := newKeystore(t, "test")
	plain := []byte("a secret value")
	sealed, err := ks.Seal(plain, []byte("ref-1"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("the ciphertext holds the plaintext")
	}
	got, err := ks.Open(sealed, []byte("ref-1"))
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestKeystore_NonceIsRandom(t *testing.T) {
	ks := newKeystore(t, "test")
	a, _ := ks.Seal([]byte("x"), nil)
	b, _ := ks.Seal([]byte("x"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same plaintext are identical")
	}
}

func TestKeystore_RejectsTamperingWrongAADAndOtherPurpose(t *testing.T) {
	ks := newKeystore(t, "test")
	sealed, _ := ks.Seal([]byte("a secret value"), []byte("ref-1"))

	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	if _, err := ks.Open(flipped, []byte("ref-1")); err == nil {
		t.Error("a flipped bit was accepted")
	}
	if _, err := ks.Open(sealed, []byte("ref-2")); err == nil {
		t.Error("another row's AAD was accepted")
	}
	if _, err := newKeystore(t, "other").Open(sealed, []byte("ref-1")); err == nil {
		t.Error("a keystore for another purpose opened it")
	}
	if _, err := ks.Open(sealed[:5], []byte("ref-1")); err == nil {
		t.Error("a truncated ciphertext was accepted")
	}
}

func TestNewKeystore_RejectsShortMasterKey(t *testing.T) {
	if _, err := wallet.NewKeystore(bytes.Repeat([]byte("m"), 31), "test"); err == nil {
		t.Fatal("a 31-byte master key was accepted")
	}
}
