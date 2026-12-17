// Package ownersign stands in for an owner's own wallet in tests: it signs EIP-712 typed data as a browser wallet's
// eth_signTypedData_v4 does. Callers generate their keys with crypto.GenerateKey; it is never given a real one.
package ownersign

import (
	"crypto/ecdsa"
	"encoding/json"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
)

// SignTypedData hashes typedData the standard way and signs it with key. It returns "0x" and 65 bytes of hex with v
// 27 or 28.
func SignTypedData(key *ecdsa.PrivateKey, typedData []byte) (string, error) {
	var td apitypes.TypedData
	if err := json.Unmarshal(typedData, &td); err != nil {
		return "", err
	}
	hash, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		return "", err
	}
	sig, err := crypto.Sign(hash, key)
	if err != nil {
		return "", err
	}
	sig[64] += 27
	return hexutil.Encode(sig), nil
}
