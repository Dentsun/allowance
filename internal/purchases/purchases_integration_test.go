//go:build integration

package purchases_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// B4, B6: one payment, approved, with the money moved exactly once.

func TestPay_PaysOnceAndApproves(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	res := r.pay(a, s.url("/nft/1"), "buy-1")
	if res.Status != "approved" || res.Amount != "1.50" || res.Currency != "USDC" || res.Source != "wallet" || res.PaymentRef != s.txHash() || res.PaymentRef == "" {
		t.Fatalf("result = %+v (tx %s)", res, s.txHash())
	}
	if res.SellerResponse == nil || res.SellerResponse.Status != 200 || res.SellerResponse.Body != `{"nft":"1"}` {
		t.Fatalf("seller response = %+v", res.SellerResponse)
	}
	if got := r.onChain(a); got != 10*unit-1_500_000 {
		t.Fatalf("wallet holds %d, want exactly 1.50 less than 10", got)
	}
	p := r.purchase(a, "buy-1")
	if p.Status != "approved" || p.ReservationStatus != "committed" || r.used(a) != 1_500_000 || p.Ref != s.txHash() {
		t.Fatalf("purchase %+v, counter %d", p, r.used(a))
	}
	if len(p.Signed) == 0 || strings.Contains(string(p.Signed), "signature") {
		t.Fatal("the signed payment is missing or stored in the clear")
	}
	plain, err := r.sealer.Open(p.Signed, []byte("purchases:"+p.ID.String()))
	if err != nil || !strings.Contains(string(plain), s.sawSignatures()[0]) {
		t.Fatalf("the sealed payment does not hold the signature the seller received: %v", err)
	}
}

func TestPay_ReusedRequestID_SameRequest_ReturnsStoredResult(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	first := r.pay(a, s.url("/nft/1"), "dup-1")
	probes := s.probes.Load()
	second := r.pay(a, s.url("/nft/1"), "dup-1")
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("replay differs:\n first  %+v\n second %+v", first, second)
	}
	if s.signed.Load() != 1 || s.probes.Load() != probes || r.purchaseCount(a) != 1 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("a replay reached the seller or paid again: %d signed, %d probes (was %d)", s.signed.Load(), s.probes.Load(), probes)
	}
	var hashLen *int
	if err := r.pool.QueryRow(context.Background(), "select octet_length(request_hash) from purchases where agent_id = $1 and dedupe_key = $2",
		a.ID, "dup-1").Scan(&hashLen); err != nil || hashLen == nil || *hashLen != 32 {
		t.Fatalf("request_hash is %v bytes (%v), want 32", hashLen, err)
	}
}

// ADR 0067, AGENTS rule 5: twenty calls race on one request ID with two bodies. One body pays once; every call with
// it gets the same result, and every call with the other is refused. A losing call may already have probed the
// seller before Reserve finds the winner's row, so probes are not counted.
func TestP3_ConcurrentDifferentBodies_OnePurchaseOthersRefused(t *testing.T) {
	r := newRigOn(t, dbtest.NewLimited(t, 4))
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.syncClock()

	bodies := [2]string{`{"pick":"a"}`, `{"pick":"b"}`}
	results := make([]purchases.Result, 20)
	errs := make([]error, 20)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "two-bodies", Method: http.MethodPost, Body: bodies[i%2]})
		}()
	}
	close(start)
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("the burst did not finish within 30 seconds")
	}

	winner := -1
	for i, err := range errs {
		if err == nil {
			winner = i % 2
			break
		}
	}
	if winner < 0 {
		t.Fatalf("every call failed: %v", errs)
	}
	for i := range results {
		switch {
		case i%2 != winner && !errors.Is(errs[i], purchases.ErrRequestIDReused):
			t.Errorf("call %d with the other body: %+v, %v; want ErrRequestIDReused", i, results[i], errs[i])
		case i%2 == winner && (errs[i] != nil || !reflect.DeepEqual(results[i], results[winner])):
			t.Errorf("call %d with the winning body: %+v, %v; want %+v", i, results[i], errs[i], results[winner])
		}
	}
	if results[winner].Status != "approved" || s.signed.Load() != 1 || r.purchaseCount(a) != 1 || r.reservationCount(a) != 1 ||
		r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("result %+v, %d signed, %d purchases, %d reservations, counter %d, wallet %d",
			results[winner], s.signed.Load(), r.purchaseCount(a), r.reservationCount(a), r.used(a), r.onChain(a))
	}
}

// ADR 0067: the fingerprint is taken from the agent's body, not from the body the gateway writes with the owner's
// delivery address, so a replay still matches after the owner changes that address.
func TestPay_DeliverToRewriteDoesNotChangeTheFingerprint(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), true)
	a := r.agent(agentOpts{})
	r.setDelivery(strings.ToLower(deliveryTo))
	in := purchases.Input{URL: s.url("/v1/nfts/1/purchase"), RequestID: "deliver-fp", Method: http.MethodPost, Body: `{"deliver_to":"` + attacker + `"}`}

	r.syncClock()
	first, err := r.svc.Pay(context.Background(), a, in)
	if err != nil || first.Status != "approved" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	r.setDelivery(strings.ToLower(payTo.Hex()))
	again, err := r.svc.Pay(context.Background(), a, in)
	if err != nil || !reflect.DeepEqual(again, first) {
		t.Fatalf("replay = %+v, %v; want the stored result %+v", again, err, first)
	}
	if n := len(s.requestsSeen()); n != 2 {
		t.Fatalf("the seller saw %d requests, want the first call's 2", n)
	}
}

