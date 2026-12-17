package wallet_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
	"github.com/Dentsun/allowance/internal/x402"
)

// Chain is the balance reader the rules service takes.
var _ budget.BalanceReader = (*wallet.Chain)(nil)

const (
	mockUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	payee    = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	chainID  = int64(31337)
)

// fakeBackend answers the three token reads the wallet makes.
type fakeBackend struct {
	mu       sync.Mutex
	balance  *big.Int
	err      error
	calls    map[string]int
	chain    int64
	chainErr error
	name     string
	version  string
	lastData []byte
	used     bool
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{balance: big.NewInt(5_000_000), calls: map[string]int{}, chain: chainID, name: "USDC", version: "2"}
}

func (f *fakeBackend) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if msg.To == nil || msg.To.Hex() != mockUSDC {
		return nil, errors.New("call to the wrong contract")
	}
	f.lastData = msg.Data
	str, _ := abi.NewType("string", "", nil)
	num, _ := abi.NewType("uint256", "", nil)
	switch sel := hex.EncodeToString(msg.Data[:4]); sel {
	case "06fdde03":
		f.calls["name"]++
		return abi.Arguments{{Type: str}}.Pack(f.name)
	case "54fd4d50":
		f.calls["version"]++
		return abi.Arguments{{Type: str}}.Pack(f.version)
	case "70a08231":
		f.calls["balanceOf"]++
		return abi.Arguments{{Type: num}}.Pack(f.balance)
	case "e94a0102":
		f.calls["authorizationState"]++
		boolean, _ := abi.NewType("bool", "", nil)
		return abi.Arguments{{Type: boolean}}.Pack(f.used)
	default:
		return nil, errors.New("unexpected selector " + sel)
	}
}

func (f *fakeBackend) ChainID(context.Context) (*big.Int, error) {
	if f.chainErr != nil {
		return nil, f.chainErr
	}
	return big.NewInt(f.chain), nil
}

func (f *fakeBackend) count(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[k]
}

// purchase returns a fixed purchase ID for tests.
func purchase(n byte) uuid.UUID { return uuid.UUID{15: n} }

// testKey derives a throwaway key from a label, so no key literal sits in the repository.
func testKey(label string) (priv []byte, address string) {
	priv = crypto.Keccak256([]byte(label))
	k, _ := crypto.ToECDSA(priv)
	return priv, crypto.PubkeyToAddress(k.PublicKey).Hex()
}

type fixedSigner struct{ priv []byte }

func (s fixedSigner) SignHash(_ context.Context, _ string, d [32]byte) ([]byte, error) {
	k, _ := crypto.ToECDSA(s.priv)
	return crypto.Sign(d[:], k)
}

func newChain(t *testing.T, b wallet.Backend, clk clock.Clock, priv []byte) *wallet.Chain {
	t.Helper()
	return wallet.NewChain(b, chainID, common.HexToAddress(mockUSDC), clk, fixedSigner{priv})
}

func TestBalance_IsCachedForFiveSeconds(t *testing.T) {
	b := newFakeBackend()
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	c := newChain(t, b, clk, nil)
	_, addr := testKey("balance")

	got, err := c.Balance(context.Background(), addr)
	if err != nil || got != 5_000_000 {
		t.Fatalf("Balance = %d, %v", got, err)
	}
	b.balance = big.NewInt(1)
	clk.Advance(4999 * time.Millisecond)
	if got, _ := c.Balance(context.Background(), strings.ToLower(addr)); got != 5_000_000 || b.count("balanceOf") != 1 {
		t.Fatalf("within 5 s: balance %d after %d reads, want the cached 5000000 after 1", got, b.count("balanceOf"))
	}
	clk.Advance(time.Millisecond)
	if got, _ := c.Balance(context.Background(), addr); got != 1 || b.count("balanceOf") != 2 {
		t.Fatalf("at 5 s: balance %d after %d reads, want a fresh 1 after 2", got, b.count("balanceOf"))
	}
}

func TestBalance_InvalidateDropsTheCache(t *testing.T) {
	b := newFakeBackend()
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	_, addr := testKey("invalidate")
	_, _ = c.Balance(context.Background(), addr)
	b.balance = big.NewInt(7)
	c.Invalidate(addr)
	if got, _ := c.Balance(context.Background(), addr); got != 7 {
		t.Fatalf("balance after Invalidate = %d, want 7", got)
	}
}

