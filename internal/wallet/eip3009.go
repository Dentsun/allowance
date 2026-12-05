package wallet

import (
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