// ADR 0067: a row stored before fingerprints has no hash, and its request ID replays the stored result for any request.
func TestPay_RowWithoutHash_ReplaysAsBefore(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	first := r.pay(a, s.url("/nft/1"), "old-row")
	if _, err := r.pool.Exec(context.Background(), "update purchases set request_hash = null where agent_id = $1 and dedupe_key = $2", a.ID, "old-row"); err != nil {
		t.Fatal(err)
	}
	probes, signed := s.probes.Load(), s.signed.Load()
	again := r.pay(a, s.url("/nft/2"), "old-row")
	if !reflect.DeepEqual(again, first) {
		t.Fatalf("replay = %+v, want the stored result %+v", again, first)
	}
	if s.probes.Load() != probes || s.signed.Load() != signed || r.purchaseCount(a) != 1 {
		t.Fatalf("the replay reached the seller or wrote a row: %d probes (was %d), %d signed (was %d), %d purchases",
			s.probes.Load(), probes, s.signed.Load(), signed, r.purchaseCount(a))
	}
}

// ADR 0067: a request ID names one request. Reused for another url, method or body, it is refused: nothing reaches the
// seller, nothing is paid and no row is written or changed.
func TestPay_ReusedRequestID_DifferentURLMethodOrBody_Refused(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	first := r.pay(a, s.url("/nft/1"), "reuse-1")
	probes, signed, stored, count, held := s.probes.Load(), s.signed.Load(), r.purchase(a, "reuse-1"), r.purchaseCount(a), r.onChain(a)
	unchanged := func(t *testing.T) {
		t.Helper()
		if s.probes.Load() != probes || s.signed.Load() != signed {
			t.Errorf("the seller saw %d probes and %d signed requests, want %d and %d", s.probes.Load(), s.signed.Load(), probes, signed)
		}
		if got := r.purchase(a, "reuse-1"); !reflect.DeepEqual(got, stored) {
			t.Errorf("the row changed:\n got  %+v\n want %+v", got, stored)
		}
		if r.purchaseCount(a) != count || r.onChain(a) != held {
			t.Errorf("%d purchases and a wallet of %d, want %d and %d", r.purchaseCount(a), r.onChain(a), count, held)
		}
	}

	for _, c := range []struct {
		name string
		in   purchases.Input
	}{
		{"another url", purchases.Input{URL: s.url("/nft/2"), RequestID: "reuse-1"}},
		{"another method", purchases.Input{URL: s.url("/nft/1"), RequestID: "reuse-1", Method: http.MethodPost}},
		{"another body", purchases.Input{URL: s.url("/nft/1"), RequestID: "reuse-1", Body: `{"x":1}`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			res, err := r.svc.Pay(ctx, a, c.in)
			if !errors.Is(err, purchases.ErrRequestIDReused) || !reflect.DeepEqual(res, purchases.Result{}) {
				t.Fatalf("Pay = %+v, %v; want ErrRequestIDReused and no result", res, err)
			}
			unchanged(t)
		})
	}
	t.Run("an empty method is GET", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "reuse-1", Method: http.MethodGet})
		if err != nil || !reflect.DeepEqual(res, first) {
			t.Fatalf("Pay = %+v, %v; want the stored result %+v", res, err, first)
		}
		unchanged(t)
	})
}

func TestP3_Concurrent20SamePayMakesOnePayment(t *testing.T) {
	r := newRigOn(t, dbtest.NewLimited(t, 4))
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.syncClock()

	results := make([]purchases.Result, 20)
	errs := make([]error, 20)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "same"})
		}()
	}
	close(start)
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("the burst did not finish within 30 seconds")
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if !reflect.DeepEqual(results[i], results[0]) {
			t.Fatalf("call %d differs:\n %+v\n %+v", i, results[i], results[0])
		}
	}
	if results[0].Status != "approved" || s.signed.Load() != 1 || r.purchaseCount(a) != 1 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("result %+v, %d signed requests, %d purchases, wallet %d", results[0], s.signed.Load(), r.purchaseCount(a), r.onChain(a))
	}
}

func TestP3_DifferentRequestIDsPayTwice(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	one, two := r.pay(a, s.url("/nft/1"), "id-1"), r.pay(a, s.url("/nft/1"), "id-2")
	if one.Status != "approved" || two.Status != "approved" || one.PurchaseID == two.PurchaseID || one.PaymentRef == two.PaymentRef {
		t.Fatalf("results %+v and %+v", one, two)
	}
	if s.signed.Load() != 2 || r.onChain(a) != 10*unit-3*unit || r.used(a) != 3*unit {
		t.Fatalf("%d payments, wallet %d, counter %d", s.signed.Load(), r.onChain(a), r.used(a))
	}
}

// B5: a rule says no, the answer is stored and replayed, and nothing goes to the seller after its 402.

