// Package issuertest is the suite every issuer implementation must pass: the fake and the Drizzle adapter.
// It uses only the Issuer interface and the hooks an Env supplies, so it never imports an implementation.
package issuertest

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/reasons"
)

// Env is one fresh issuer world for one subtest. The implementation fills the hooks from whatever it has: the
// fake from its own state, an adapter from the issuer's API.
type Env struct {
	Issuer issuer.Issuer
	// Conn is a working key pair for an owner whose main balance is empty.
	Conn issuer.Connection
	// NoScope is a key pair for the same owner that the issuer accepts but whose token lacks the sub-accounts scope.
	NoScope issuer.Connection
	// Fund adds micros to Conn's main balance.
	Fund func(micros int64)
	// Revoke makes the issuer reject Conn's key pair from now on, tokens already issued included.
	Revoke func()
	// Outage makes every call fail the way a 5xx or a timeout does, from now on.
	Outage func()
	// Limits reads back what the issuer stored for an agent: the per-purchase cap and the daily limit in cents, and the expiry.
	Limits func(t *testing.T, issuerAgentID string) (perTxnCents, dailyCents int64, expiresAt *time.Time)
	// CloseWithin is how long an offboarded agent may take to reach closed. Zero means 10 seconds.
	CloseWithin time.Duration
}

const (
	cent  = 10_000
	money = 100 * 100 * cent // 100.00 in micros
)

var (
	refSeq     atomic.Int64
	cardNumber = regexp.MustCompile(`^[0-9]{16}$`)
	cardExpiry = regexp.MustCompile(`^[0-9]{2}(0[1-9]|1[0-2])$`)
)

// Run runs the suite. newEnv is called once per subtest.
func Run(t *testing.T, newEnv func(t *testing.T) Env) {
	t.Helper()
	cases := []struct {
		name string
		run  func(t *testing.T, e Env)
	}{
		{"Verify_ReturnsTheOwnersAccount_B10", verifyReturnsAccount},
		{"Verify_WrongSecret_IsBroken", verifyWrongSecret},
		{"Verify_MissingScope", verifyMissingScope},
		{"Onboard_Idempotent_NoSecondAgentOrAllocation", onboardIdempotent},
		{"Onboard_DifferentBody_IsConflict", onboardConflict},
		{"Onboard_AllocationAboveFunds_IsRefusedNotAnError", onboardRefusedAllocation},
		{"Onboard_Concurrent_OneAgentOneAllocation", onboardConcurrent},
		{"ReplaceCard_ReturnsACardWithANumber", replaceCard},
		{"Allocate_AboveFunds_ThenSucceedsAfterFunding", allocateAboveFunds},
		{"Allocate_SameKeyMovesNothingTwice", allocateIdempotent},
		{"Allocate_SubCent_IsInvalid", allocateSubCent},
		{"Return_MovesBack_AndRefusesMoreThanAvailable", returnMoney},
		{"SyncRules_Accepted_B13", syncRules},
		{"Freeze_ThenUnfreeze_B13", freeze},
		{"Offboard_ReturnsTheRest_AndRefusesFurtherCalls_B17", offboard},
		{"UnknownAgent_IsNotFound", unknownAgent},
		{"Revoked_EveryCallIsBroken_B21", revoked},
		{"ErrorsMapToReasons", errorsMapToReasons},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newEnv(t)) })
	}
}

