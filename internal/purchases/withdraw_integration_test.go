//go:build integration

package purchases_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
)

// The reconciler leaves a row alone for 10 seconds after its last change; past this it is due.
const pastReconcileAfter = 11 * time.Second

// scriptedRelayer stands in for the gateway's relayer. With no inner relayer it fails without sending; with one and
// loseReply set, it sends the real transfer and then fails, as a reply lost on the way back does.
type scriptedRelayer struct {
	inner     wallet.Relayer
	loseReply bool
	calls     atomic.Int32
}

func (s *scriptedRelayer) Mode() string { return "scripted" }

func (s *scriptedRelayer) Relay(ctx context.Context, a wallet.Authorization, sig []byte) (common.Hash, error) {
	s.calls.Add(1)
	if s.inner == nil {
		return common.Hash{}, errors.New("node refused the transaction")
	}
	hash, err := s.inner.Relay(ctx, a, sig)
	if err == nil && s.loseReply {
		return common.Hash{}, errors.New("reply lost")
	}
	return hash, err
}

// withRelayer is a second Service and Reconciler on the rig's pool, budget, chain and sealer with another relayer.
func (r *rig) withRelayer(relayer wallet.Relayer) (*purchases.Service, *purchases.Reconciler) {
	svc := purchases.NewService(r.pool, r.clk, r.budget, r.chain, r.sealer, testKey,
		purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"}, Relayer: relayer})
	return svc, purchases.NewReconciler(svc)
}

func (r *rig) withdraw(a db.Agent, to string, micros int64) (db.Withdrawal, *budget.Decline, error) {
	return r.withdrawWith(r.svc, a, to, micros)
}

// withdrawWith runs a withdrawal as the REST handler does: under the agent lock in one transaction, then the submit
// once that has committed. The error is Withdraw's, or else the submit's.
func (r *rig) withdrawWith(svc *purchases.Service, a db.Agent, to string, micros int64) (db.Withdrawal, *budget.Decline, error) {
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return db.Withdrawal{}, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	agent, err := q.LockAgent(ctx, a.ID)
	if err != nil {
		return db.Withdrawal{}, nil, err
	}
	w, d, err := svc.Withdraw(ctx, q, agent, common.HexToAddress(to), micros, uuid.NewString())
	if err != nil || d != nil {
		return w, d, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.Withdrawal{}, nil, err
	}
	return w, nil, svc.SubmitWithdrawal(ctx, w.ID)
}

func (r *rig) withdrawal(id uuid.UUID) db.Withdrawal {
	r.t.Helper()
	var w db.Withdrawal
	err := r.pool.QueryRow(context.Background(), "select status, tx_hash, amount_micro from withdrawals where id = $1", id).Scan(&w.Status, &w.TxHash, &w.AmountMicro)
	if err != nil {
		r.t.Fatal(err)
	}
	return w
}

func (r *rig) withdrawalCount(a db.Agent) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from withdrawals where agent_id = $1", a.ID).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) reservedTotal(a db.Agent) int64 {
	r.t.Helper()
	n, err := r.q.WalletReservedTotal(context.Background(), a.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) once(rec *purchases.Reconciler) {
	r.t.Helper()
	if err := rec.Once(context.Background()); err != nil {
		r.t.Fatalf("reconciler: %v", err)
	}
}

func freshAddress(t *testing.T) string {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(k.PublicKey).Hex()
}

func TestWithdraw_MovesUSDCOnce(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	to := freshAddress(t)

	w, d, err := r.withdraw(a, to, 2*unit)
	if err != nil || d != nil {
		t.Fatalf("withdraw: %+v, %v", d, err)
	}
	if got := r.withdrawal(w.ID); got.Status != "submitted" || !txHash(got.TxHash) {
		t.Fatalf("after the submit: status %q, tx %q; want submitted with a hash", got.Status, got.TxHash)
	}
	r.clk.Advance(pastReconcileAfter)
	r.once(r.rec)
	if got := r.withdrawal(w.ID).Status; got != "confirmed" {
		t.Fatalf("after the reconciler: %q, want confirmed", got)
	}
	if got := r.anvil.BalanceOf(t, to); got != 2*unit {
		t.Fatalf("destination holds %d, want %d", got, 2*unit)
	}
	if got := r.onChain(a); got != 8*unit {
		t.Fatalf("wallet holds %d, want %d", got, 8*unit)
	}
	r.clk.Advance(pastReconcileAfter)
	r.once(r.rec)
	if got := r.withdrawal(w.ID).Status; got != "confirmed" || r.anvil.BalanceOf(t, to) != 2*unit || r.onChain(a) != 8*unit {
		t.Fatalf("a second reconciler pass changed something: %q", got)
	}
	if got := r.used(a); got != 0 {
		t.Fatalf("the daily counter is %d; a withdrawal must not count against it", got)
	}
	if got := r.reservedTotal(a); got != 0 {
		t.Fatalf("a confirmed withdrawal still holds %d", got)
	}
}

// ADR 0102: a provider-held wallet's withdrawal is signed by the custody provider. A signature from another key is
// refused by the chain's check and nothing is sent; the row stays pending for the reconciler.
func TestWithdraw_ProviderHeld_SignsThroughTheProvider(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{providerHeld: true})
	to := freshAddress(t)

	w, d, err := r.withdraw(a, to, 2*unit)
	if err != nil || d != nil {
		t.Fatalf("withdraw: %+v, %v", d, err)
	}
	if got := r.withdrawal(w.ID); got.Status != "submitted" || r.cdp.Signs() != 1 {
		t.Fatalf("status %q after %d provider signatures, want submitted after 1", got.Status, r.cdp.Signs())
	}
	if got := r.anvil.BalanceOf(t, to); got != 2*unit || !r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(w.ID)) {
		t.Fatalf("destination holds %d, want %d with the nonce used", got, 2*unit)
	}

	r.cdp.SignWithWrongKey(true)
	w2, d, err := r.withdraw(a, to, unit)
	if err == nil || d != nil || errors.Is(err, wallet.ErrProviderUnavailable) {
		t.Fatalf("a wrong-key withdrawal: %+v, %v; want the chain's refusal", d, err)
	}
	if got := r.withdrawal(w2.ID); got.Status != "pending" || got.TxHash != "" {
		t.Fatalf("a wrong-key withdrawal is %q with tx %q, want pending and unsent", got.Status, got.TxHash)
	}
	if got := r.anvil.BalanceOf(t, to); got != 2*unit || r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(w2.ID)) {
		t.Fatalf("the wrong-key withdrawal moved money: destination holds %d", got)
	}
}