func TestPay_RuleDeclinesAreStoredAndReplayed(t *testing.T) {
	soon := func(r *rig) *time.Time { d := r.clk.Now().Add(-time.Hour); return &d }
	table := []struct {
		name   string
		setup  func(r *rig) agentOpts
		before func(r *rig, s *testSeller, a db.Agent)
		reason reasons.Reason
		rule   string
	}{
		{name: "seller not allowed", setup: func(*rig) agentOpts { return agentOpts{sellers: []string{"other.example"}} }, reason: reasons.SellerNotAllowed, rule: budget.RuleAllowedSellers},
		{name: "per-purchase cap", setup: func(*rig) agentOpts { return agentOpts{per: unit} }, reason: reasons.LimitExceeded, rule: budget.RulePerPurchaseCap},
		{name: "frozen", setup: func(*rig) agentOpts { return agentOpts{status: "frozen"} }, reason: reasons.AgentFrozen, rule: budget.RuleFrozen},
		{name: "expired", setup: func(r *rig) agentOpts { return agentOpts{expires: soon(r)} }, reason: reasons.AgentExpired, rule: budget.RuleExpired},
		{name: "daily limit", setup: func(*rig) agentOpts { return agentOpts{daily: 2 * unit} }, reason: reasons.LimitExceeded, rule: budget.RuleDailyLimit,
			before: func(r *rig, s *testSeller, a db.Agent) { // 1.50 is already spent today, so a second 1.50 does not fit in 2.00
				if res := r.pay(a, s.url("/nft/0"), "earlier"); res.Status != "approved" {
					t.Fatalf("setup payment: %+v", res)
				}
			}},
		{name: "funds", setup: func(*rig) agentOpts { return agentOpts{mint: -1} }, reason: reasons.InsufficientFunds, rule: budget.RuleFunds},
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(tc.setup(r))
			if tc.before != nil {
				tc.before(r, s, a)
			}
			signedBefore := s.signed.Load()

			res := r.pay(a, s.url("/nft/1"), "declined-1")
			if res.Status != "declined" || res.Reason != tc.reason || res.Retryable || res.Message == "" || res.SellerResponse != nil {
				t.Fatalf("result = %+v", res)
			}
			p := r.purchase(a, "declined-1")
			if d := purchases.DeclineOf([]byte(p.Raw)); p.Status != "declined" || p.ReservationStatusFound || d == nil || d.Rule != tc.rule {
				t.Fatalf("stored purchase %+v, decline %+v", p, d)
			}
			probes := s.probes.Load()
			if again := r.pay(a, s.url("/nft/1"), "declined-1"); !reflect.DeepEqual(again, res) {
				t.Fatalf("replay differs:\n %+v\n %+v", again, res)
			}
			if s.signed.Load() != signedBefore || s.probes.Load() != probes {
				t.Fatal("the seller was sent a payment, or the replay reached the seller")
			}
		})
	}
}

func TestPay_SellerDown_SellerError_NoRow(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	dead := s.url("/nft/1")
	s.srv.Close()

	res := r.pay(a, dead, "down-1")
	if res.Status != "declined" || res.Reason != reasons.SellerError || !res.Retryable || res.PurchaseID != uuid.Nil {
		t.Fatalf("result = %+v", res)
	}
	if r.purchaseCount(a) != 0 || r.reservationCount(a) != 0 || r.used(a) != 0 {
		t.Fatal("a seller that was down left a purchase, a reservation or a counter behind")
	}
	// The same request ID works once a seller answers.
	live := newSeller(t, r.anvil)
	if res := r.pay(a, live.url("/nft/1"), "down-1"); res.Status != "approved" {
		t.Fatalf("retry with the same request ID: %+v", res)
	}
}

func TestPay_ChainRPCDown_ProcessorUnavailable_NoRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		down func(r *rig, down bool)
	}{
		{"balance read", func(r *rig, down bool) { r.balance.fail.Store(down) }},
		{"domain read", func(r *rig, down bool) {
			r.chain.set(func(f *faultChain) {
				f.domainErr = nil
				if down {
					f.domainErr = errors.New("node unreachable")
				}
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{})
			tc.down(r, true)

			res := r.pay(a, s.url("/nft/1"), "rpc-1")
			if res.Status != "declined" || res.Reason != reasons.ProcessorUnavailable || !res.Retryable {
				t.Fatalf("result = %+v", res)
			}
			if r.purchaseCount(a) != 0 || r.reservationCount(a) != 0 || r.used(a) != 0 || s.signed.Load() != 0 {
				t.Fatal("an unreachable chain left state behind or sent a payment")
			}
			tc.down(r, false)
			if res := r.pay(a, s.url("/nft/1"), "rpc-1"); res.Status != "approved" {
				t.Fatalf("retry with the same request ID: %+v", res)
			}
		})
	}
}

// hungBackend is a chain node that accepts every request and never answers, as a paused container does.
type hungBackend struct{}

func (hungBackend) CallContract(ctx context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (hungBackend) ChainID(ctx context.Context) (*big.Int, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A node that hangs on the first read of the token's signing domain must not hold the call until the caller gives up:
// the read is bounded and the answer is the same processor_unavailable as for a node that refuses.
func TestPay_HungChainRPC_ProcessorUnavailableWithinBound(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	hung := wallet.NewChain(hungBackend{}, chaintest.ChainID, chaintest.Token, r.clk, nil)
	svc := purchases.NewService(r.pool, r.clk, r.budget, hung, r.sealer, testKey, purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"}})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	start := time.Now()
	res, err := svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "hung-1"})
	if err != nil {
		t.Fatalf("Pay after %s: %v, want a processor_unavailable answer inside the bound", time.Since(start), err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("Pay took %s, want about 5 seconds", took)
	}
	if res.Status != "declined" || res.Reason != reasons.ProcessorUnavailable || !res.Retryable {
		t.Fatalf("result = %+v", res)
	}
	if r.purchaseCount(a) != 0 || r.reservationCount(a) != 0 || r.used(a) != 0 || s.signed.Load() != 0 {
		t.Fatal("a hung chain left state behind or sent a payment")
	}
}

func TestPay_CallerLeavingDuringTheBalanceReadGetsTheContextError(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	r.balance.block.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "leaves-1"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the caller's own deadline and not a processor_unavailable answer", err)
	}
	if r.purchaseCount(a) != 0 || s.signed.Load() != 0 {
		t.Fatal("a caller that left during the balance read left state behind")
	}
}

func TestPay_SellerNon402IsReturnedAsIs_NoRow(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeNo402)
	a := r.agent(agentOpts{})

	res := r.pay(a, s.url("/nft/1"), "free-1")
	if res.Status != purchases.StatusFree || res.SellerResponse == nil || res.SellerResponse.Status != 200 || res.SellerResponse.Body != "free nft" || res.SellerResponse.ContentType != "text/plain" {
		t.Fatalf("result = %+v", res)
	}
	if r.purchaseCount(a) != 0 || r.reservationCount(a) != 0 {
		t.Fatal("a free reply recorded a purchase")
	}
}