func TestBalance_ErrorsAreNotCachedAndBadInputIsRefused(t *testing.T) {
	b := newFakeBackend()
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	_, addr := testKey("errors")
	b.err = errors.New("rpc down")
	if _, err := c.Balance(context.Background(), addr); err == nil {
		t.Fatal("a failing node gave a balance")
	}
	b.err = nil
	if got, err := c.Balance(context.Background(), addr); err != nil || got != 5_000_000 {
		t.Fatalf("after recovery: %d, %v", got, err)
	}
	if _, err := c.Balance(context.Background(), "not an address"); err == nil {
		t.Fatal("a malformed address was read")
	}
	b.balance = new(big.Int).Lsh(big.NewInt(1), 70)
	c.Invalidate(addr)
	if _, err := c.Balance(context.Background(), addr); err == nil {
		t.Fatal("a balance past int64 was returned")
	}
}

func TestDomain_ComesFromTheTokenAndIsReadOnce(t *testing.T) {
	b := newFakeBackend()
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	for range 3 {
		d, err := c.Domain(context.Background())
		if err != nil || d.Name != "USDC" || d.Version != "2" || d.ChainID != chainID || d.Contract.Hex() != mockUSDC {
			t.Fatalf("Domain = %+v, %v", d, err)
		}
	}
	if b.count("name") != 1 || b.count("version") != 1 {
		t.Fatalf("domain read %d and %d times, want once each", b.count("name"), b.count("version"))
	}
}

func TestDomain_RefusesANodeOnAnotherChain(t *testing.T) {
	b := newFakeBackend()
	b.chain = 1
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	if _, err := c.Domain(context.Background()); err == nil {
		t.Fatal("a node on chain 1 passed for chain 31337")
	}
}

func TestCheckChainID(t *testing.T) {
	b := newFakeBackend()
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	if err := c.CheckChainID(context.Background()); err != nil {
		t.Fatalf("a node on the configured chain: %v", err)
	}
	b.chain = 1
	err := c.CheckChainID(context.Background())
	if !errors.Is(err, wallet.ErrWrongChain) || !strings.Contains(err.Error(), "chain 1") || !strings.Contains(err.Error(), "31337") {
		t.Fatalf("a node on chain 1: %v, want ErrWrongChain naming both IDs", err)
	}
	b.chainErr = errors.New("connection refused")
	if err := c.CheckChainID(context.Background()); err == nil || errors.Is(err, wallet.ErrWrongChain) {
		t.Fatalf("an unreachable node: %v, want an error that is not ErrWrongChain", err)
	}
}

func requirement(over func(*x402.Requirements)) x402.Requirements {
	r := x402.Requirements{Scheme: "exact", Network: "eip155:31337", Amount: "1500000", Asset: mockUSDC, PayTo: payee, MaxTimeoutSeconds: 300}
	if over != nil {
		over(&r)
	}
	return r
}

func TestSignX402_BuildsTheAuthorization(t *testing.T) {
	priv, from := testKey("signer")
	now := time.Unix(1_800_000_000, 0)
	c := newChain(t, newFakeBackend(), clock.NewFake(now), priv)
	purchaseID := uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-5c6d7e8f9a0b")

	p, err := c.SignX402(context.Background(), "ref", from, requirement(nil), purchaseID)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Authorization
	wantNonce := "0x" + hex.EncodeToString(crypto.Keccak256([]byte(purchaseID.String())))
	if a.From != from || a.To != payee || a.Value != "1500000" || a.ValidAfter != "0" || a.Nonce != wantNonce {
		t.Fatalf("authorization %+v", a)
	}
	if a.ValidBefore != "1800000060" {
		t.Fatalf("validBefore %s: a 300 s option must be capped at now + 60 s", a.ValidBefore)
	}
	auth, err := wallet.ParseAuthorization(a)
	if err != nil {
		t.Fatal(err)
	}
	dom, _ := c.Domain(context.Background())
	digest := dom.Digest(auth)
	sig, err := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
	if err != nil || len(sig) != 65 || (sig[64] != 27 && sig[64] != 28) {
		t.Fatalf("signature %s must be 65 bytes with v 27 or 28", p.Signature)
	}
	sig[64] -= 27
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub).Hex() != from {
		t.Fatalf("signature does not recover the wallet address: %v", err)
	}
}