func TestWithdraw_RacingPayX402_NeverBelowReservations(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{mint: 5 * unit})
	to := freshAddress(t)
	const price, pays, withdrawal = 1_500_000, 3, 2 * unit // 3 x 1.50 + 2.00 is more than 5.00

	r.syncClock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make([]purchases.Result, pays)
	var (
		wg          sync.WaitGroup
		w           db.Withdrawal
		wDecline    *budget.Decline
		wErr        error
		payErrsSeen atomic.Int32
	)
	for i := range pays {
		wg.Go(func() {
			<-start
			res, err := r.svc.Pay(ctx, a, purchases.Input{URL: s.url("/nft/1"), RequestID: fmt.Sprintf("race-%d", i)})
			if err != nil {
				payErrsSeen.Add(1)
			}
			results[i] = res
		})
	}
	wg.Go(func() {
		<-start
		w, wDecline, wErr = r.withdraw(a, to, withdrawal)
	})
	close(start)
	wg.Wait()
	if payErrsSeen.Load() != 0 || wErr != nil {
		t.Fatalf("pay errors %d, withdraw error %v", payErrsSeen.Load(), wErr)
	}

	var approved int64
	for i, res := range results {
		p := r.purchase(a, fmt.Sprintf("race-%d", i))
		switch p.Status {
		case "approved":
			approved += p.AmountMicro
		case "declined":
		default:
			t.Fatalf("payment %d ended %q (%+v); only approved or declined are allowed", i, p.Status, res)
		}
	}
	var withdrawn int64
	if wDecline == nil {
		withdrawn = withdrawal
	}
	if approved+withdrawn > 5*unit {
		t.Fatalf("approved %d plus withdrawn %d is over the 5.00 the wallet held", approved, withdrawn)
	}
	if wDecline == nil {
		r.clk.Advance(pastReconcileAfter)
		r.once(r.rec)
		if got := r.withdrawal(w.ID).Status; got != "confirmed" {
			t.Fatalf("withdrawal %q, want confirmed", got)
		}
	}
	if got := r.onChain(a); got != 5*unit-approved-withdrawn {
		t.Fatalf("wallet holds %d, want 5.00 less %d approved and %d withdrawn", got, approved, withdrawn)
	}
}

