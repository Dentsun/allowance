//go:build integration

package purchases_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/secretscan"
	"github.com/Dentsun/allowance/internal/wallet"
)

const grantMicro = 2 * unit

// faucetPool is a pool key made in the test, so no key is ever in the repository.
type faucetPool struct {
	key     *ecdsa.PrivateKey
	address string
}

func newFaucetPool(t *testing.T) faucetPool {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return faucetPool{k, crypto.PubkeyToAddress(k.PublicKey).Hex()}
}

// withFaucet is a Service and Reconciler on the rig's pool and chain whose faucet signs with the pool key and sends
// through relayer. A zero pool leaves the faucet without a key.
func (r *rig) withFaucet(p faucetPool, relayer wallet.Relayer) *purchases.Reconciler {
	settings := purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, Relayer: relayer}
	if p.key != nil {
		settings.Faucet = wallet.NewChain(r.anvil.Client, chaintest.ChainID, chaintest.Token, r.clk, wallet.NewKeySigner(p.key))
		settings.FaucetPool = crypto.PubkeyToAddress(p.key.PublicKey)
	}
	return purchases.NewReconciler(purchases.NewService(r.pool, r.clk, r.budget, r.chain, r.sealer, testKey, settings))
}

// grant writes a pending grant for a new agent with an empty wallet, as POST /v1/agents does on a hosted gateway.
func (r *rig) grant() (db.Agent, uuid.UUID) {
	r.t.Helper()
	ctx := context.Background()
	a := r.agent(agentOpts{mint: -1})
	now := r.clk.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	id := uuid.Must(uuid.NewV7())
	nonce := wallet.Nonce(id)
	err := r.q.EnsureFaucetDay(ctx, day)
	if err == nil {
		_, err = r.q.TakeFaucetSlot(ctx, db.TakeFaucetSlotParams{UsageDate: day, Cap: 50})
	}
	if err == nil {
		err = r.q.InsertFaucetGrant(ctx, db.InsertFaucetGrantParams{ID: id, AgentID: a.ID, AmountMicro: grantMicro, Nonce: nonce[:], UsageDate: day, CreatedAt: now})
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return a, id
}

type grantRow struct {
	Status, Reason, TxHash string
	DayGranted             int
}

func (r *rig) grantRow(id uuid.UUID) grantRow {
	r.t.Helper()
	var g grantRow
	err := r.pool.QueryRow(context.Background(), `select g.status, g.reason, g.tx_hash, d.granted
		from faucet_grants g join faucet_days d on d.usage_date = g.usage_date where g.id = $1`, id).
		Scan(&g.Status, &g.Reason, &g.TxHash, &g.DayGranted)
	if err != nil {
		r.t.Fatal(err)
	}
	return g
}

func TestFaucet_SendsOnce_LostReplySettledByAuthorizationState(t *testing.T) {
	r := newRig(t)
	p := newFaucetPool(t)
	r.anvil.Mint(t, p.address, 10*unit)
	relayer := &scriptedRelayer{inner: wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token), loseReply: true}
	rec := r.withFaucet(p, relayer)
	a, id := r.grant()

	r.syncClock()
	r.once(rec)
	if got := r.grantRow(id); got.Status != "sent" || got.TxHash != "" {
		t.Fatalf("after a lost reply: %q with tx %q; want sent with no hash", got.Status, got.TxHash)
	}
	for range 2 {
		r.clk.Advance(pastReconcileAfter)
		r.once(rec)
	}
	if got := r.grantRow(id); got.Status != "confirmed" || got.DayGranted != 1 {
		t.Fatalf("after the reconciler: %q, day count %d; want confirmed and 1", got.Status, got.DayGranted)
	}
	if relayer.calls.Load() != 1 {
		t.Fatalf("relayer called %d times, want 1: a sent grant is never sent again", relayer.calls.Load())
	}
	if got := r.onChain(a); got != grantMicro {
		t.Fatalf("the agent's wallet holds %d, want one grant of %d", got, grantMicro)
	}
	if got := r.anvil.BalanceOf(t, p.address); got != 10*unit-grantMicro {
		t.Fatalf("the pool holds %d, want %d", got, 10*unit-grantMicro)
	}
}

