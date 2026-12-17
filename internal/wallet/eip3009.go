package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/x402"
)

var (
	domainTypeHash = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	// Matches the typehash in contracts/src/MockUSDC.sol and in Circle's FiatToken.
	transferTypeHash = crypto.Keccak256Hash([]byte("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"))
)

// Domain is the token's EIP-712 domain. It is read from the token, never taken from a seller.
type Domain struct {
	Name     string
	Version  string
	ChainID  int64
	Contract common.Address
}

// Authorization is an EIP-3009 transferWithAuthorization message. Value is in token base units (micros).
type Authorization struct {
	From, To    common.Address
	Value       int64
	ValidAfter  uint64
	ValidBefore uint64
	Nonce       [32]byte
}

// Nonce is keccak256 of the purchase ID's canonical text (36 lower-case characters), so a retry of one purchase
// signs the same nonce and the token refuses the second use (ADR 0016).
func Nonce(purchaseID uuid.UUID) [32]byte { return crypto.Keccak256Hash([]byte(purchaseID.String())) }

// Digest is the EIP-712 hash that gets signed: keccak256(0x1901 || domainSeparator || structHash).
func (d Domain) Digest(a Authorization) [32]byte {
	separator := crypto.Keccak256(
		domainTypeHash[:],
		crypto.Keccak256([]byte(d.Name)),
		crypto.Keccak256([]byte(d.Version)),
		math.U256Bytes(big.NewInt(d.ChainID)),
		common.LeftPadBytes(d.Contract[:], 32),
	)
	structHash := crypto.Keccak256(
		transferTypeHash[:],
		common.LeftPadBytes(a.From[:], 32),
		common.LeftPadBytes(a.To[:], 32),
		math.U256Bytes(big.NewInt(a.Value)),
		math.U256Bytes(new(big.Int).SetUint64(a.ValidAfter)),
		math.U256Bytes(new(big.Int).SetUint64(a.ValidBefore)),
		a.Nonce[:],
	)
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, separator, structHash)
}

// NewAuthorization is the fixed parts of a payment: the wallet, the payee, the amount and the purchase's nonce, with
// both valid times 0. The caller sets ValidBefore.
func NewAuthorization(from, to common.Address, value int64, purchaseID uuid.UUID) Authorization {
	return Authorization{From: from, To: to, Value: value, Nonce: Nonce(purchaseID)}
}

// TypedData is EIP-712 typed data, the JSON a wallet's eth_signTypedData_v4 takes.
type TypedData struct {
	Types       map[string][]TypedField `json:"types"`
	PrimaryType string                  `json:"primaryType"`
	Domain      TypedDomain             `json:"domain"`
	Message     TypedMessage            `json:"message"`
}

// TypedField is one field of an EIP-712 type.
type TypedField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// TypedDomain is the domain of TypedData.
type TypedDomain struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	ChainID           int64  `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
}

// TypedMessage is a TransferWithAuthorization message, with numbers as decimal strings.
type TypedMessage struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	ValidAfter  string `json:"validAfter"`
	ValidBefore string `json:"validBefore"`
	Nonce       string `json:"nonce"`
}

// TypedData is a as the typed data a wallet signs. Its fields keep the order of domainTypeHash and transferTypeHash:
// another order hashes to another digest.
func (d Domain) TypedData(a Authorization) TypedData {
	w := a.Wire()
	return TypedData{
		Types: map[string][]TypedField{
			"EIP712Domain": {{"name", "string"}, {"version", "string"}, {"chainId", "uint256"}, {"verifyingContract", "address"}},
			"TransferWithAuthorization": {{"from", "address"}, {"to", "address"}, {"value", "uint256"},
				{"validAfter", "uint256"}, {"validBefore", "uint256"}, {"nonce", "bytes32"}},
		},
		PrimaryType: "TransferWithAuthorization",
		Domain:      TypedDomain{Name: d.Name, Version: d.Version, ChainID: d.ChainID, VerifyingContract: d.Contract.Hex()},
		Message:     TypedMessage(w),
	}
}

// Verify reports whether sig is a's signature by a.From in this domain, in the form the token takes: 65 bytes, v 0, 1,
// 27 or 28, and s in the lower half of the curve order (the token reverts on a high s). It returns the signature with v
// 27 or 28, the form the token's ecrecover needs.
func (d Domain) Verify(a Authorization, sig []byte) ([]byte, bool) {
	if len(sig) != 65 {
		return nil, false
	}
	out := bytes.Clone(sig)
	if out[64] >= 27 {
		out[64] -= 27
	}
	if !crypto.ValidateSignatureValues(out[64], new(big.Int).SetBytes(out[:32]), new(big.Int).SetBytes(out[32:64]), true) {
		return nil, false
	}
	digest := d.Digest(a)
	pub, err := crypto.SigToPub(digest[:], out)
	if err != nil || crypto.PubkeyToAddress(*pub) != a.From {
		return nil, false
	}
	out[64] += 27
	return out, true
}

// Wire returns the x402 form of the message.
func (a Authorization) Wire() x402.Authorization {
	return x402.Authorization{
		From:        a.From.Hex(),
		To:          a.To.Hex(),
		Value:       strconv.FormatInt(a.Value, 10),
		ValidAfter:  strconv.FormatUint(a.ValidAfter, 10),
		ValidBefore: strconv.FormatUint(a.ValidBefore, 10),
		Nonce:       "0x" + common.Bytes2Hex(a.Nonce[:]),
	}
}

// ParseAuthorization reads the x402 form back, for a seller. Every field is checked: it is untrusted input.
func ParseAuthorization(w x402.Authorization) (Authorization, error) {
	var a Authorization
	if !common.IsHexAddress(w.From) || !common.IsHexAddress(w.To) {
		return a, errors.New("wallet: authorization address is not a hex address")
	}
	a.From, a.To = common.HexToAddress(w.From), common.HexToAddress(w.To)
	var err error
	if a.Value, err = strconv.ParseInt(w.Value, 10, 64); err != nil || a.Value < 0 {
		return a, errors.New("wallet: authorization value is not a non-negative 64-bit number")
	}
	if a.ValidAfter, err = strconv.ParseUint(w.ValidAfter, 10, 64); err != nil {
		return a, errors.New("wallet: authorization validAfter is not a number")
	}
	if a.ValidBefore, err = strconv.ParseUint(w.ValidBefore, 10, 64); err != nil {
		return a, errors.New("wallet: authorization validBefore is not a number")
	}
	nonce := strings.TrimPrefix(w.Nonce, "0x")
	if len(nonce) != 64 || nonce == w.Nonce || !isHex(nonce) {
		return a, fmt.Errorf("wallet: authorization nonce is not 0x and 32 bytes of hex")
	}
	copy(a.Nonce[:], common.Hex2Bytes(nonce))
	return a, nil
}

func isHex(s string) bool { return strings.Trim(strings.ToLower(s), "0123456789abcdef") == "" }