func TestWithdraw_LostReply_SettledByAuthorizationState(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	to := freshAddress(t)
	svc, rec := r.withRelayer(&scriptedRelayer{inner: wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token), loseReply: true})

	w, d, err := r.withdrawWith(svc, a, to, 3*unit)
	if err == nil || d != nil {
		t.Fatalf("withdraw: %+v, %v; want the lost reply's error", d, err)
	}
	if got := r.withdrawal(w.ID); got.Status != "pending" || got.TxHash != "" {
		t.Fatalf("after a lost reply: status %q, tx %q; want pending with no hash", got.Status, got.TxHash)
	}
	var invalidated atomic.Bool
	r.chain.set(func(f *faultChain) {
		f.onInvalidate = func() {
			invalidated.Store(true)
			if got := r.withdrawal(w.ID).Status; got == "confirmed" {
				t.Error("the cached balance was dropped after the withdrawal was already confirmed")
			}
		}
	})
	r.clk.Advance(pastReconcileAfter)
	r.once(rec)
	if got := r.withdrawal(w.ID); got.Status != "confirmed" || got.TxHash != "" {
		t.Fatalf("after the reconciler: status %q, tx %q; want confirmed with no hash", got.Status, got.TxHash)
	}
	if !invalidated.Load() {
		t.Fatal("the reconciler did not drop the cached balance before confirming")
	}
	if got := r.anvil.BalanceOf(t, to); got != 3*unit || r.onChain(a) != 7*unit {
		t.Fatalf("destination %d and wallet %d; want one transfer of 3.00", got, r.onChain(a))
	}
}

func TestWithdraw_NeverSent_FailsAfterWindow(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	relayer := &scriptedRelayer{}
	svc, rec := r.withRelayer(relayer)

	w, d, err := r.withdrawWith(svc, a, freshAddress(t), 3*unit)
	if err == nil || d != nil {
		t.Fatalf("withdraw: %+v, %v; want the relay error", d, err)
	}
	if got := r.reservedTotal(a); got != 3*unit {
		t.Fatalf("a pending withdrawal holds %d, want %d", got, 3*unit)
	}
	r.clk.Advance(pastReconcileAfter)
	r.once(rec)
	if got := r.withdrawal(w.ID).Status; got != "pending" {
		t.Fatalf("inside the window: %q, want pending", got)
	}
	r.clk.Advance(5 * time.Minute)
	r.once(rec)
	if got := r.withdrawal(w.ID).Status; got != "failed" {
		t.Fatalf("past the window: %q, want failed", got)
	}
	if got := r.reservedTotal(a); got != 0 {
		t.Fatalf("a failed withdrawal still holds %d", got)
	}
	if relayer.calls.Load() != 1 {
		t.Fatalf("relayer called %d times, want 1: nothing is ever sent again", relayer.calls.Load())
	}
	if _, d, err := r.withdraw(a, freshAddress(t), 10*unit); err != nil || d != nil {
		t.Fatalf("the full balance no longer fits: %+v, %v", d, err)
	}
}

func TestWithdraw_OverAvailable_Refused(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{mint: 5 * unit})
	if out, err := r.budget.Reserve(context.Background(), budget.Request{
		AgentID: a.ID, DedupeKey: "open", Rail: "x402", Source: "wallet", SellerHost: "localhost", Currency: "USDC", AmountMicro: 2 * unit,
	}); err != nil || out.Decline != nil {
		t.Fatalf("reserve: %+v, %v", out.Decline, err)
	}
	relayer := &scriptedRelayer{}
	svc, _ := r.withRelayer(relayer)
	if _, _, err := r.withdrawWith(svc, a, freshAddress(t), 2*unit); err == nil {
		t.Fatal("the never-sent withdrawal reported a send")
	}

	_, d, err := r.withdrawWith(svc, a, freshAddress(t), 1_010_000)
	if err != nil || d == nil {
		t.Fatalf("withdraw 1.01: %+v, %v; want a decline", d, err)
	}
	want := map[string]int64{"amount_micro": 1_010_000, "balance_micro": 5 * unit, "reserved_micro": 4 * unit, "available_micro": unit}
	if d.Rule != budget.RuleFunds || fmt.Sprint(d.Values) != fmt.Sprint(want) {
		t.Fatalf("decline %+v, want rule %s with %v", d, budget.RuleFunds, want)
	}
	if got := r.withdrawalCount(a); got != 1 {
		t.Fatalf("%d withdrawal rows, want only the pending one", got)
	}
	if relayer.calls.Load() != 1 {
		t.Fatalf("relayer called %d times, want 1", relayer.calls.Load())
	}
}

func TestWithdraw_Off_WithoutRelayer(t *testing.T) {
	r := newRig(t)
	a := r.agent(agentOpts{})
	svc, _ := r.withRelayer(nil)
	if _, _, err := r.withdrawWith(svc, a, freshAddress(t), unit); !errors.Is(err, purchases.ErrWithdrawalsOff) {
		t.Fatalf("withdraw without a relayer: %v, want ErrWithdrawalsOff", err)
	}
	if got := r.withdrawalCount(a); got != 0 {
		t.Fatalf("%d withdrawal rows, want none", got)
	}
}

func txHash(s string) bool {
	b, err := hexutil.Decode(s)
	return err == nil && len(b) == common.HashLength
}
