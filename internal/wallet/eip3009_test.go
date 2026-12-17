package wallet_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/wallet"
)

// The expected values were produced a second way, outside this code: Foundry v1.10.1
// `cast wallet sign --data --from-file typed.json` with the same key and the typed data below, and
// `cast keccak <purchase ID>` for the nonce.
func TestEIP3009_KnownVector(t *testing.T) {
	const (
		wantFrom      = "0x185a0A9AB995C1Be192B0B9AFA354e1c823197fE"
		wantNonce     = "0x91dcb60b70750123736b3c5bbd3eab01317a965ff7290b9ec90977d8fd97bf11"
		wantDigest    = "0x16cef9fd86f1c5041903b60170cdf16f1fdbe083cea426220806ee91a923b105"
		wantSignature = "0x3811dd3fad1a237a7bb254b00f228663634a416cb3ee497a7984e6b3ac4236a755e5d233cd617685e165fdfac40d8e4f2261c0ced6903b72ffda24f63b917d1e1c"
	)
	purchaseID := uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-5c6d7e8f9a0b")
	priv, from := testKey("allowance a1.6 signing vector")
	if from != wantFrom {
		t.Fatalf("test key address %s, want %s", from, wantFrom)
	}
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress(mockUSDC)}
	a := wallet.Authorization{
		From: common.HexToAddress(from), To: common.HexToAddress(payee),
		Value: 1_500_000, ValidAfter: 0, ValidBefore: 1_800_000_060, Nonce: wallet.Nonce(purchaseID),
	}
	if got := "0x" + hex.EncodeToString(a.Nonce[:]); got != wantNonce {
		t.Fatalf("nonce %s, want %s", got, wantNonce)
	}
	digest := dom.Digest(a)
	if got := "0x" + hex.EncodeToString(digest[:]); got != wantDigest {
		t.Fatalf("digest %s, want %s", got, wantDigest)
	}
	k, err := crypto.ToECDSA(priv)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(digest[:], k)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	if got := "0x" + hex.EncodeToString(sig); got != wantSignature {
		t.Fatalf("signature %s, want %s", got, wantSignature)
	}
}

func TestEIP3009_DigestChangesWithEveryField(t *testing.T) {
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress(mockUSDC)}
	base := wallet.Authorization{From: common.HexToAddress(payee), To: common.HexToAddress(payee), Value: 1, ValidBefore: 9, Nonce: wallet.Nonce(purchase(1))}
	seen := map[[32]byte]string{dom.Digest(base): "base"}
	check := func(name string, d [32]byte) {
		t.Helper()
		if prev, dup := seen[d]; dup {
			t.Fatalf("%s hashes like %s", name, prev)
		}
		seen[d] = name
	}
	a := base
	a.From = common.HexToAddress(mockUSDC)
	check("from", dom.Digest(a))
	a = base
	a.To = common.HexToAddress(mockUSDC)
	check("to", dom.Digest(a))
	a = base
	a.Value = 2
	check("value", dom.Digest(a))
	a = base
	a.ValidAfter = 1
	check("validAfter", dom.Digest(a))
	a = base
	a.ValidBefore = 10
	check("validBefore", dom.Digest(a))
	a = base
	a.Nonce = wallet.Nonce(purchase(2))
	check("nonce", dom.Digest(a))
	d := dom
	d.ChainID = 1
	check("chain", d.Digest(base))
	d = dom
	d.Version = "3"
	check("version", d.Digest(base))
	d = dom
	d.Contract = common.HexToAddress(payee)
	check("contract", d.Digest(base))
}

