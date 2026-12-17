//go:build integration

package purchases_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
	"github.com/Dentsun/allowance/internal/x402"
)

const unit = 1_000_000 // one USDC in micros

var testKey = bytes.Repeat([]byte("k"), 32) //nolint:gosec // test value

// The seller's payee: Anvil's account 1, a public address.
var payTo = common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")

// faultChain is the real wallet.Chain with faults that tests switch on.
type faultChain struct {
	*wallet.Chain
	mu           sync.Mutex
	domainErr    error
	authErr      error
	authCalls    int
	onInvalidate func()
	beforeSign   func(ctx context.Context) // runs when Pay asks for a signature, before the real one
	signErr      error
	signCalls    int // every signature asked for, whether it was made or not
}

func (f *faultChain) set(fn func(*faultChain)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *faultChain) Domain(ctx context.Context) (wallet.Domain, error) {
	f.mu.Lock()
	err := f.domainErr
	f.mu.Unlock()
	if err != nil {
		return wallet.Domain{}, err
	}
	return f.Chain.Domain(ctx)
}

func (f *faultChain) SignX402(ctx context.Context, ref, from string, req x402.Requirements, id uuid.UUID) (x402.ExactEVMPayload, error) {
	f.mu.Lock()
	hook, err := f.beforeSign, f.signErr
	f.signCalls++
	f.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	if err != nil {
		return x402.ExactEVMPayload{}, err
	}
	return f.Chain.SignX402(ctx, ref, from, req, id)
}

func (f *faultChain) signCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.signCalls
}

func (f *faultChain) AuthorizationUsed(ctx context.Context, from string, nonce [32]byte) (bool, error) {
	f.mu.Lock()
	f.authCalls++
	err := f.authErr
	f.mu.Unlock()
	if err != nil {
		return false, err
	}
	return f.Chain.AuthorizationUsed(ctx, from, nonce)
}

func (f *faultChain) Invalidate(address string) {
	f.mu.Lock()
	hook := f.onInvalidate
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.Chain.Invalidate(address)
}

func (f *faultChain) authorizationCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authCalls
}

// flakyBalance reads through the chain unless told to fail, as a node outage would.
type flakyBalance struct {
	inner *wallet.Chain
	fail  atomic.Bool
	block atomic.Bool // hangs until the caller's context ends
}

func (b *flakyBalance) Balance(ctx context.Context, address string) (int64, error) {
	if b.fail.Load() {
		return 0, errors.New("node unreachable")
	}
	if b.block.Load() {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return b.inner.Balance(ctx, address)
}

type rig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	q        *db.Queries
	anvil    *chaintest.Chain
	clk      *clock.Fake
	chain    *faultChain
	balance  *flakyBalance
	budget   *budget.Service
	sealer   wallet.Keystore
	svc      *purchases.Service
	rec      *purchases.Reconciler
	owner    uuid.UUID
	agentIDs []uuid.UUID
	// ownerKeys holds the generated key of each owner-held agent's wallet, as the owner's own wallet would (ADR 0100).
	ownerKeys map[uuid.UUID]*ecdsa.PrivateKey
	// cdp is the fake custody provider behind custody, the client the signer routes cdp: references to (ADR 0102).
	cdp     *cdpfake.Fake
	custody *cdp.Client
}

func newRig(t *testing.T) *rig { return newRigOn(t, dbtest.New(t)) }

