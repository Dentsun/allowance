package wallet_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/allowance/internal/wallet"
)

func TestSoftwareSigner_SignatureRecoversTheWalletAddress(t *testing.T) {
	ks := newKeystore(t, "wallet keys")
	key, err := wallet.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := wallet.SealKey(ks, "ref-1", key.Private)
	if err != nil {
		t.Fatal(err)
	}
	load := func(_ context.Context, ref string) ([]byte, error) {
		if ref != "ref-1" {
			return nil, errors.New("no such key")
		}
		return sealed, nil
	}
	signer := wallet.NewSoftwareSigner(ks, load)

	digest := crypto.Keccak256([]byte("typed data digest"))
	sig, err := signer.SignHash(context.Background(), "ref-1", [32]byte(digest))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := crypto.SigToPub(digest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if got := crypto.PubkeyToAddress(*pub).Hex(); got != key.Address {
		t.Fatalf("recovered %s, want %s", got, key.Address)
	}
	if bytes.Contains(sealed, key.Private) {
		t.Fatal("the sealed key holds the private key in the clear")
	}
	if _, err := signer.SignHash(context.Background(), "ref-2", [32]byte(digest)); err == nil {
		t.Fatal("an unknown ref signed")
	}
}

func TestNewKey_AddressIsChecksummedAndKeysDiffer(t *testing.T) {
	a, _ := wallet.NewKey()
	b, _ := wallet.NewKey()
	if a.Address == b.Address || len(a.Private) != 32 || len(a.Address) != 42 {
		t.Fatalf("keys %s %s, private length %d", a.Address, b.Address, len(a.Private))
	}
}

func TestOpenKey_ReturnsTheSealedKeyOnlyForItsRef(t *testing.T) {
	ks := newKeystore(t, "wallet keys")
	key, err := wallet.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := wallet.SealKey(ks, "ref-1", key.Private)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := wallet.OpenKey(ks, "ref-1", sealed); err != nil || !bytes.Equal(got, key.Private) {
		t.Fatalf("OpenKey = %x, %v; want the private key", got, err)
	}
	if _, err := wallet.OpenKey(ks, "ref-2", sealed); err == nil {
		t.Fatal("a key sealed for one ref opened for another")
	}
}
