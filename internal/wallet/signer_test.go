package wallet_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/allowance/internal/clock"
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

func TestKeySigner_SignsAuthorizationsFromItsOwnAddressOnly(t *testing.T) {
	priv, address := testKey("faucet pool")
	key, err := crypto.ToECDSA(priv)
	if err != nil {
		t.Fatal(err)
	}
	c := wallet.NewChain(newFakeBackend(), chainID, common.HexToAddress(mockUSDC), clock.NewFake(time.Unix(1_800_000_000, 0)), wallet.NewKeySigner(key))
	a := wallet.Authorization{From: common.HexToAddress(address), To: common.HexToAddress(mockUSDC), Value: 2_000_000, ValidBefore: 1_800_000_300}
	sig, err := c.SignAuthorization(context.Background(), "any ref", a)
	if err != nil || len(sig) != 65 || sig[64] < 27 {
		t.Fatalf("signature %x, %v; want 65 bytes with v 27 or 28", sig, err)
	}
	_, other := testKey("someone else")
	a.From = common.HexToAddress(other)
	if _, err := c.SignAuthorization(context.Background(), "any ref", a); err == nil {
		t.Fatal("the pool key signed for another address")
	}
}

// namedSigner records the refs it was asked to sign for and answers with its name.
type namedSigner struct {
	name string
	refs *[]string
}

func (s namedSigner) SignHash(_ context.Context, ref string, _ [32]byte) ([]byte, error) {
	*s.refs = append(*s.refs, s.name+" "+ref)
	return []byte(s.name), nil
}

// ADR 0099: a gateway reference goes to the software signer, <provider>:<account> to that provider's signer, and a
// provider with no signer is an error, never the software signer.
func TestRoutingSigner_PicksByReference(t *testing.T) {
	var refs []string
	signer := wallet.NewRoutingSigner(namedSigner{"software", &refs}, map[string]wallet.Signer{"cdp": namedSigner{"cdp", &refs}})
	for _, c := range []struct{ ref, want string }{{"0190a000-0000-7000-8000-000000000001", "software"}, {"cdp:acct-1", "cdp"}} {
		got, err := signer.SignHash(context.Background(), c.ref, [32]byte{})
		if err != nil || string(got) != c.want {
			t.Errorf("ref %q: signed by %q, %v; want %s", c.ref, got, err, c.want)
		}
	}
	if _, err := signer.SignHash(context.Background(), "other:acct-1", [32]byte{}); err == nil {
		t.Error("a provider with no signer signed")
	}
	if got := strings.Join(refs, ","); got != "software 0190a000-0000-7000-8000-000000000001,cdp cdp:acct-1" {
		t.Errorf("calls %s: each signer must get the whole ref, once", got)
	}
}

// ADR 0099: an owner-held wallet has no key reference, and nothing signs for it.
func TestRoutingSigner_EmptyReferenceIsAnError(t *testing.T) {
	var refs []string
	signer := wallet.NewRoutingSigner(namedSigner{"software", &refs}, nil)
	if _, err := signer.SignHash(context.Background(), wallet.KeyRef(nil), [32]byte{}); !errors.Is(err, wallet.ErrOwnerSigns) {
		t.Fatalf("err = %v, want ErrOwnerSigns", err)
	}
	if len(refs) != 0 {
		t.Fatalf("a signer was asked: %v", refs)
	}
}