func newRigOn(t *testing.T, pool *pgxpool.Pool) *rig {
	t.Helper()
	ctx := context.Background()
	q := db.New(pool)
	owner, err := q.CreateOwner(ctx, db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	// The chain's block times are real, so the fake clock starts at the real time and only moves forward from it.
	clk := clock.NewFake(time.Now().Truncate(time.Millisecond)) // whole milliseconds, so a stored time compares equal
	anvil := chaintest.New(t)
	walletKS, err := wallet.NewKeystore(testKey, "wallet keys")
	if err != nil {
		t.Fatal(err)
	}
	// The custody provider is the fake, on the rig's clock, which tests move past the confirm wait.
	cdpFake, custody := cdpfake.Serve(t, clk)
	custody.Timeout = 500 * time.Millisecond
	// Routed as the gateway wires it, so an owner-held wallet that reaches a signing path is refused (ADR 0099) and a
	// provider-held one signs at the provider (ADR 0102).
	signer := wallet.NewRoutingSigner(wallet.NewSoftwareSigner(walletKS, func(ctx context.Context, ref string) ([]byte, error) { return q.GetWalletKey(ctx, ref) }),
		map[string]wallet.Signer{cdp.Name: custody})
	chain := &faultChain{Chain: wallet.NewChain(anvil.Client, chaintest.ChainID, chaintest.Token, clk, signer)}
	balance := &flakyBalance{inner: chain.Chain}
	sealer, err := wallet.NewKeystore(testKey, "signed payments")
	if err != nil {
		t.Fatal(err)
	}
	b := budget.NewService(pool, clk, balance)
	svc := purchases.NewService(pool, clk, b, chain, sealer, testKey, purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"},
		Relayer: wallet.NewUnlockedRelayer(anvil.RPC, chaintest.Token)})
	svc.PollEvery = 20 * time.Millisecond
	r := &rig{t: t, pool: pool, q: q, anvil: anvil, clk: clk, chain: chain, balance: balance, budget: b, sealer: sealer, svc: svc, rec: purchases.NewReconciler(svc), owner: owner.ID,
		ownerKeys: map[uuid.UUID]*ecdsa.PrivateKey{}, cdp: cdpFake, custody: custody}
	t.Cleanup(r.assertBooksBalance)
	return r
}

type agentOpts struct {
	per, daily int64
	mint       int64 // zero means 10 USDC; negative means none
	sellers    []string
	payee      string
	expires    *time.Time
	status     string
	blocked    []string // blocked categories
	anySeller  bool
	// confirmAbove is the owner's confirm setting in micros: nil never asks, 0 always asks, N asks above N.
	confirmAbove *int64
	// ownerHeld stores the wallet owner-held (ADR 0099): its address is the generated key's, and the gateway keeps no
	// reference to it and no key row.
	ownerHeld bool
	// providerHeld makes the wallet an account at the fake custody provider, named by the agent ID (ADR 0102), with no
	// key row.
	providerHeld bool
}

