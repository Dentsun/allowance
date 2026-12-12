package wallet

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/x402"
)

const (
	balanceTTL = 5 * time.Second
	// maxSignedWindow caps how long a signed payment stays valid, whatever the seller asks for.
	maxSignedWindow = 60
)

// abiJSON holds the few token functions the gateway uses. transferWithAuthorization is here for the seller side.
const abiJSON = `[
 {"type":"function","name":"name","stateMutability":"view","inputs":[],"outputs":[{"type":"string"}]},
 {"type":"function","name":"version","stateMutability":"view","inputs":[],"outputs":[{"type":"string"}]},
 {"type":"function","name":"balanceOf","stateMutability":"view","inputs":[{"name":"owner","type":"address"}],"outputs":[{"type":"uint256"}]},
 {"type":"function","name":"authorizationState","stateMutability":"view","inputs":[{"name":"authorizer","type":"address"},{"name":"nonce","type":"bytes32"}],"outputs":[{"type":"bool"}]},
 {"type":"function","name":"transferWithAuthorization","stateMutability":"nonpayable","inputs":[
  {"name":"from","type":"address"},{"name":"to","type":"address"},{"name":"value","type":"uint256"},
  {"name":"validAfter","type":"uint256"},{"name":"validBefore","type":"uint256"},{"name":"nonce","type":"bytes32"},
  {"name":"v","type":"uint8"},{"name":"r","type":"bytes32"},{"name":"s","type":"bytes32"}],"outputs":[]}
]`

var parsedABI = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		panic(err)
	}
	return a
}()

// ErrUnsupportedRequirements means the seller's option is not one this wallet signs.
var ErrUnsupportedRequirements = errors.New("wallet: payment option is not supported")

// Backend is the part of an Ethereum client the wallet needs. *ethclient.Client satisfies it.
type Backend interface {
	CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error)
	ChainID(ctx context.Context) (*big.Int, error)
}

// Chain is the gateway's one chain and one token: balances, the signing domain and x402 signing for every
// agent wallet. It implements budget.BalanceReader.
type Chain struct {
	backend Backend
	chainID int64
	token   common.Address
	clock   clock.Clock
	signer  Signer

	mu     sync.Mutex
	domain *Domain
	gen    uint64 // raised by Invalidate, so a read that began before it is not cached
	cache  map[common.Address]cachedBalance
}

type cachedBalance struct {
	micros int64
	at     time.Time
}

// NewChain returns a Chain for one token on one chain.
func NewChain(b Backend, chainID int64, token common.Address, clk clock.Clock, signer Signer) *Chain {
	return &Chain{backend: b, chainID: chainID, token: token, clock: clk, signer: signer, cache: map[common.Address]cachedBalance{}}
}

// ErrWrongChain means the node is on another chain than the configured one.
var ErrWrongChain = errors.New("wallet: wrong chain")

// CheckChainID asks the node for its chain ID and compares it with the configured one: a different chain is an error
// wrapping ErrWrongChain, a node that cannot be read is any other error.
func (c *Chain) CheckChainID(ctx context.Context) error {
	id, err := c.backend.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("wallet: read chain ID: %w", withoutURL(err))
	}
	if !id.IsInt64() || id.Int64() != c.chainID {
		return fmt.Errorf("%w: node is on chain %s, configured chain is %d", ErrWrongChain, id, c.chainID)
	}
	return nil
}

// Domain returns the token's EIP-712 domain, read from the token on first use and checked against the node's chain ID.
func (c *Chain) Domain(ctx context.Context) (Domain, error) {
	c.mu.Lock()
	cached := c.domain
	c.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	if err := c.CheckChainID(ctx); err != nil {
		return Domain{}, err
	}
	d := Domain{ChainID: c.chainID, Contract: c.token}
	var err error
	if d.Name, err = c.callString(ctx, "name"); err != nil {
		return Domain{}, err
	}
	if d.Version, err = c.callString(ctx, "version"); err != nil {
		return Domain{}, err
	}
	c.mu.Lock()
	c.domain = &d
	c.mu.Unlock()
	return d, nil
}

func (c *Chain) callString(ctx context.Context, method string) (string, error) {
	out, err := c.call(ctx, method)
	if err != nil {
		return "", err
	}
	var s string
	if err := parsedABI.UnpackIntoInterface(&s, method, out); err != nil {
		return "", fmt.Errorf("wallet: read token %s: %w", method, err)
	}
	return s, nil
}

func (c *Chain) call(ctx context.Context, method string, args ...any) ([]byte, error) {
	data, err := parsedABI.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	out, err := c.backend.CallContract(ctx, ethereum.CallMsg{To: &c.token, Data: data}, nil)
	if err != nil {
		return nil, fmt.Errorf("wallet: token %s: %w", method, withoutURL(err))
	}
	return out, nil
}

// withoutURL drops the request URL that go-ethereum's HTTP transport puts in its errors: a provider API key sits in it.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// Balance returns the token balance of a wallet in micros, cached for 5 seconds. Errors are not cached.
func (c *Chain) Balance(ctx context.Context, address string) (int64, error) {
	if !common.IsHexAddress(address) {
		return 0, errors.New("wallet: not a hex address")
	}
	addr := common.HexToAddress(address)
	c.mu.Lock()
	hit, ok := c.cache[addr]
	gen := c.gen
	c.mu.Unlock()
	if ok && c.clock.Now().Sub(hit.at) < balanceTTL {
		return hit.micros, nil
	}
	out, err := c.call(ctx, "balanceOf", addr)
	if err != nil {
		return 0, err
	}
	var bal *big.Int
	if err := parsedABI.UnpackIntoInterface(&bal, "balanceOf", out); err != nil || bal == nil {
		return 0, errors.New("wallet: unreadable balanceOf reply")
	}
	if !bal.IsInt64() {
		return 0, errors.New("wallet: balance does not fit in 64 bits")
	}
	c.mu.Lock()
	if c.gen == gen {
		c.cache[addr] = cachedBalance{micros: bal.Int64(), at: c.clock.Now()}
	}
	c.mu.Unlock()
	return bal.Int64(), nil
}