func TestPay_NoSupportedOption_SellerError(t *testing.T) {
	other := common.HexToAddress("0x000000000000000000000000000000000000dEaD").Hex()
	for _, tc := range []struct {
		name   string
		offer  func(*x402.Requirements)
		noHead bool
	}{
		{"another token", func(o *x402.Requirements) { o.Asset = other }, false},
		{"another chain", func(o *x402.Requirements) { o.Network = "eip155:1" }, false},
		{"another scheme", func(o *x402.Requirements) { o.Scheme = "upto" }, false},
		{"permit2 transfer", func(o *x402.Requirements) { o.Extra = []byte(`{"assetTransferMethod":"permit2"}`) }, false},
		{"an amount that is not a number", func(o *x402.Requirements) { o.Amount = "1.5" }, false},
		{"no header on the 402", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			if tc.noHead {
				s.setMode(mode402NoHeader)
			}
			s.setOption(tc.offer)
			a := r.agent(agentOpts{})

			res := r.pay(a, s.url("/nft/1"), "option-1")
			if res.Status != "declined" || res.Reason != reasons.SellerError || !res.Retryable {
				t.Fatalf("result = %+v", res)
			}
			if r.purchaseCount(a) != 0 || r.reservationCount(a) != 0 || s.signed.Load() != 0 {
				t.Fatal("an unusable offer left state behind or was paid")
			}
		})
	}
}

func TestPay_PayeeMismatch_ReleasesAndDeclines(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{payee: "0x000000000000000000000000000000000000dEaD"})

	res := r.pay(a, s.url("/nft/1"), "payee-1")
	if res.Status != "declined" || res.Reason != reasons.PaymentMismatch || res.Retryable || !strings.Contains(res.Message, "payee") {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "payee-1")
	if d := purchases.DeclineOf([]byte(p.Raw)); p.Status != "declined" || p.ReservationStatus != "released" || d == nil || d.Rule != purchases.RulePayee || r.used(a) != 0 {
		t.Fatalf("purchase %+v, decline %+v, counter %d", p, d, r.used(a))
	}
	if s.signed.Load() != 0 || r.onChain(a) != 10*unit {
		t.Fatal("a payment was signed for the wrong payee")
	}
	if again := r.pay(a, s.url("/nft/1"), "payee-1"); !reflect.DeepEqual(again, res) {
		t.Fatalf("replay differs: %+v", again)
	}
}

func TestPay_PayeeOnFileMatchesWithoutCase(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{payee: strings.ToLower(payTo.Hex())})
	if res := r.pay(a, s.url("/nft/1"), "payee-ok"); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
}

// B4, B9: the seller failed after taking the payment, or never took it; the token says which.

func TestSettle_SellerErrorButMoneyMoved_PaidNoDelivery(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeSettleThen500)
	a := r.agent(agentOpts{})

	res := r.pay(a, s.url("/nft/1"), "nd-1")
	if res.Status != "paid_no_delivery" || res.Reason != reasons.SellerError || res.Retryable || res.PurchaseID == uuid.Nil {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "nd-1")
	if p.Status != "paid_no_delivery" || p.ReservationStatus != "committed" || r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
	if again := r.pay(a, s.url("/nft/1"), "nd-1"); !reflect.DeepEqual(again, res) {
		t.Fatalf("replay differs: %+v", again)
	}
}

func TestSettle_BadHeaderButMoneyMoved_Approved(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeBadHeader)
	a := r.agent(agentOpts{})

	res := r.pay(a, s.url("/nft/1"), "bad-1")
	if res.Status != "approved" || res.PaymentRef != "" {
		t.Fatalf("result = %+v", res)
	}
	if p := r.purchase(a, "bad-1"); p.ReservationStatus != "committed" || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("purchase %+v, wallet %d", p, r.onChain(a))
	}
}

func TestSettle_SellerErrorMoneyNotMoved_ExpiresAfterWindow(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(mode500)
	a := r.agent(agentOpts{})
	done := r.payAsync(context.Background(), a, s.url("/nft/1"), "exp-1")

	r.waitFor("the payment to be sent", func() bool { return s.signed.Load() == 1 })
	r.clk.Advance(71 * time.Second) // the signed window is 60 seconds, plus the 10 second slack
	res := <-done
	if res.Status != "expired" || res.Reason != reasons.PaymentExpired || !res.Retryable {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "exp-1")
	if p.Status != "expired" || p.ReservationStatus != "released" || r.used(a) != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
	// Retrying means a new request ID, and the old signature is unused and expired.
	s.setMode(modeOK)
	if res := r.pay(a, s.url("/nft/1"), "exp-2"); res.Status != "approved" {
		t.Fatalf("new request ID: %+v", res)
	}
}

func TestSettle_StillInsideWindowWaits(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(mode500)
	a := r.agent(agentOpts{})
	done := r.payAsync(context.Background(), a, s.url("/nft/1"), "wait-1")

	r.waitFor("the chain to be asked three times", func() bool { return r.chain.authorizationCalls() >= 3 })
	select {
	case res := <-done:
		t.Fatalf("Pay answered inside the window: %+v", res)
	default:
	}
	if p := r.purchase(a, "wait-1"); p.Status != "paying" || p.ReservationStatus != "reserved" {
		t.Fatalf("purchase %+v, want paying and reserved while the window is open", p)
	}
	r.clk.Advance(71 * time.Second)
	if res := <-done; res.Status != "expired" {
		t.Fatalf("result = %+v", res)
	}
}