func spec(allocation int64) issuer.AgentSpec {
	n := refSeq.Add(1)
	return issuer.AgentSpec{
		ID:                      fmt.Sprintf("agent-ref-%d", n),
		Name:                    fmt.Sprintf("Agent %d", n),
		Rules:                   issuer.Rules{PerPurchaseCapMicros: money / 4, DailyLimitMicros: money},
		OpeningAllocationMicros: allocation,
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func isErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func mainBalance(t *testing.T, e Env) int64 {
	t.Helper()
	a, err := e.Issuer.Account(t.Context(), e.Conn)
	noErr(t, err)
	return a.AvailableMicros
}

func agentBalance(t *testing.T, e Env, id string) issuer.Balance {
	t.Helper()
	b, err := e.Issuer.Balance(t.Context(), e.Conn, id)
	noErr(t, err)
	return b
}

func onboard(t *testing.T, e Env, a issuer.AgentSpec) issuer.IssuerAgent {
	t.Helper()
	got, err := e.Issuer.Onboard(t.Context(), e.Conn, a)
	noErr(t, err)
	return got
}

func verifyReturnsAccount(t *testing.T, e Env) {
	e.Fund(5 * money)
	got, err := e.Issuer.Verify(t.Context(), e.Conn)
	noErr(t, err)
	if got.ID == "" || got.ID != e.Conn.AccountID || got.AvailableMicros != 5*money {
		t.Errorf("Verify = %+v, want account %q with %d micros", got, e.Conn.AccountID, 5*money)
	}
	if mainBalance(t, e) != 5*money {
		t.Errorf("Account disagrees with Verify")
	}
}

func verifyWrongSecret(t *testing.T, e Env) {
	bad := e.Conn
	bad.Secret += "-wrong"
	_, err := e.Issuer.Verify(t.Context(), bad)
	isErr(t, err, issuer.ErrBroken)
}

func verifyMissingScope(t *testing.T, e Env) {
	_, err := e.Issuer.Verify(t.Context(), e.NoScope)
	isErr(t, err, issuer.ErrMissingScope)
	_, err = e.Issuer.Onboard(t.Context(), e.NoScope, spec(0))
	isErr(t, err, issuer.ErrMissingScope)
}

func onboardIdempotent(t *testing.T, e Env) {
	e.Fund(10 * money)
	a := spec(3 * money)
	first := onboard(t, e, a)
	if first.ID == "" || first.Allocation != issuer.AllocationAllocated || first.Status != issuer.StatusActive {
		t.Fatalf("first Onboard = %+v, want an active agent with the allocation made", first)
	}
	if first.Card == nil || !cardNumber.MatchString(first.Card.Number) || !cardExpiry.MatchString(first.Card.Expiry) ||
		first.Card.Last4 != first.Card.Number[12:] {
		t.Fatalf("first Onboard card (last four %q): want a 16-digit number, YYMM expiry and the last four", first.Card.Last4)
	}

	again := onboard(t, e, a)
	if again.ID != first.ID {
		t.Errorf("replay made agent %q, want %q", again.ID, first.ID)
	}
	if again.Card != nil && again.Card.Number != "" {
		t.Error("a replay returned a card number; only the reply that issued it may")
	}
	if got := mainBalance(t, e); got != 7*money {
		t.Errorf("main balance after replay = %d, want %d (one allocation)", got, 7*money)
	}
	if got := agentBalance(t, e, first.ID).AvailableMicros; got != 3*money {
		t.Errorf("agent balance after replay = %d, want %d", got, 3*money)
	}
}

func onboardConflict(t *testing.T, e Env) {
	e.Fund(10 * money)
	a := spec(money)
	onboard(t, e, a)
	for name, other := range map[string]issuer.AgentSpec{
		"allocation": {ID: a.ID, Name: a.Name, Rules: a.Rules, OpeningAllocationMicros: 2 * money},
		"name":       {ID: a.ID, Name: a.Name + "x", Rules: a.Rules, OpeningAllocationMicros: money},
		"rules": {ID: a.ID, Name: a.Name, OpeningAllocationMicros: money,
			Rules: issuer.Rules{PerPurchaseCapMicros: money / 2, DailyLimitMicros: money}},
	} {
		_, err := e.Issuer.Onboard(t.Context(), e.Conn, other)
		if !errors.Is(err, issuer.ErrConflict) {
			t.Errorf("%s changed: error = %v, want ErrConflict", name, err)
		}
	}
	if got := mainBalance(t, e); got != 9*money {
		t.Errorf("main balance = %d, want %d: a conflict must move nothing", got, 9*money)
	}
}

func onboardRefusedAllocation(t *testing.T, e Env) {
	e.Fund(money)
	got := onboard(t, e, spec(2*money))
	if got.Allocation != issuer.AllocationRefused {
		t.Errorf("Allocation = %q, want refused", got.Allocation)
	}
	if got.Card == nil || got.Card.Number == "" {
		t.Error("an agent whose allocation was refused still gets its card")
	}
	if b := agentBalance(t, e, got.ID); b.AvailableMicros != 0 || b.Status != issuer.StatusActive {
		t.Errorf("Balance = %+v, want zero and active", b)
	}
	if mainBalance(t, e) != money {
		t.Error("a refused allocation moved money")
	}
}

func onboardConcurrent(t *testing.T, e Env) {
	e.Fund(10 * money)
	a := spec(money)
	const n = 20
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := e.Issuer.Onboard(t.Context(), e.Conn, a)
			ids[i], errs[i] = got.ID, err
		}()
	}
	wg.Wait()
	for i := range n {
		noErr(t, errs[i])
		if ids[i] != ids[0] {
			t.Fatalf("call %d made agent %q, call 0 made %q", i, ids[i], ids[0])
		}
	}
	if got := mainBalance(t, e); got != 9*money {
		t.Errorf("main balance = %d, want %d: one allocation, not %d", got, 9*money, n)
	}
}