// AuthorizationUsed asks the token whether the wallet's authorization with this nonce has been spent. It is
// never cached: it is the answer that settles a payment whose outcome is unknown.
func (c *Chain) AuthorizationUsed(ctx context.Context, from string, nonce [32]byte) (bool, error) {
	if !common.IsHexAddress(from) {
		return false, errors.New("wallet: not a hex address")
	}
	out, err := c.call(ctx, "authorizationState", common.HexToAddress(from), nonce)
	if err != nil {
		return false, err
	}
	var used bool
	if err := parsedABI.UnpackIntoInterface(&used, "authorizationState", out); err != nil {
		return false, errors.New("wallet: unreadable authorizationState reply")
	}
	return used, nil
}

// Invalidate drops the cached balance of a wallet. Call it when money has moved, so a reservation that was just
// committed is not counted against a balance that has not dropped yet (ADR 0015).
func (c *Chain) Invalidate(address string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	delete(c.cache, common.HexToAddress(address))
}

// SignX402 signs the seller's option from the wallet behind ref (whose address is from) for one purchase.
// The window is now to now plus the option's timeout, at most 60 seconds; validAfter is 0 because the token
// needs validAfter below the block time and a clock difference must not make the payment early.
func (c *Chain) SignX402(ctx context.Context, ref, from string, req x402.Requirements, purchaseID uuid.UUID) (x402.ExactEVMPayload, error) {
	a, err := c.authorization(from, req, purchaseID)
	if err != nil {
		return x402.ExactEVMPayload{}, err
	}
	sig, err := c.SignAuthorization(ctx, ref, a)
	if err != nil {
		return x402.ExactEVMPayload{}, err
	}
	return x402.ExactEVMPayload{Signature: "0x" + common.Bytes2Hex(sig), Authorization: a.Wire()}, nil
}

// SignAuthorization signs a with the wallet key behind ref, which must be the key of a.From. It returns 65 bytes
// with v 27 or 28, the form the token's ecrecover takes.
func (c *Chain) SignAuthorization(ctx context.Context, ref string, a Authorization) ([]byte, error) {
	dom, err := c.Domain(ctx)
	if err != nil {
		return nil, err
	}
	digest := dom.Digest(a)
	sig, err := c.signer.SignHash(ctx, ref, digest)
	if err != nil {
		return nil, fmt.Errorf("wallet: sign: %w", err)
	}
	if len(sig) != 65 {
		return nil, errors.New("wallet: signer returned a signature of the wrong length")
	}
	if sig[64] > 1 {
		return nil, errors.New("wallet: signer returned v other than 0 or 1")
	}
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub) != a.From {
		return nil, errors.New("wallet: the key behind the reference is not the wallet's key")
	}
	out := make([]byte, 65)
	copy(out, sig)
	out[64] += 27
	return out, nil
}

func (c *Chain) authorization(from string, req x402.Requirements, purchaseID uuid.UUID) (Authorization, error) {
	unsupported := func(why string) (Authorization, error) {
		return Authorization{}, fmt.Errorf("%w: %s", ErrUnsupportedRequirements, why)
	}
	if purchaseID == uuid.Nil || !common.IsHexAddress(from) {
		return Authorization{}, errors.New("wallet: a purchase ID and a hex wallet address are required")
	}
	switch {
	case req.Scheme != x402.SchemeExact:
		return unsupported("scheme")
	case req.Network != x402.Network(c.chainID):
		return unsupported("network")
	case !strings.EqualFold(req.Asset, c.token.Hex()):
		return unsupported("asset")
	case !common.IsHexAddress(req.PayTo) || common.HexToAddress(req.PayTo) == (common.Address{}):
		return unsupported("payee")
	case req.MaxTimeoutSeconds <= 0:
		return unsupported("timeout")
	}
	amount, err := req.AmountMicro()
	if err != nil {
		return unsupported("amount")
	}
	now := c.clock.Now().Unix()
	return Authorization{
		From:        common.HexToAddress(from),
		To:          common.HexToAddress(req.PayTo),
		Value:       amount,
		ValidBefore: uint64(now) + uint64(min(req.MaxTimeoutSeconds, maxSignedWindow)), //nolint:gosec // now is positive
		Nonce:       Nonce(purchaseID),
	}, nil
}

// PackTransferWithAuthorization builds the calldata for the token's transferWithAuthorization from a 65-byte
// signature with v 27 or 28. A seller or facilitator sends it; the gateway itself never does.
func PackTransferWithAuthorization(a Authorization, signature []byte) ([]byte, error) {
	if len(signature) != 65 {
		return nil, errors.New("wallet: signature must be 65 bytes")
	}
	var r, s [32]byte
	copy(r[:], signature[:32])
	copy(s[:], signature[32:64])
	return parsedABI.Pack("transferWithAuthorization", a.From, a.To, big.NewInt(a.Value),
		new(big.Int).SetUint64(a.ValidAfter), new(big.Int).SetUint64(a.ValidBefore), a.Nonce, signature[64], r, s)
}