func TestSettle_AuthorizationStateErrorLeavesPaying(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(mode500)
	a := r.agent(agentOpts{})
	r.chain.set(func(f *faultChain) { f.authErr = errors.New("node unreachable") })

	res := r.pay(a, s.url("/nft/1"), "auth-1")
	if res.Status != purchases.StatusPending || res.Reason != reasons.ProcessorUnavailable || !res.Retryable || !strings.Contains(res.Message, "same request ID") {
		t.Fatalf("result = %+v", res)
	}
	if p := r.purchase(a, "auth-1"); p.Status != "paying" || p.ReservationStatus != "reserved" {
		t.Fatalf("purchase %+v, want paying and reserved", p)
	}
	// The chain answers again, the window has passed and the nonce is unused: the reconciler expires it.
	r.chain.set(func(f *faultChain) { f.authErr = nil })
	r.clk.Advance(71 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := r.purchase(a, "auth-1"); p.Status != "expired" || p.ReservationStatus != "released" {
		t.Fatalf("after the reconciler: %+v", p)
	}
}

func TestSettle_InvalidatesBalanceCacheBeforeCommit(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	var atInvalidate string
	r.chain.set(func(f *faultChain) {
		f.onInvalidate = func() {
			if p := r.purchase(a, "inv-1"); p.ReservationStatusFound {
				atInvalidate = p.ReservationStatus
			}
		}
	})

	if res := r.pay(a, s.url("/nft/1"), "inv-1"); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	if atInvalidate != "reserved" {
		t.Fatalf("the reservation was %q when the cache was dropped, want reserved (committed only after)", atInvalidate)
	}
	// Reserve cached the balance before the payment; a stale entry would still read 10.
	if got, err := r.chain.Balance(context.Background(), a.WalletAddress); err != nil || got != 10*unit-1_500_000 {
		t.Fatalf("balance after paying = %d, %v; the cache was not dropped", got, err)
	}
}

// failOnce makes the first update of a purchase that matches when fail with a database error. The sequence counts
// the attempts, because it keeps its value through the rollback the error causes; a table row would not.
func failOnce(t *testing.T, pool *pgxpool.Pool, name, when string) {
	t.Helper()
	ctx := context.Background()
	stmts := []string{
		fmt.Sprintf("create sequence %s", name),
		fmt.Sprintf(`create function %[1]s() returns trigger language plpgsql as $$
			begin if nextval('%[1]s') = 1 then raise exception 'injected fault'; end if; return new; end $$`, name),
		fmt.Sprintf("create trigger %[1]s before update on purchases for each row when (%[2]s) execute function %[1]s()", name, when),
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("failOnce %s: %v", name, err)
		}
	}
}

const (
	whenSettleWrite = "old.status = 'paying' and new.status <> 'paying'"
	whenReplyWrite  = "old.status = 'paying' and new.status = 'paying'"
)

// ADR 0068: the seller's reply is stored before settlement, so a fault in the settle write cannot lose it.
func TestSettle_DBFaultOnSettle_KeepsSellerReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault []string
	}{
		{"settle write fails once", []string{whenSettleWrite}},
		{"reply write and settle write each fail once", []string{whenSettleWrite, whenReplyWrite}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{})
			for i, when := range tc.fault {
				failOnce(t, r.pool, fmt.Sprintf("fault_%d", i), when)
			}

			r.syncClock()
			if _, err := r.svc.Pay(context.Background(), a, purchases.Input{URL: s.url("/nft/1"), RequestID: "fault-1"}); err == nil {
				t.Fatal("Pay succeeded although its settle write failed")
			}
			p := r.purchase(a, "fault-1")
			if sr := parseStored(t, p.Raw).SellerResponse; p.Status != "paying" || p.ReservationStatus != "reserved" || sr == nil || sr.Status != 200 {
				t.Fatalf("after the failed settle: status %s, reservation %s, raw %s", p.Status, p.ReservationStatus, p.Raw)
			}

			r.clk.Advance(71 * time.Second)
			if err := r.rec.Once(context.Background()); err != nil {
				t.Fatal(err)
			}
			p = r.purchase(a, "fault-1")
			if p.Status != "approved" || p.ReservationStatus != "committed" || r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 {
				t.Fatalf("after the reconciler: status %s, reservation %s, counter %d, wallet %d", p.Status, p.ReservationStatus, r.used(a), r.onChain(a))
			}
			raw := parseStored(t, p.Raw)
			if raw.SellerResponse == nil || raw.SellerResponse.Status != 200 || raw.SellerResponse.Body != `{"nft":"1"}` || raw.Settlement.ResolvedBy != "reconciler" {
				t.Fatalf("raw after the reconciler: %s", p.Raw)
			}
			if res := r.pay(a, s.url("/nft/1"), "fault-1"); res.Status != "approved" || res.SellerResponse == nil {
				t.Fatalf("replay: %+v", res)
			}
		})
	}
}

// The caller and the reconciler settle one paying purchase whose token says spent: exactly one wins the
// compare-and-set, the money is counted once, and the stored reply survives the winner's write.
func TestSettle_TwoSettlersEndWithOneWinner(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeSettleThen500)
	a := r.agent(agentOpts{})
	var first atomic.Bool
	r.chain.set(func(f *faultChain) {
		f.onInvalidate = func() { // the caller's, right before its own compare-and-set
			if !first.CompareAndSwap(false, true) {
				return
			}
			r.clk.Advance(71 * time.Second)
			if err := r.rec.Once(context.Background()); err != nil {
				t.Errorf("Once: %v", err)
			}
		}
	})

	res := r.pay(a, s.url("/nft/1"), "two-1")
	if res.Status != "paid_no_delivery" {
		t.Fatalf("caller's result = %+v", res)
	}
	if again := r.pay(a, s.url("/nft/1"), "two-1"); !reflect.DeepEqual(again, res) {
		t.Fatalf("replay differs: %+v, first %+v", again, res)
	}
	p := r.purchase(a, "two-1")
	if p.ReservationStatus != "committed" || r.reservationCount(a) != 1 || r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 || s.signed.Load() != 1 {
		t.Fatalf("reservation %s (%d rows), counter %d, wallet %d, signed %d", p.ReservationStatus, r.reservationCount(a), r.used(a), r.onChain(a), s.signed.Load())
	}
	raw := parseStored(t, p.Raw)
	if raw.Settlement.ResolvedBy != "reconciler" || raw.Settlement.ReplyStatus != 500 || raw.SellerResponse == nil || raw.SellerResponse.Status != 500 {
		t.Fatalf("raw = %s, want the reconciler's settlement with the stored 500 reply", p.Raw)
	}
}