func replaceCard(t *testing.T, e Env) {
	got := onboard(t, e, spec(0))
	card, err := e.Issuer.ReplaceCard(t.Context(), e.Conn, got.ID)
	noErr(t, err)
	if !cardNumber.MatchString(card.Number) || !cardExpiry.MatchString(card.Expiry) || card.Last4 != card.Number[12:] {
		t.Errorf("ReplaceCard (last four %q): want a 16-digit number, YYMM expiry and the last four", card.Last4)
	}
}

func allocateAboveFunds(t *testing.T, e Env) {
	e.Fund(money)
	id := onboard(t, e, spec(0)).ID
	err := e.Issuer.Allocate(t.Context(), e.Conn, id, 2*money, "alloc-1")
	isErr(t, err, issuer.ErrInsufficientFunds)
	if agentBalance(t, e, id).AvailableMicros != 0 || mainBalance(t, e) != money {
		t.Fatal("a refused allocation moved money")
	}
	e.Fund(money)
	noErr(t, e.Issuer.Allocate(t.Context(), e.Conn, id, 2*money, "alloc-1")) // a refusal is not stored
	if got := agentBalance(t, e, id).AvailableMicros; got != 2*money {
		t.Errorf("agent balance = %d, want %d", got, 2*money)
	}
}

func allocateIdempotent(t *testing.T, e Env) {
	e.Fund(5 * money)
	id := onboard(t, e, spec(0)).ID
	for range 3 {
		noErr(t, e.Issuer.Allocate(t.Context(), e.Conn, id, money, "alloc-same"))
	}
	if got := agentBalance(t, e, id).AvailableMicros; got != money {
		t.Errorf("agent balance = %d, want %d: one move for one key", got, money)
	}
	if got := mainBalance(t, e); got != 4*money {
		t.Errorf("main balance = %d, want %d", got, 4*money)
	}
}

func allocateSubCent(t *testing.T, e Env) {
	e.Fund(money)
	id := onboard(t, e, spec(0)).ID
	isErr(t, e.Issuer.Allocate(t.Context(), e.Conn, id, 12_345, "alloc-subcent"), issuer.ErrInvalidRequest)
	isErr(t, e.Issuer.Allocate(t.Context(), e.Conn, id, 0, "alloc-zero"), issuer.ErrInvalidRequest)
}