// agent stores an agent with its own sealed wallet key, rules that allow the test seller and funds in its wallet.
func (r *rig) agent(o agentOpts) db.Agent {
	r.t.Helper()
	ctx := context.Background()
	if o.per == 0 {
		o.per = 5 * unit
	}
	if o.daily == 0 {
		o.daily = 20 * unit
	}
	if o.sellers == nil {
		o.sellers = []string{"localhost"}
	}
	key, err := wallet.NewKey()
	if err != nil {
		r.t.Fatal(err)
	}
	ks, err := wallet.NewKeystore(testKey, "wallet keys")
	if err != nil {
		r.t.Fatal(err)
	}
	ref := uuid.NewString()
	enc, err := wallet.SealKey(ks, ref, key.Private)
	if err != nil {
		r.t.Fatal(err)
	}
	keyRef, custody, address := &ref, "gateway", key.Address
	var id *uuid.UUID
	switch {
	case o.ownerHeld:
		keyRef, custody = nil, "owner"
	case o.providerHeld:
		agentID, err := uuid.NewV7()
		if err != nil {
			r.t.Fatal(err)
		}
		providerAddress, providerRef, err := r.custody.CreateAccount(ctx, agentID)
		if err != nil {
			r.t.Fatal(err)
		}
		id, keyRef, custody, address = &agentID, &providerRef, "provider", providerAddress
	}
	a, err := r.q.CreateAgent(ctx, db.CreateAgentParams{OwnerID: r.owner, Name: "a", KeyHash: []byte(ref), KeyPrefix: "alw_test", WalletAddress: address, WalletKeyRef: keyRef, WalletCustody: custody, ExpiresAt: o.expires, ID: id})
	if err == nil && custody == "gateway" {
		err = r.q.CreateWalletKey(ctx, db.CreateWalletKeyParams{Ref: ref, AgentID: a.ID, KeyEnc: enc})
	}
	if err == nil {
		_, err = r.q.CreateRules(ctx, db.CreateRulesParams{AgentID: a.ID, PerPurchaseMicro: o.per, DailyMicro: o.daily, AnySeller: o.anySeller, BlockedCategories: append([]string{}, o.blocked...)})
	}
	if err == nil && o.confirmAbove != nil {
		_, err = r.q.SetRulesConfirm(ctx, db.SetRulesConfirmParams{AgentID: a.ID, ConfirmAboveMicro: o.confirmAbove})
	}
	for _, h := range o.sellers {
		if err == nil {
			err = r.q.AddAllowedSeller(ctx, db.AddAllowedSellerParams{AgentID: a.ID, Host: h})
		}
		if err == nil && o.payee != "" {
			_, err = r.pool.Exec(ctx, "update allowed_sellers set payee_address = $3 where agent_id = $1 and host = $2", a.ID, h, o.payee)
		}
	}
	if err == nil && o.status != "" {
		_, err = r.q.SetAgentStatus(ctx, db.SetAgentStatusParams{ID: a.ID, Status: o.status})
	}
	if err == nil && o.ownerHeld {
		r.ownerKeys[a.ID], err = crypto.ToECDSA(key.Private)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	if o.mint >= 0 {
		if o.mint == 0 {
			o.mint = 10 * unit
		}
		r.anvil.Mint(r.t, a.WalletAddress, o.mint)
	}
	r.agentIDs = append(r.agentIDs, a.ID)
	r.syncClock()
	return a
}

// setDelivery sets the owner's NFT delivery address.
func (r *rig) setDelivery(address string) {
	r.t.Helper()
	if _, err := r.q.SetDeliveryAddress(context.Background(), db.SetDeliveryAddressParams{ID: r.owner, DeliveryAddress: address}); err != nil {
		r.t.Fatal(err)
	}
}

// syncClock moves the fake clock up to the chain's head time if the chain is ahead of it. Anvil never repeats a
// block timestamp, so a burst of blocks (every mint and transfer is one) leaves its clock ahead of the host's, and
// a payment signed for "now plus 60 seconds" would meet a block at or past its end. The clock only moves forward.
// ownerKey is the key of an owner-held agent's wallet, which only the owner holds.
func (r *rig) ownerKey(a db.Agent) *ecdsa.PrivateKey {
	r.t.Helper()
	k, ok := r.ownerKeys[a.ID]
	if !ok {
		r.t.Fatalf("agent %s is not owner-held", a.ID)
	}
	return k
}

func (r *rig) syncClock() {
	r.t.Helper()
	head, err := r.anvil.Client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if ahead := time.Unix(int64(head.Time), 0).Sub(r.clk.Now()); ahead > 0 { //nolint:gosec // a block time fits int64
		r.clk.Advance(ahead)
	}
}

// pay calls Pay and fails the test on an error.
func (r *rig) pay(a db.Agent, url, requestID string) purchases.Result {
	r.t.Helper()
	r.syncClock()
	// A payment that never settles would wait for ever on a fake clock, so a stuck call fails the test instead.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := r.svc.Pay(ctx, a, purchases.Input{URL: url, RequestID: requestID})
	if err != nil {
		r.t.Fatalf("Pay(%s): %v", requestID, err)
	}
	return res
}

// payAsync starts Pay in a goroutine and returns what it will answer.
func (r *rig) payAsync(ctx context.Context, a db.Agent, url, requestID string) <-chan purchases.Result {
	r.syncClock()
	out := make(chan purchases.Result, 1)
	go func() {
		res, err := r.svc.Pay(ctx, a, purchases.Input{URL: url, RequestID: requestID})
		if err != nil {
			r.t.Errorf("Pay(%s): %v", requestID, err)
		}
		out <- res
	}()
	return out
}

func (r *rig) waitFor(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type row struct {
	ID                     uuid.UUID
	Status, Reason, Ref    string
	Raw                    string
	Signed                 []byte
	AmountMicro            int64
	ReservationStatus      string
	ReservationStatusFound bool
}

// purchase reads a purchase by the agent's request ID, with its reservation status.
func (r *rig) purchase(a db.Agent, requestID string) row {
	r.t.Helper()
	var p row
	var res *string
	err := r.pool.QueryRow(context.Background(),
		`select p.id, p.status, p.reason, p.payment_ref, p.raw::text, p.signed_payment, p.amount_micro, r.status
		 from purchases p left join reservations r on r.purchase_id = p.id where p.agent_id = $1 and p.dedupe_key = $2`,
		a.ID, requestID).Scan(&p.ID, &p.Status, &p.Reason, &p.Ref, &p.Raw, &p.Signed, &p.AmountMicro, &res)
	if err != nil {
		r.t.Fatalf("purchase %s: %v", requestID, err)
	}
	if res != nil {
		p.ReservationStatus, p.ReservationStatusFound = *res, true
	}
	return p
}

// touch dates a reserved purchase with the fake clock. Reserve stamps its row with the database's clock, which
// the fake clock does not follow once it has been moved to the chain's time.
func (r *rig) touch(a db.Agent, requestID string) {
	r.t.Helper()
	if _, err := r.pool.Exec(context.Background(), "update purchases set updated_at = $3 where agent_id = $1 and dedupe_key = $2", a.ID, requestID, r.clk.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) purchaseCount(a db.Agent) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from purchases where agent_id = $1", a.ID).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) reservationCount(a db.Agent) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from reservations where agent_id = $1", a.ID).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// used is the agent's daily counter for the clock's day.
func (r *rig) used(a db.Agent) int64 {
	r.t.Helper()
	var n int64
	err := r.pool.QueryRow(context.Background(), "select coalesce(sum(used_micro), 0)::bigint from limit_usage where agent_id = $1", a.ID).Scan(&n)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) onChain(a db.Agent) int64 { return r.anvil.BalanceOf(r.t, a.WalletAddress) }

// assertBooksBalance runs after every test: each reservation agrees with its purchase, and each daily counter
// equals the sum of the reservations that are not released.
func (r *rig) assertBooksBalance() {
	r.t.Helper()
	ctx := context.Background()
	var bad int
	err := r.pool.QueryRow(ctx, `select count(*) from purchases p join reservations r on r.purchase_id = p.id
		where not ((p.status in ('approved', 'paid_no_delivery') and r.status = 'committed')
		        or (p.status in ('declined', 'expired', 'refunded') and r.status = 'released')
		        or (p.status in ('reserved', 'awaiting_confirmation', 'paying') and r.status = 'reserved'))`).Scan(&bad)
	if err != nil {
		r.t.Fatal(err)
	}
	if bad != 0 {
		r.t.Errorf("%d reservations disagree with their purchase's status", bad)
	}
	err = r.pool.QueryRow(ctx, `select count(*) from limit_usage u
		where u.used_micro <> (select coalesce(sum(r.amount_micro), 0) from reservations r
		                       where r.agent_id = u.agent_id and r.usage_date = u.usage_date and r.status <> 'released')`).Scan(&bad)
	if err != nil {
		r.t.Fatal(err)
	}
	if bad != 0 {
		r.t.Errorf("%d daily counters differ from the sum of their open and committed reservations", bad)
	}
}

// testSeller is an x402 seller on httptest that settles on Anvil, with a mode for each way a seller can behave.
type testSeller struct {
	t              *testing.T
	anvil          *chaintest.Chain
	srv            *httptest.Server
	signed         atomic.Int64 // requests that carried PAYMENT-SIGNATURE
	probes         atomic.Int64 // requests that did not
	descriptorHits atomic.Int64 // GET /v1/merchant requests

	mu         sync.Mutex
	mode       string
	option     func(*x402.Requirements)
	held       []heldPayment
	signatures []string // every signature hex the seller received
	lastTx     common.Hash
	descStatus int    // the status of GET /v1/merchant; 0 means 404
	descBody   string // its body, with a 200
	requests   []seenRequest
	probeCode  int // the status an unsigned request answers instead of the offer; 0 means the offer
}

// seenRequest is a request to a path other than /v1/merchant.
type seenRequest struct {
	method, body string
	signed       bool
}

type heldPayment struct {
	auth wallet.Authorization
	sig  []byte
}

// Seller modes.
const (
	modeOK            = "ok"
	modeHold          = "hold"            // takes the payment and never answers
	modeSettleThen500 = "settle-then-500" // moves the money and then fails
	mode500           = "500"             // fails without moving money
	modeBadHeader     = "bad-header"      // moves the money and answers 200 with a garbage PAYMENT-RESPONSE
	modeNo402         = "no-402"          // sells nothing and asks for nothing
	mode402NoHeader   = "402-no-header"   // asks for payment without saying how
)

func newSeller(t *testing.T, anvil *chaintest.Chain) *testSeller {
	t.Helper()
	s := &testSeller{t: t, anvil: anvil, mode: modeOK}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *testSeller) setMode(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = m
}

// setProbeStatus makes the seller answer every request that carries no payment with status.
func (s *testSeller) setProbeStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probeCode = status
}

func (s *testSeller) setOption(fn func(*x402.Requirements)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.option = fn
}

// url is the seller's URL under a host name, because the gateway refuses IP literals.
func (s *testSeller) url(path string) string {
	return strings.Replace(s.srv.URL, "127.0.0.1", "localhost", 1) + path
}

// descriptorKey is the key of the seller's stored descriptor: its host name and port.
func (s *testSeller) descriptorKey() string {
	return strings.Replace(strings.TrimPrefix(s.srv.URL, "http://"), "127.0.0.1", "localhost", 1)
}

func (s *testSeller) offer(r *http.Request) x402.PaymentRequired {
	opt := x402.Requirements{
		Scheme: x402.SchemeExact, Network: x402.Network(chaintest.ChainID), Amount: "1500000", Asset: chaintest.Token.Hex(), PayTo: payTo.Hex(),
		MaxTimeoutSeconds: 60, Extra: []byte(`{"name":"USDC","version":"2"}`),
	}
	s.mu.Lock()
	if s.option != nil {
		s.option(&opt)
	}
	s.mu.Unlock()
	return x402.PaymentRequired{X402Version: x402.Version, Resource: x402.ResourceInfo{URL: "http://" + r.Host + r.URL.RequestURI()}, Accepts: []x402.Requirements{opt}}
}

// setDescriptor makes GET /v1/merchant answer status with body. Without it the seller has no descriptor and answers 404.
func (s *testSeller) setDescriptor(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.descStatus, s.descBody = status, body
}

// setDescriptorFields serves a 200 descriptor shaped like the shop's, with an x402 block when payTo is not empty.
func (s *testSeller) setDescriptorFields(merchantID, category, pay string, deliverTo bool) {
	x402Block := ""
	if pay != "" {
		x402Block = fmt.Sprintf(`,"x402":{"network":"eip155:31337","asset":%q,"pay_to":%q,"deliver_to":%t}`, chaintest.Token.Hex(), pay, deliverTo)
	}
	s.setDescriptor(http.StatusOK, fmt.Sprintf(`{"name":"Test shop","merchant_id":%q,"category":%q,"payment_provider":"mock","checkout":{"base_url":"http://shop","api_version":"2026-04-17"}%s}`, merchantID, category, x402Block))
}

func (s *testSeller) requestsSeen() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenRequest(nil), s.requests...)
}