// ADR 0068: a refusal with an unspent authorization still waits out the window, and the expiry names the refusal.
func TestSettle_SellerRefusalUnspent_WaitsThenExpiresWithReason(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(mode500)
	a := r.agent(agentOpts{})
	done := r.payAsync(context.Background(), a, s.url("/nft/1"), "refused-1")

	r.waitFor("the chain to be asked three times", func() bool { return r.chain.authorizationCalls() >= 3 })
	stillPaying := func(when string) {
		t.Helper()
		select {
		case res := <-done:
			t.Fatalf("%s: Pay answered inside the window: %+v", when, res)
		default:
		}
		p := r.purchase(a, "refused-1")
		if p.Status != "paying" || p.ReservationStatus != "reserved" || r.used(a) != 1_500_000 {
			t.Fatalf("%s: status %s, reservation %s, counter %d", when, p.Status, p.ReservationStatus, r.used(a))
		}
		raw := parseStored(t, p.Raw)
		if raw.SellerResponse == nil || raw.SellerResponse.Status != 500 || raw.Settlement.ReplyReason != "seller_error" {
			t.Fatalf("%s: the reply is not stored before settlement: %s", when, p.Raw)
		}
	}
	stillPaying("at once")

	// The signed window is 60 seconds from signing and the slack 10, so 68 seconds on is still inside it.
	r.clk.Advance(68 * time.Second)
	n := r.chain.authorizationCalls()
	r.waitFor("two more reads of the token", func() bool { return r.chain.authorizationCalls() >= n+2 })
	stillPaying("68 seconds on")

	r.clk.Advance(3 * time.Second)
	res := <-done
	if res.Status != "expired" || res.Reason != reasons.PaymentExpired || !res.Retryable || !strings.Contains(res.Message, "refused the payment (HTTP 500, seller_error)") {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "refused-1")
	if p.Status != "expired" || p.ReservationStatus != "released" || r.used(a) != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("status %s, reservation %s, counter %d, wallet %d", p.Status, p.ReservationStatus, r.used(a), r.onChain(a))
	}
}

// storedRaw is the part of a purchase's raw detail the settlement tests read.
type storedRaw struct {
	SellerResponse *purchases.SellerResponse `json:"seller_response"`
	Settlement     struct {
		ResolvedBy  string `json:"resolved_by"`
		ReplyStatus int    `json:"reply_status"`
		ReplyReason string `json:"reply_reason"`
	} `json:"settlement"`
}

func parseStored(t *testing.T, raw string) storedRaw {
	t.Helper()
	var s storedRaw
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatalf("raw %q: %v", raw, err)
	}
	return s
}

// B9: a crash after the signed payment is stored. The reconciler finishes it and nothing is paid twice.

// crashAfterPaying leaves a purchase paying: a seller that holds the payment, and a caller that goes away.
func crashAfterPaying(t *testing.T, r *rig, s *testSeller, a db.Agent, id string) {
	t.Helper()
	s.setMode(modeHold)
	ctx, cancel := context.WithCancel(context.Background())
	done := r.payAsync(ctx, a, s.url("/nft/1"), id)
	r.waitFor("the held payment to arrive", func() bool { return s.signed.Load() == 1 })
	cancel()
	res := <-done
	if res.Status != purchases.StatusPending || res.Reason != reasons.ProcessorUnavailable {
		t.Fatalf("the cancelled caller was told %+v, want pending", res)
	}
	p := r.purchase(a, id)
	if p.Status != "paying" || p.ReservationStatus != "reserved" || len(p.Signed) == 0 || strings.Contains(p.Raw, "signature") {
		t.Fatalf("purchase after the caller left: %+v", p)
	}
}

func TestCrash_AfterPayingStored_ReconcilerSettlesOnce(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	crashAfterPaying(t, r, s, a, "crash-1")

	s.settleHeld() // the seller put the payment on the chain after the gateway stopped listening
	r.clk.Advance(71 * time.Second)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.rec.Once(context.Background()); err != nil {
				t.Errorf("Once: %v", err)
			}
		}()
	}
	wg.Wait()
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.purchase(a, "crash-1")
	if p.Status != "paid_no_delivery" || p.ReservationStatus != "committed" || r.used(a) != 1_500_000 || r.onChain(a) != 10*unit-1_500_000 {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
	if s.signed.Load() != 1 {
		t.Fatalf("the seller saw %d payments; the reconciler must never resend", s.signed.Load())
	}
	if res := r.pay(a, s.url("/nft/1"), "crash-1"); res.Status != "paid_no_delivery" || res.Retryable {
		t.Fatalf("replay after the crash: %+v", res)
	}
}