func TestSignX402_ShortTimeoutIsKept(t *testing.T) {
	priv, from := testKey("signer")
	c := newChain(t, newFakeBackend(), clock.NewFake(time.Unix(1_800_000_000, 0)), priv)
	p, err := c.SignX402(context.Background(), "ref", from, requirement(func(r *x402.Requirements) { r.MaxTimeoutSeconds = 20 }), purchase(1))
	if err != nil || p.Authorization.ValidBefore != "1800000020" {
		t.Fatalf("validBefore %q, %v; want now + 20 s", p.Authorization.ValidBefore, err)
	}
}

func TestSignX402_SameInputsSignTheSameBytes(t *testing.T) {
	priv, from := testKey("signer")
	now := clock.NewFake(time.Unix(1_800_000_000, 0))
	c := newChain(t, newFakeBackend(), now, priv)
	a, _ := c.SignX402(context.Background(), "ref", from, requirement(nil), purchase(1))
	b, _ := c.SignX402(context.Background(), "ref", from, requirement(nil), purchase(1))
	if a != b {
		t.Fatal("a retry of one purchase at the same instant must sign identical bytes")
	}
	other, _ := c.SignX402(context.Background(), "ref", from, requirement(nil), purchase(2))
	if other.Authorization.Nonce == a.Authorization.Nonce {
		t.Fatal("two purchases share a nonce")
	}
}

func TestSignX402_RefusesWhatItCannotSign(t *testing.T) {
	priv, from := testKey("signer")
	c := newChain(t, newFakeBackend(), clock.NewFake(time.Unix(1_800_000_000, 0)), priv)
	for name, over := range map[string]func(*x402.Requirements){
		"other scheme":    func(r *x402.Requirements) { r.Scheme = "upto" },
		"other network":   func(r *x402.Requirements) { r.Network = "eip155:8453" },
		"other asset":     func(r *x402.Requirements) { r.Asset = "0x0000000000000000000000000000000000000001" },
		"zero amount":     func(r *x402.Requirements) { r.Amount = "0" },
		"fractional":      func(r *x402.Requirements) { r.Amount = "1.5" },
		"bad payee":       func(r *x402.Requirements) { r.PayTo = "seller" },
		"zero payee":      func(r *x402.Requirements) { r.PayTo = "0x0000000000000000000000000000000000000000" },
		"zero timeout":    func(r *x402.Requirements) { r.MaxTimeoutSeconds = 0 },
		"negative window": func(r *x402.Requirements) { r.MaxTimeoutSeconds = -5 },
	} {
		if _, err := c.SignX402(context.Background(), "ref", from, requirement(over), purchase(1)); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	if _, err := c.SignX402(context.Background(), "ref", "not an address", requirement(nil), purchase(1)); err == nil {
		t.Error("signed from a malformed address")
	}
	if _, err := c.SignX402(context.Background(), "ref", from, requirement(nil), uuid.Nil); err == nil {
		t.Error("signed without a purchase ID")
	}
}

func TestParseAuthorization_RefusesMalformedFields(t *testing.T) {
	good := x402.Authorization{From: payee, To: payee, Value: "1", ValidAfter: "0", ValidBefore: "9", Nonce: "0x" + strings.Repeat("00", 32)}
	if _, err := wallet.ParseAuthorization(good); err != nil {
		t.Fatal(err)
	}
	for name, over := range map[string]func(*x402.Authorization){
		"from":        func(a *x402.Authorization) { a.From = "x" },
		"to":          func(a *x402.Authorization) { a.To = "" },
		"value":       func(a *x402.Authorization) { a.Value = "-1" },
		"valid after": func(a *x402.Authorization) { a.ValidAfter = "a" },
		"nonce short": func(a *x402.Authorization) { a.Nonce = "0x00" },
		"nonce bare":  func(a *x402.Authorization) { a.Nonce = strings.Repeat("00", 32) },
	} {
		a := good
		over(&a)
		if _, err := wallet.ParseAuthorization(a); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// gatedBackend reads the balance first and then holds the reply until release is closed, so a test can move
// money between a read's start and its end.
type gatedBackend struct {
	*fakeBackend
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatedBackend) CallContract(ctx context.Context, msg ethereum.CallMsg, n *big.Int) ([]byte, error) {
	out, err := g.fakeBackend.CallContract(ctx, msg, n)
	if hex.EncodeToString(msg.Data[:4]) == "70a08231" {
		g.once.Do(func() { close(g.entered) })
		<-g.release
	}
	return out, err
}

func TestBalance_ReadStartedBeforeInvalidateIsNotCached(t *testing.T) {
	g := &gatedBackend{fakeBackend: newFakeBackend(), entered: make(chan struct{}), release: make(chan struct{})}
	c := newChain(t, g, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	_, addr := testKey("generation")

	done := make(chan int64)
	go func() {
		got, _ := c.Balance(context.Background(), addr)
		done <- got
	}()
	<-g.entered
	c.Invalidate(addr)
	g.mu.Lock()
	g.balance = big.NewInt(7)
	g.mu.Unlock()
	close(g.release)
	if got := <-done; got != 5_000_000 {
		t.Fatalf("the in-flight read returned %d, want the 5000000 it saw", got)
	}
	if got, err := c.Balance(context.Background(), addr); err != nil || got != 7 || g.count("balanceOf") != 2 {
		t.Fatalf("after Invalidate: balance %d, %v after %d reads, want a fresh 7 after 2", got, err, g.count("balanceOf"))
	}
}

func TestErrors_NeverCarryTheRPCURL(t *testing.T) {
	const provider = "rpc-provider-key-123"
	_, from := testKey("signer")
	priv, _ := testKey("signer")
	urlErr := &url.Error{Op: "Post", URL: "https://rpc.example/v2/" + provider, Err: errors.New("dial")}
	fresh := func(chainErr, callErr error) *wallet.Chain {
		b := newFakeBackend()
		b.chainErr, b.err = chainErr, callErr
		return newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), priv)
	}
	_, balErr := fresh(nil, urlErr).Balance(context.Background(), from)
	_, chainIDErr := fresh(urlErr, nil).Domain(context.Background())
	_, domCallErr := fresh(nil, urlErr).Domain(context.Background())
	_, signErr := fresh(urlErr, nil).SignX402(context.Background(), "ref", from, requirement(nil), purchase(1))
	for name, err := range map[string]error{"Balance": balErr, "Domain chain ID": chainIDErr, "Domain token read": domCallErr, "SignX402": signErr} {
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), provider) {
			t.Errorf("%s leaks the RPC URL key: %v", name, err)
		}
	}
}