func returnMoney(t *testing.T, e Env) {
	e.Fund(5 * money)
	id := onboard(t, e, spec(2*money)).ID
	noErr(t, e.Issuer.Return(t.Context(), e.Conn, id, money, "ret-1"))
	noErr(t, e.Issuer.Return(t.Context(), e.Conn, id, money, "ret-1"))
	if got := agentBalance(t, e, id).AvailableMicros; got != money {
		t.Errorf("agent balance = %d, want %d: one return for one key", got, money)
	}
	if got := mainBalance(t, e); got != 4*money {
		t.Errorf("main balance = %d, want %d", got, 4*money)
	}
	isErr(t, e.Issuer.Return(t.Context(), e.Conn, id, 2*money, "ret-2"), issuer.ErrInsufficientFunds)
}

func syncRules(t *testing.T, e Env) {
	id := onboard(t, e, spec(0)).ID
	expiry := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	noErr(t, e.Issuer.SyncRules(t.Context(), e.Conn, id, issuer.Rules{
		PerPurchaseCapMicros: 1_234_567, DailyLimitMicros: 5_000, ExpiresAt: &expiry,
	}))
	checkLimits(t, e, id, 123, 1, &expiry)

	// The expiry is sent once and never removed (ADR 0035): a later sync without one leaves it as it is.
	noErr(t, e.Issuer.SyncRules(t.Context(), e.Conn, id, issuer.Rules{PerPurchaseCapMicros: money, DailyLimitMicros: money}))
	checkLimits(t, e, id, money/cent, money/cent, &expiry)
}

func checkLimits(t *testing.T, e Env, id string, perTxn, daily int64, expiresAt *time.Time) {
	t.Helper()
	gotTxn, gotDaily, gotExpiry := e.Limits(t, id)
	if gotTxn != perTxn || gotDaily != daily {
		t.Errorf("stored limits = %d and %d cents, want %d and %d", gotTxn, gotDaily, perTxn, daily)
	}
	if (gotExpiry == nil) != (expiresAt == nil) || (expiresAt != nil && !gotExpiry.Equal(*expiresAt)) {
		t.Errorf("stored expiry = %v, want %v", gotExpiry, expiresAt)
	}
}

func freeze(t *testing.T, e Env) {
	id := onboard(t, e, spec(0)).ID
	noErr(t, e.Issuer.Freeze(t.Context(), e.Conn, id, true))
	noErr(t, e.Issuer.Freeze(t.Context(), e.Conn, id, true))
	if got := agentBalance(t, e, id).Status; got != issuer.StatusFrozen {
		t.Errorf("status after freeze = %q, want frozen", got)
	}
	noErr(t, e.Issuer.Freeze(t.Context(), e.Conn, id, false))
	if got := agentBalance(t, e, id).Status; got != issuer.StatusActive {
		t.Errorf("status after unfreeze = %q, want active", got)
	}
}

func offboard(t *testing.T, e Env) {
	e.Fund(5 * money)
	id := onboard(t, e, spec(2*money)).ID
	noErr(t, e.Issuer.Offboard(t.Context(), e.Conn, id))
	noErr(t, e.Issuer.Offboard(t.Context(), e.Conn, id)) // repeating changes nothing

	within := e.CloseWithin
	if within == 0 {
		within = 10 * time.Second
	}
	deadline := time.Now().Add(within)
	for first := true; ; first = false {
		b := agentBalance(t, e, id)
		if b.Status == issuer.StatusClosed {
			break
		}
		if first && b.Status != issuer.StatusClosing {
			t.Fatalf("status right after Offboard = %q, want closing or closed", b.Status)
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent still %q after %s", b.Status, within)
		}
		time.Sleep(min(within/100, time.Second))
	}
	if got := mainBalance(t, e); got != 5*money {
		t.Errorf("main balance after close = %d, want %d: the rest comes back", got, 5*money)
	}
	isErr(t, e.Issuer.Allocate(t.Context(), e.Conn, id, money, "alloc-after-close"), issuer.ErrInvalidState)
	isErr(t, e.Issuer.Freeze(t.Context(), e.Conn, id, true), issuer.ErrInvalidState)
	isErr(t, e.Issuer.Return(t.Context(), e.Conn, id, cent, "ret-after-close"), issuer.ErrInvalidState)
	isErr(t, e.Issuer.SyncRules(t.Context(), e.Conn, id, issuer.Rules{PerPurchaseCapMicros: money, DailyLimitMicros: money}), issuer.ErrInvalidState)
	_, err := e.Issuer.ReplaceCard(t.Context(), e.Conn, id)
	isErr(t, err, issuer.ErrInvalidState)
	noErr(t, e.Issuer.Offboard(t.Context(), e.Conn, id))
}