func TestCrash_NeverUsed_ReconcilerExpires(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	crashAfterPaying(t, r, s, a, "never-1")

	r.clk.Advance(71 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.purchase(a, "never-1")
	if p.Status != "expired" || p.Reason != "payment_expired" || p.ReservationStatus != "released" || r.used(a) != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
	if res := r.pay(a, s.url("/nft/1"), "never-1"); res.Status != "expired" || !res.Retryable {
		t.Fatalf("replay: %+v", res)
	}
	s.setMode(modeOK)
	if res := r.pay(a, s.url("/nft/1"), "never-2"); res.Status != "approved" {
		t.Fatalf("new request ID after the expiry: %+v", res)
	}
}

func TestReconciler_ReservedTooLongExpires(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	out, err := r.budget.Reserve(context.Background(), budget.Request{AgentID: a.ID, DedupeKey: "stuck-1", Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: 1_500_000})
	if err != nil || out.Reservation == nil {
		t.Fatalf("Reserve: %+v, %v", out, err)
	}
	r.touch(a, "stuck-1")
	r.clk.Advance(2*time.Minute + time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.purchase(a, "stuck-1")
	if p.Status != "expired" || p.ReservationStatus != "released" || r.used(a) != 0 {
		t.Fatalf("purchase %+v, counter %d", p, r.used(a))
	}
}

func TestReconciler_SkipsFreshAndInWindow(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	if _, err := r.budget.Reserve(context.Background(), budget.Request{AgentID: a.ID, DedupeKey: "fresh-1", Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: unit}); err != nil {
		t.Fatal(err)
	}
	r.touch(a, "fresh-1")
	crashAfterPaying(t, r, s, a, "window-1")

	if err := r.rec.Once(context.Background()); err != nil { // nothing is ten seconds old yet
		t.Fatal(err)
	}
	r.clk.Advance(30 * time.Second) // both are old enough to list, neither is due
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := r.purchase(a, "fresh-1"); p.Status != "reserved" || p.ReservationStatus != "reserved" {
		t.Fatalf("a reserved purchase under two minutes old was touched: %+v", p)
	}
	if p := r.purchase(a, "window-1"); p.Status != "paying" {
		t.Fatalf("a paying purchase inside its window was touched: %+v", p)
	}
	if n := r.chain.authorizationCalls(); n != 0 {
		t.Fatalf("the reconciler asked the token %d times about a payment still inside its window", n)
	}
}

// ADR 0068: one pass pages through every due purchase, so 100 rows that stay paying cannot hide the rest.
func TestReconciler_PagesPastOneHundredStuckRows(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	ctx := context.Background()
	var stuck, due []string
	for i := range 100 {
		stuck = append(stuck, fmt.Sprintf("stuck-%03d", i))
	}
	for i := range 50 {
		due = append(due, fmt.Sprintf("due-%03d", i))
	}
	for _, key := range append(append([]string{}, stuck...), due...) {
		out, err := r.budget.Reserve(ctx, budget.Request{AgentID: a.ID, DedupeKey: key, Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: 10_000})
		if err != nil || out.Reservation == nil {
			t.Fatalf("Reserve %s: %+v, %v", key, out, err)
		}
	}
	// Paying, old enough to list and sorted first, but inside their signed window: the reconciler skips them.
	payment := fmt.Sprintf(`{"payment":{"from":"0x1","to":"0x2","nonce":"0x3","valid_before":%d}}`, r.clk.Now().Unix()+3600)
	if _, err := r.pool.Exec(ctx, `update purchases set status = 'paying', raw = raw || $2::jsonb, updated_at = $3
		where agent_id = $1 and dedupe_key like 'stuck-%'`, a.ID, payment, r.clk.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, "update purchases set updated_at = $2 where agent_id = $1 and dedupe_key like 'due-%'", a.ID, r.clk.Now()); err != nil {
		t.Fatal(err)
	}

	r.clk.Advance(2*time.Minute + time.Second)
	onePass, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := r.rec.Once(onePass); err != nil {
		t.Fatal(err)
	}
	for _, key := range due {
		if p := r.purchase(a, key); p.Status != "expired" || p.ReservationStatus != "released" {
			t.Fatalf("%s: status %s, reservation %s; the pass never reached it", key, p.Status, p.ReservationStatus)
		}
	}
	for _, key := range stuck {
		if p := r.purchase(a, key); p.Status != "paying" {
			t.Fatalf("%s: status %s, want paying inside its window", key, p.Status)
		}
	}
	if n := r.chain.authorizationCalls(); n != 0 {
		t.Fatalf("the reconciler asked the token %d times about payments still inside their window", n)
	}
}

func TestReconciler_PayingRowWithoutPaymentRecord_IsLoggedByID(t *testing.T) {
	logs := captureLogs(t)
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	crashAfterPaying(t, r, s, a, "norecord-1")
	if _, err := r.pool.Exec(context.Background(), "update purchases set raw = '{}' where agent_id = $1 and dedupe_key = 'norecord-1'", a.ID); err != nil {
		t.Fatal(err)
	}

	r.clk.Advance(71 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id := r.purchase(a, "norecord-1").ID.String(); !strings.Contains(logs.String(), id) {
		t.Fatalf("a paying purchase with no payment record was skipped without a log line naming %s: %s", id, logs.String())
	}
}

func TestReconciler_RunStopsWithItsContext(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.rec.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after its context ended")
	}
}

// Secrets never leave the gateway: not in a stored detail, a result or a log line.

// Failures between the reserve and the stored payment must release the reservation and send nothing.

func TestPay_ReconcilerExpiresBeforeStore_NothingSent(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	r.chain.set(func(f *faultChain) {
		f.beforeSign = func(context.Context) { // the reconciler gives up on this purchase while Pay is still signing
			r.touch(a, "late-1")
			r.clk.Advance(2*time.Minute + time.Second)
			if err := r.rec.Once(context.Background()); err != nil {
				t.Errorf("Once: %v", err)
			}
		}
	})

	res := r.pay(a, s.url("/nft/1"), "late-1")
	if res.Status != "expired" || !res.Retryable {
		t.Fatalf("result = %+v, want expired", res)
	}
	if s.signed.Load() != 0 {
		t.Fatalf("the seller received %d signed payments for a purchase the reconciler had released", s.signed.Load())
	}
	p := r.purchase(a, "late-1")
	if p.Status != "expired" || p.ReservationStatus != "released" || len(p.Signed) != 0 || r.used(a) != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("purchase %+v, counter %d, wallet %d", p, r.used(a), r.onChain(a))
	}
}

func TestPay_SignRefusesRequirements_ReleasesAsSellerError(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	r.chain.set(func(f *faultChain) { f.signErr = wallet.ErrUnsupportedRequirements })

	res := r.pay(a, s.url("/nft/1"), "refused-1")
	if res.Status != "declined" || res.Reason != reasons.SellerError || !res.Retryable {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "refused-1")
	if p.Status != "declined" || p.Reason != "seller_error" || p.ReservationStatus != "released" || r.used(a) != 0 || s.signed.Load() != 0 {
		t.Fatalf("purchase %+v, counter %d, signed %d", p, r.used(a), s.signed.Load())
	}
}

func TestPay_SignFails_ReleasesAsUnknown(t *testing.T) {
	logs := captureLogs(t)
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	r.chain.set(func(f *faultChain) { f.signErr = errors.New("signer exploded") })

	res := r.pay(a, s.url("/nft/1"), "fault-1")
	if res.Status != "declined" || res.Reason != reasons.Unknown || res.Retryable {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "fault-1")
	if p.Status != "declined" || p.Reason != "unknown" || p.ReservationStatus != "released" || r.used(a) != 0 || s.signed.Load() != 0 {
		t.Fatalf("purchase %+v, counter %d, signed %d", p, r.used(a), s.signed.Load())
	}
	if !strings.Contains(logs.String(), "signer exploded") {
		t.Fatal("the fault was not logged")
	}
}

// A caller that leaves after the reserve did not make the purchase fail: it stays reserved, is answered pending
// and is expired by the reconciler, so the same request ID is never stuck on a permanent unknown.
func TestPay_CallerLeavesAfterReserve_StaysReservedAndPending(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.chain.set(func(f *faultChain) { f.beforeSign = func(context.Context) { cancel() } })
	r.syncClock()

	res, err := r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: "gone-1"})
	if err != nil || res.Status != purchases.StatusPending || res.Reason != reasons.ProcessorUnavailable {
		t.Fatalf("result = %+v, %v, want pending", res, err)
	}
	if p := r.purchase(a, "gone-1"); p.Status != "reserved" || p.ReservationStatus != "reserved" || s.signed.Load() != 0 {
		t.Fatalf("purchase %+v, signed %d", p, s.signed.Load())
	}

	r.chain.set(func(f *faultChain) { f.beforeSign = nil })
	r.touch(a, "gone-1")
	r.clk.Advance(2*time.Minute + time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := r.pay(a, s.url("/nft/1"), "gone-1"); res.Status != "expired" || !res.Retryable {
		t.Fatalf("replay after the reconciler: %+v", res)
	}
	if res := r.pay(a, s.url("/nft/1"), "gone-2"); res.Status != "approved" {
		t.Fatalf("new request ID: %+v", res)
	}
}