type rawSigner struct {
	priv  []byte
	shift byte
}

func (s rawSigner) SignHash(_ context.Context, _ string, d [32]byte) ([]byte, error) {
	sig, err := fixedSigner{s.priv}.SignHash(context.Background(), "", d)
	if err == nil {
		sig[64] += s.shift
	}
	return sig, err
}

func TestSignX402_RefusesASignerThatReturnsVAs27(t *testing.T) {
	priv, from := testKey("signer")
	c := wallet.NewChain(newFakeBackend(), chainID, common.HexToAddress(mockUSDC), clock.NewFake(time.Unix(1_800_000_000, 0)), rawSigner{priv, 27})
	if _, err := c.SignX402(context.Background(), "ref", from, requirement(nil), purchase(1)); err == nil {
		t.Fatal("a signature with v 27 or 28 from the signer was doubled to 54 or 55 and passed on")
	}
}

func TestSignX402_RefusesAKeyThatIsNotTheWallets(t *testing.T) {
	priv, _ := testKey("signer")
	_, other := testKey("another wallet")
	c := newChain(t, newFakeBackend(), clock.NewFake(time.Unix(1_800_000_000, 0)), priv)
	if _, err := c.SignX402(context.Background(), "ref", other, requirement(nil), purchase(1)); err == nil {
		t.Fatal("signed with a key that does not belong to the from address")
	}
}