func TestFaucet_SendsAndConfirms(t *testing.T) {
	r := newRig(t)
	p := newFaucetPool(t)
	r.anvil.Mint(t, p.address, 3*unit) // enough for one grant, not two
	relayer := &scriptedRelayer{inner: wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token)}
	rec := r.withFaucet(p, relayer)
	first, firstID := r.grant()
	_, secondID := r.grant()

	r.syncClock()
	r.once(rec)
	if got := r.grantRow(firstID); got.Status != "sent" || !txHash(got.TxHash) {
		t.Fatalf("first grant %q with tx %q; want sent with a hash", got.Status, got.TxHash)
	}
	// The pass counts what it already sent against the pool, whatever the cached balance says.
	if got := r.grantRow(secondID); got.Status != "failed" || got.Reason != "pool_empty" {
		t.Fatalf("second grant %q (%q); want failed with pool_empty", got.Status, got.Reason)
	}
	r.clk.Advance(pastReconcileAfter)
	r.once(rec)
	if got := r.grantRow(firstID); got.Status != "confirmed" || got.DayGranted != 1 {
		t.Fatalf("first grant %q, day count %d; want confirmed and 1", got.Status, got.DayGranted)
	}
	if got := r.onChain(first); got != grantMicro || relayer.calls.Load() != 1 {
		t.Fatalf("wallet %d after %d relays; want %d after 1", got, relayer.calls.Load(), grantMicro)
	}
}

func TestFaucet_PoolEmpty_FailsAndReleasesSlot(t *testing.T) {
	for name, p := range map[string]faucetPool{"pool below the grant": newFaucetPool(t), "no key": {}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if p.key != nil {
				r.anvil.Mint(t, p.address, grantMicro-1)
			}
			relayer := &scriptedRelayer{inner: wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token)}
			rec := r.withFaucet(p, relayer)
			a, id := r.grant()
			r.once(rec)
			if got := r.grantRow(id); got.Status != "failed" || got.Reason != "pool_empty" || got.DayGranted != 0 {
				t.Fatalf("grant %q (%q), day count %d; want failed with pool_empty and the slot back", got.Status, got.Reason, got.DayGranted)
			}
			r.once(rec)
			if got := r.grantRow(id); got.DayGranted != 0 || relayer.calls.Load() != 0 || r.onChain(a) != 0 {
				t.Fatalf("a second pass changed something: day count %d, %d relays", got.DayGranted, relayer.calls.Load())
			}
		})
	}
}

func TestFaucet_NeverLanded_FailsAfterWindowAndReleasesSlot(t *testing.T) {
	r := newRig(t)
	p := newFaucetPool(t)
	r.anvil.Mint(t, p.address, 10*unit)
	relayer := &scriptedRelayer{} // fails without sending
	rec := r.withFaucet(p, relayer)
	a, id := r.grant()

	r.syncClock()
	r.once(rec)
	r.clk.Advance(pastReconcileAfter)
	r.once(rec)
	if got := r.grantRow(id); got.Status != "sent" || got.DayGranted != 1 {
		t.Fatalf("inside the window: %q, day count %d; want sent and 1", got.Status, got.DayGranted)
	}
	r.clk.Advance(5 * time.Minute)
	r.once(rec)
	if got := r.grantRow(id); got.Status != "failed" || got.Reason != "expired" || got.DayGranted != 0 {
		t.Fatalf("past the window: %q (%q), day count %d; want failed, expired, slot back", got.Status, got.Reason, got.DayGranted)
	}
	if relayer.calls.Load() != 1 || r.onChain(a) != 0 {
		t.Fatalf("%d relays and %d in the wallet; want 1 and none", relayer.calls.Load(), r.onChain(a))
	}
}

func TestFaucet_KeyNeverLogged(t *testing.T) {
	logs := captureLogs(t)
	r := newRig(t)
	p := newFaucetPool(t)
	r.anvil.Mint(t, p.address, 10*unit)
	_, sent := r.grant()
	r.syncClock()
	r.once(r.withFaucet(p, wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token)))
	_, lost := r.grant()
	r.once(r.withFaucet(p, &scriptedRelayer{inner: wallet.NewUnlockedRelayer(r.anvil.RPC, chaintest.Token), loseReply: true}))
	r.clk.Advance(pastReconcileAfter)
	r.once(r.withFaucet(p, &scriptedRelayer{}))
	if r.grantRow(sent).Status != "confirmed" || r.grantRow(lost).Status != "confirmed" {
		t.Fatal("the grants did not go through the send and the lost-reply paths")
	}
	if logs.String() == "" {
		t.Fatal("nothing was logged: the scan would read nothing")
	}
	known := []secretscan.Known{{Label: "faucet key", Value: hex.EncodeToString(crypto.FromECDSA(p.key))}}
	if found := secretscan.Scan([]secretscan.Source{{Name: "gateway log", Text: logs.String()}}, known); len(found) != 0 {
		t.Fatalf("secrets in the log: %v", found)
	}
}