func TestPay_NoSignatureInRowsResultsOrLogs(t *testing.T) {
	logs := captureLogs(t)
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	var all []string
	for i, mode := range []string{modeOK, modeSettleThen500, mode500, modeBadHeader} {
		s.setMode(mode)
		id := fmt.Sprintf("secret-%d", i)
		failing := errors.New("node unreachable")
		if mode != mode500 {
			failing = nil // a payment left paying with an unreadable chain logs its error
		}
		r.chain.set(func(f *faultChain) { f.authErr = failing })
		res := r.pay(a, s.url("/nft/1"), id)
		all = append(all, fmt.Sprintf("%+v", res), r.purchase(a, id).Raw)
	}
	// A failing node whose error carries a provider key in its URL.
	leaky := &faultChain{Chain: wallet.NewChain(urlErrBackend{}, chaintest.ChainID, chaintest.Token, r.clk, nil)}
	svc := purchases.NewService(r.pool, r.clk, r.budget, leaky, r.sealer, testKey, purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"}})
	if res, err := svc.Pay(context.Background(), a, purchases.Input{URL: s.url("/nft/1"), RequestID: "leaky-1"}); err != nil || res.Reason != reasons.ProcessorUnavailable {
		t.Fatalf("leaky chain: %+v, %v", res, err)
	}
	all = append(all, logs.String())

	signatures := s.sawSignatures()
	if len(signatures) != 4 {
		t.Fatalf("seller saw %d signatures, want 4", len(signatures))
	}
	// The REST detail is the stored raw passed through, and internal/api's tests plant a marker in signed_payment
	// to prove the routes never return it.
	haystack := strings.Join(all, "\n")
	for _, sig := range signatures {
		if strings.Contains(haystack, strings.TrimPrefix(sig, "0x")) {
			t.Fatalf("a signature appears in a row, a result or a log line")
		}
	}
	if strings.Contains(haystack, "provider-key-123") {
		t.Fatal("a provider key from an RPC error appears in a log line")
	}
	for _, p := range []string{"secret-0", "secret-1"} {
		var n int
		if err := r.pool.QueryRow(context.Background(), "select count(*) from purchases where dedupe_key = $1 and raw::text like '%0x%'", p).Scan(&n); err != nil || n != 1 {
			t.Fatalf("expected the non-secret payment record in %s: %d, %v", p, n, err)
		}
	}
}

type urlErrBackend struct{}

func (urlErrBackend) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return nil, &url.Error{Op: "Post", URL: "https://rpc.example/v3/provider-key-123", Err: errors.New("connection refused")}
}

func (urlErrBackend) ChainID(context.Context) (*big.Int, error) {
	return nil, &url.Error{Op: "Post", URL: "https://rpc.example/v3/provider-key-123", Err: errors.New("connection refused")}
}