func TestPackTransferWithAuthorization_UsesTheTokenSelector(t *testing.T) {
	data, err := wallet.PackTransferWithAuthorization(wallet.Authorization{}, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(data[:4]) != "e3ee160e" || len(data) != 4+9*32 {
		t.Fatalf("calldata starts %x, length %d", data[:4], len(data))
	}
	if _, err := wallet.PackTransferWithAuthorization(wallet.Authorization{}, make([]byte, 64)); err == nil {
		t.Fatal("a 64-byte signature was packed")
	}
}

// ADR 0100: the typed data an owner's wallet signs hashes, the standard way, to the digest the token checks.
func TestTypedData_StandardHashEqualsDigest(t *testing.T) {
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress(mockUSDC)}
	_, from := testKey("typed data")
	a := wallet.NewAuthorization(common.HexToAddress(from), common.HexToAddress(payee), 1_500_000, uuid.New())
	a.ValidBefore = 1_800_000_300
	raw, err := json.Marshal(dom.TypedData(a))
	if err != nil {
		t.Fatal(err)
	}
	var td apitypes.TypedData
	if err := json.Unmarshal(raw, &td); err != nil {
		t.Fatal(err)
	}
	hash, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		t.Fatal(err)
	}
	if want := dom.Digest(a); !bytes.Equal(hash, want[:]) {
		t.Fatalf("standard hash %x, digest %x", hash, want)
	}
	if td.PrimaryType != "TransferWithAuthorization" || td.Message["validBefore"] != "1800000300" || td.Message["to"] != payee {
		t.Fatalf("typed data %s", raw)
	}
}

func signedAuthorization(t *testing.T) (wallet.Domain, wallet.Authorization, []byte) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress(mockUSDC)}
	a := wallet.NewAuthorization(crypto.PubkeyToAddress(key.PublicKey), common.HexToAddress(payee), 1_500_000, uuid.New())
	a.ValidBefore = 1_800_000_300
	digest := dom.Digest(a)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		t.Fatal(err)
	}
	return dom, a, sig
}

func TestVerify_AcceptsEitherVForm(t *testing.T) {
	dom, a, sig := signedAuthorization(t)
	high := bytes.Clone(sig)
	high[64] += 27
	for name, s := range map[string][]byte{"v 0/1": sig, "v 27/28": high} {
		got, ok := dom.Verify(a, s)
		if !ok || !bytes.Equal(got, high) {
			t.Errorf("%s: ok %v, normalized %x, want %x", name, ok, got, high)
		}
	}
}

func TestVerify_RefusesHighSWrongKeyAndBadLength(t *testing.T) {
	dom, a, sig := signedAuthorization(t)
	// The same signature with s' = N - s and v flipped still recovers the wallet, but the token refuses a high s.
	n := crypto.S256().Params().N
	malleated := bytes.Clone(sig)
	copy(malleated[32:64], common.LeftPadBytes(new(big.Int).Sub(n, new(big.Int).SetBytes(sig[32:64])).Bytes(), 32))
	malleated[64] ^= 1
	digest := dom.Digest(a)
	if pub, err := crypto.SigToPub(digest[:], malleated); err != nil || crypto.PubkeyToAddress(*pub) != a.From {
		t.Fatalf("control: the malleated signature does not recover the wallet: %v", err)
	}
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherSig, err := crypto.Sign(digest[:], otherKey)
	if err != nil {
		t.Fatal(err)
	}
	badV := bytes.Clone(sig)
	badV[64] = 29
	for name, s := range map[string][]byte{
		"high s":    malleated,
		"wrong key": otherSig,
		"short":     sig[:64],
		"long":      append(bytes.Clone(sig), 0),
		"bad v":     badV,
		"empty":     nil,
	} {
		if _, ok := dom.Verify(a, s); ok {
			t.Errorf("%s: verified", name)
		}
	}
	changed := a
	changed.Value++
	if _, ok := dom.Verify(changed, sig); ok {
		t.Error("a signature over another amount verified")
	}
}

func TestNewAuthorization_FixedParts(t *testing.T) {
	id := uuid.New()
	from, to := common.HexToAddress("0x01"), common.HexToAddress(payee)
	a := wallet.NewAuthorization(from, to, 42, id)
	if a.From != from || a.To != to || a.Value != 42 || a.Nonce != wallet.Nonce(id) || a.ValidAfter != 0 || a.ValidBefore != 0 {
		t.Fatalf("authorization %+v", a)
	}
}