func unknownAgent(t *testing.T, e Env) {
	const missing = "00000000-0000-4000-8000-000000000000"
	_, err := e.Issuer.Balance(t.Context(), e.Conn, missing)
	isErr(t, err, issuer.ErrNotFound)
	isErr(t, e.Issuer.Freeze(t.Context(), e.Conn, missing, true), issuer.ErrNotFound)
}

// calls runs every method of the interface once against the connection.
func calls(t *testing.T, e Env, c issuer.Connection, agentID string) map[string]error {
	i, bg := e.Issuer, t.Context()
	out := map[string]error{}
	_, out["Verify"] = i.Verify(bg, c)
	_, out["Account"] = i.Account(bg, c)
	_, out["Onboard"] = i.Onboard(bg, c, spec(0))
	_, out["Balance"] = i.Balance(bg, c, agentID)
	out["Allocate"] = i.Allocate(bg, c, agentID, money, "k-alloc")
	out["Return"] = i.Return(bg, c, agentID, money, "k-ret")
	out["SyncRules"] = i.SyncRules(bg, c, agentID, issuer.Rules{PerPurchaseCapMicros: money, DailyLimitMicros: money})
	out["Freeze"] = i.Freeze(bg, c, agentID, true)
	_, out["ReplaceCard"] = i.ReplaceCard(bg, c, agentID)
	out["Offboard"] = i.Offboard(bg, c, agentID)
	return out
}

func revoked(t *testing.T, e Env) {
	id := onboard(t, e, spec(0)).ID
	e.Revoke()
	for method, err := range calls(t, e, e.Conn, id) {
		if !errors.Is(err, issuer.ErrBroken) {
			t.Errorf("%s after revoke: error = %v, want ErrBroken", method, err)
		}
	}
}

func errorsMapToReasons(t *testing.T, e Env) {
	e.Fund(money)
	id := onboard(t, e, spec(0)).ID
	bad := e.Conn
	bad.Secret += "-wrong"
	table := []struct {
		name string
		err  error
		want reasons.Reason
	}{
		{"wrong secret", errOf(e.Issuer.Verify(t.Context(), bad)), reasons.NoFundingSource},
		{"missing scope", errOf(e.Issuer.Verify(t.Context(), e.NoScope)), reasons.NoFundingSource},
		{"allocation above funds", e.Issuer.Allocate(t.Context(), e.Conn, id, 2*money, "alloc-map"), reasons.InsufficientFunds},
		{"unknown agent", e.Issuer.Freeze(t.Context(), e.Conn, "00000000-0000-4000-8000-000000000000", true), reasons.Unknown},
		{"sub-cent amount", e.Issuer.Allocate(t.Context(), e.Conn, id, 1, "alloc-map-2"), reasons.Unknown},
	}
	for _, tc := range table {
		if tc.err == nil {
			t.Errorf("%s: no error", tc.name)
		} else if got := reasons.FromIssuer(tc.err); got != tc.want {
			t.Errorf("%s: reason = %s, want %s (error %v)", tc.name, got, tc.want, tc.err)
		}
	}

	e.Outage()
	_, err := e.Issuer.Account(t.Context(), e.Conn)
	if got := reasons.FromIssuer(err); got != reasons.ProcessorUnavailable {
		t.Errorf("outage: reason = %s, want %s (error %v)", got, reasons.ProcessorUnavailable, err)
	}
}

// errOf drops the first result: the calls above are made only for their error.
func errOf[T any](_ T, err error) error { return err }
