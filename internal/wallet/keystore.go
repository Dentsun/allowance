// Package wallet holds the agent wallets' keys: sealed storage behind Keystore and signing behind Signer,
// so an HSM can replace the software versions without touching callers.
package wallet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

const minMasterKeyLen = 32

// Keystore seals and opens secrets. The aad is bound into the ciphertext, so a sealed value copied to another
// row (another ref, another owner and key) fails to open.
type Keystore interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

type aesKeystore struct{ gcm cipher.AEAD }

// NewKeystore returns an AES-256-GCM Keystore whose key is derived from the master key and a purpose label.
// Distinct purposes get distinct keys, so a value sealed for one use never opens for another. Each Seal
// uses a fresh random 12-byte nonce and returns nonce followed by ciphertext.
func NewKeystore(masterKey []byte, purpose string) (Keystore, error) {
	if len(masterKey) < minMasterKeyLen {
		return nil, fmt.Errorf("wallet: the master key must be at least %d bytes", minMasterKeyLen)
	}
	key, err := hkdf.Key(sha256.New, masterKey, nil, "allowance keystore v1: "+purpose, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return aesKeystore{gcm}, nil
}

func (k aesKeystore) Seal(plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, k.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return k.gcm.Seal(nonce, nonce, plaintext, aad), nil
}

func (k aesKeystore) Open(sealed, aad []byte) ([]byte, error) {
	n := k.gcm.NonceSize()
	if len(sealed) < n+k.gcm.Overhead() {
		return nil, errors.New("wallet: sealed value is too short")
	}
	plain, err := k.gcm.Open(nil, sealed[:n], sealed[n:], aad)
	if err != nil {
		return nil, errors.New("wallet: cannot open the sealed value") // never the library text
	}
	return plain, nil
}