func (s *testSeller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	mode := s.mode
	descStatus, descBody := s.descStatus, s.descBody
	s.mu.Unlock()
	if r.URL.Path == "/v1/merchant" {
		s.descriptorHits.Add(1)
		switch descStatus {
		case 0:
			http.NotFound(w, r)
		case http.StatusOK:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(descBody))
		default:
			http.Error(w, "descriptor trouble", descStatus)
		}
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	s.mu.Lock()
	s.requests = append(s.requests, seenRequest{method: r.Method, body: string(body), signed: r.Header.Get(x402.HeaderSignature) != ""})
	s.mu.Unlock()
	if mode == modeNo402 {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("free nft"))
		return
	}
	header := r.Header.Get(x402.HeaderSignature)
	if header == "" {
		s.probes.Add(1)
		s.mu.Lock()
		code := s.probeCode
		s.mu.Unlock()
		if code != 0 {
			http.Error(w, "seller trouble", code)
			return
		}
		if mode == mode402NoHeader {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		h, err := x402.PaymentRequiredHeader(s.offer(r))
		if err != nil {
			http.Error(w, "x", http.StatusInternalServerError)
			return
		}
		w.Header().Set(x402.HeaderRequired, h)
		w.WriteHeader(http.StatusPaymentRequired)
		return
	}
	s.signed.Add(1)
	p, err := x402.ParsePayment(header)
	if err != nil {
		http.Error(w, "bad payment", http.StatusBadRequest)
		return
	}
	auth, err := wallet.ParseAuthorization(p.Payload.Authorization)
	sig, sigErr := hex.DecodeString(strings.TrimPrefix(p.Payload.Signature, "0x"))
	if err != nil || sigErr != nil {
		http.Error(w, "bad payment", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.signatures = append(s.signatures, p.Payload.Signature)
	s.mu.Unlock()

	switch mode {
	case modeHold:
		s.mu.Lock()
		s.held = append(s.held, heldPayment{auth, sig})
		s.mu.Unlock()
		<-r.Context().Done()
	case mode500:
		http.Error(w, "seller exploded", http.StatusInternalServerError)
	case modeSettleThen500:
		s.settle(r.Context(), auth, sig)
		http.Error(w, "seller exploded after taking the money", http.StatusInternalServerError)
	case modeBadHeader:
		s.settle(r.Context(), auth, sig)
		w.Header().Set(x402.HeaderResponse, "%%%not-base64")
		_, _ = w.Write([]byte("nft"))
	default:
		tx := s.settle(r.Context(), auth, sig)
		h, err := x402.EncodeSettlement(x402.Settlement{Success: true, Payer: auth.From.Hex(), Transaction: tx.Hex(), Network: x402.Network(chaintest.ChainID)})
		if err != nil {
			http.Error(w, "x", http.StatusInternalServerError)
			return
		}
		w.Header().Set(x402.HeaderResponse, h)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"nft":"1"}`))
	}
}

func (s *testSeller) settle(ctx context.Context, a wallet.Authorization, sig []byte) common.Hash {
	data, err := wallet.PackTransferWithAuthorization(a, sig)
	if err != nil {
		s.t.Errorf("seller: pack: %v", err)
		return common.Hash{}
	}
	tx, err := s.anvil.Send(ctx, chaintest.Token, data)
	if err != nil {
		s.t.Errorf("seller: settle: %v", err)
	}
	s.mu.Lock()
	s.lastTx = tx
	s.mu.Unlock()
	return tx
}

// settleHeld puts the payments the seller is holding on the chain, as a seller that crashed after taking them
// might have done a moment earlier.
func (s *testSeller) settleHeld() {
	s.t.Helper()
	s.mu.Lock()
	held := append([]heldPayment(nil), s.held...)
	s.mu.Unlock()
	for _, h := range held {
		s.settle(context.Background(), h.auth, h.sig)
	}
}

func (s *testSeller) sawSignatures() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.signatures...)
}

func (s *testSeller) txHash() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTx.Hex()
}

// logCapture sends slog to a buffer for the test and puts the old logger back.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	l := &logCapture{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}