func TestAuthorizationUsed_ReadsTheTokensNonceState(t *testing.T) {
	b := newFakeBackend()
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	_, from := testKey("authorization state")
	nonce := wallet.Nonce(purchase(3))

	if used, err := c.AuthorizationUsed(context.Background(), from, nonce); err != nil || used {
		t.Fatalf("unused nonce: %v, %v", used, err)
	}
	// authorizationState(address,bytes32): the selector, then the wallet as one word, then the nonce.
	if got := hex.EncodeToString(b.lastData[4:]); got != strings.Repeat("0", 24)+strings.ToLower(strings.TrimPrefix(from, "0x"))+hex.EncodeToString(nonce[:]) {
		t.Fatalf("call arguments are %s", got)
	}
	b.used = true
	if used, err := c.AuthorizationUsed(context.Background(), from, nonce); err != nil || !used {
		t.Fatalf("used nonce: %v, %v", used, err)
	}
}

func TestAuthorizationUsed_ErrorsAreNotCachedAndCarryNoURL(t *testing.T) {
	b := newFakeBackend()
	b.err = &url.Error{Op: "Post", URL: "https://rpc.example/v3/provider-key-123", Err: errors.New("connection refused")}
	c := newChain(t, b, clock.NewFake(time.Unix(1_800_000_000, 0)), nil)
	_, from := testKey("authorization state error")

	_, err := c.AuthorizationUsed(context.Background(), from, wallet.Nonce(purchase(4)))
	if err == nil || strings.Contains(err.Error(), "provider-key-123") {
		t.Fatalf("error = %v, want one without the provider key", err)
	}
	if _, err := c.AuthorizationUsed(context.Background(), "not an address", wallet.Nonce(purchase(4))); err == nil {
		t.Fatal("a malformed address was accepted")
	}
}

// cdpChain is a chain whose signer routes cdp: references to a CDP client in front of the fake, as the gateway wires it
// (ADR 0102). The gateway signer is never reached.
func cdpChain(t *testing.T) (*wallet.Chain, *cdpfake.Fake, *cdp.Client) {
	t.Helper()
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	_, apiKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	walletKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := cdpfake.New("test-key", apiKey.Public().(ed25519.PublicKey), &walletKey.PublicKey, clk)
	srv := httptest.NewServer(f.Handler())
	t.Cleanup(srv.Close)
	client := cdp.New(cdp.Settings{KeyID: "test-key", Key: apiKey, WalletKey: walletKey, URL: srv.URL + "/platform"}, clk)
	signer := wallet.NewRoutingSigner(fixedSigner{}, map[string]wallet.Signer{cdp.Name: client})
	return wallet.NewChain(newFakeBackend(), chainID, common.HexToAddress(mockUSDC), clk, signer), f, client
}

func cdpAuthorization(from string) wallet.Authorization {
	return wallet.Authorization{From: common.HexToAddress(from), To: common.HexToAddress(payee), Value: 1_000_000, ValidBefore: 1_800_000_060, Nonce: wallet.Nonce(purchase(9))}
}

func TestCDP_SignHash_VerifiesAgainstTheAddress(t *testing.T) {
	c, f, client := cdpChain(t)
	ctx := context.Background()
	address, ref, err := client.CreateAccount(ctx, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	a := cdpAuthorization(address)
	sig, err := c.SignAuthorization(ctx, ref, a)
	if err != nil || len(sig) != 65 || (sig[64] != 27 && sig[64] != 28) {
		t.Fatalf("signature %x, %v: want 65 bytes with v 27 or 28", sig, err)
	}
	dom, err := c.Domain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest := dom.Digest(a)
	raw := append([]byte{}, sig...)
	raw[64] -= 27
	pub, err := crypto.SigToPub(digest[:], raw)
	if err != nil || crypto.PubkeyToAddress(*pub).Hex() != address {
		t.Fatalf("the signature does not recover the account's address: %v", err)
	}
	if n := f.Signs(); n != 1 {
		t.Errorf("%d signatures at the provider, want 1", n)
	}
}

func TestCDP_SignHash_WrongKeySignatureRefused(t *testing.T) {
	c, f, client := cdpChain(t)
	ctx := context.Background()
	address, ref, err := client.CreateAccount(ctx, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	f.SignWithWrongKey(true)
	sig, err := c.SignAuthorization(ctx, ref, cdpAuthorization(address))
	if err == nil || sig != nil || !strings.Contains(err.Error(), "not the wallet's key") {
		t.Fatalf("%x, %v: want the chain's check to refuse a signature from another key", sig, err)
	}
	if errors.Is(err, wallet.ErrProviderUnavailable) {
		t.Error("a wrong signature reads as a provider outage, which would decline it as retryable")
	}
}
