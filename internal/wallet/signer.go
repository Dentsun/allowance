package wallet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
)

// Key is a freshly generated wallet key.
type Key struct {
	Private []byte // 32 bytes; only for sealing, never stored or logged in the clear
	Address string // EIP-55 checksummed
}

// NewKey generates a secp256k1 key.
func NewKey() (Key, error) {
	k, err := crypto.GenerateKey()
	if err != nil {
		return Key{}, err
	}
	return Key{Private: crypto.FromECDSA(k), Address: crypto.PubkeyToAddress(k.PublicKey).Hex()}, nil
}

func keyAAD(ref string) []byte { return []byte("wallet_keys:" + ref) }

// SealKey encrypts a private key for the wallet_keys row with this ref.
func SealKey(ks Keystore, ref string, private []byte) ([]byte, error) {
	return ks.Seal(private, keyAAD(ref))
}

// OpenKey is the reverse of SealKey: it returns the private key sealed for the ref. It is for tests that must know a
// wallet key to prove it never leaks.
func OpenKey(ks Keystore, ref string, sealed []byte) ([]byte, error) {
	return ks.Open(sealed, keyAAD(ref))
}

// Signer signs with the wallet key behind a reference. It takes a digest, not typed data: the EIP-712 hashing
// belongs to the caller, and a hardware module can implement the same call.
type Signer interface {
	// SignHash returns the 65-byte signature (R, S, V with V 0 or 1) of the digest.
	SignHash(ctx context.Context, ref string, digest [32]byte) ([]byte, error)
}

// SealedKeyLoader returns the sealed key stored under a ref.
type SealedKeyLoader func(ctx context.Context, ref string) ([]byte, error)

type softwareSigner struct {
	ks   Keystore
	load SealedKeyLoader
}

// NewSoftwareSigner opens the key for each call and drops it again; nothing is cached in memory.
func NewSoftwareSigner(ks Keystore, load SealedKeyLoader) Signer { return softwareSigner{ks, load} }

func (s softwareSigner) SignHash(ctx context.Context, ref string, digest [32]byte) ([]byte, error) {
	sealed, err := s.load(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("wallet: load key: %w", err)
	}
	raw, err := s.ks.Open(sealed, keyAAD(ref))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	priv, err := crypto.ToECDSA(raw)
	if err != nil {
		return nil, fmt.Errorf("wallet: stored key is not a secp256k1 key")
	}
	return crypto.Sign(digest[:], priv)
}

type keySigner struct{ key *ecdsa.PrivateKey }

// NewKeySigner signs every digest with one key held in memory, whatever the ref: for the faucet pool, whose key comes
// from the environment and not from a sealed wallet row (ADR 0055). Chain.SignAuthorization still checks that the key
// is the authorization's From.
func NewKeySigner(key *ecdsa.PrivateKey) Signer { return keySigner{key} }

func (s keySigner) SignHash(_ context.Context, _ string, digest [32]byte) ([]byte, error) {
	return crypto.Sign(digest[:], s.key)
}

// ErrOwnerSigns is a request to sign for an owner-held wallet: the gateway holds no key for it, and only the payment
// signature the owner sent can pay from it (ADR 0099).
var ErrOwnerSigns = errors.New("wallet: the owner signs for this wallet; the gateway holds no key")

// ErrProviderUnavailable is a custody provider that did not answer, timed out or answered with an error or a malformed
// reply (ADR 0102). Errors wrapping it carry only the operation and a status code, never the provider's own text; a
// payment it stops declines with a retryable reason.
var ErrProviderUnavailable = errors.New("wallet: the custody provider did not answer")

// KeyRef is an agent's stored key reference, or the empty one an owner-held wallet has, which the routing signer refuses.
func KeyRef(ref *string) string {
	if ref == nil {
		return ""
	}
	return *ref
}

type routingSigner struct {
	gateway   Signer
	providers map[string]Signer
}

// NewRoutingSigner routes each call by its reference (ADR 0099): <provider>:<account> to that provider's signer, an
// empty reference to ErrOwnerSigns, and any other to gateway, the software signer of the sealed wallet keys.
func NewRoutingSigner(gateway Signer, providers map[string]Signer) Signer {
	return routingSigner{gateway, providers}
}

func (s routingSigner) SignHash(ctx context.Context, ref string, digest [32]byte) ([]byte, error) {
	if ref == "" {
		return nil, ErrOwnerSigns
	}
	provider, _, ok := strings.Cut(ref, ":")
	if !ok {
		return s.gateway.SignHash(ctx, ref, digest)
	}
	p, found := s.providers[provider]
	if !found {
		return nil, fmt.Errorf("wallet: no signer for provider %q", provider)
	}
	return p.SignHash(ctx, ref, digest)
}
