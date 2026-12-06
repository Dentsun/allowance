//go:build integration

package budget_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/reasons"
)

// linked connects the agent to a fresh issuer connection the way onboarding does, in sync with the rules it has now.
func (r *rig) linked(t *testing.T, agent uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	conn, err := r.q.UpsertIssuerConnection(ctx, db.UpsertIssuerConnectionParams{
		OwnerID: r.owner, Issuer: "drizzle", BaseUrl: "http://issuer.test", ClientID: "c", SecretEnc: []byte("x"), IssuerAccountID: "acct",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.InsertAgentIssuerLink(ctx, db.InsertAgentIssuerLinkParams{AgentID: agent, ConnectionID: conn.ID}); err != nil {
		t.Fatal(err)
	}
	now := t0
	if _, err := r.q.FinishOnboarding(ctx, db.FinishOnboardingParams{AgentID: agent, IssuerAgentID: "ia", CardEnc: []byte("x"), CardLast4: "0002", CardExpiry: "3012", OnboardedAt: &now}); err != nil {
		t.Fatal(err)
	}
	r.synced(t, agent)
}

func (r *rig) synced(t *testing.T, agent uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	rules, err := r.q.GetRules(ctx, agent)
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.q.GetAgent(ctx, agent)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.q.SetLinkRulesSynced(ctx, db.SetLinkRulesSyncedParams{AgentID: agent, RulesSyncedVersion: rules.Version}); err != nil {
		t.Fatal(err)
	}
	if err := r.q.SetLinkIssuerFrozen(ctx, db.SetLinkIssuerFrozenParams{AgentID: agent, IssuerFrozen: a.Status == "frozen"}); err != nil {
		t.Fatal(err)
	}
}

// ADR 0035: until the issuer holds the agent's current rules, a card payment is refused with ErrCardUnsynced, which the pay
// flow answers as processor_unavailable. It is no decline: nothing is stored, nothing is counted, and the same request
// ID is accepted once the sync has landed. A wallet payment is unaffected.
func TestSync_Unsynced_RefusesCardAsProcessorUnavailable(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.linked(t, a)
	r.approved(t, req(a, "card", unit)) // in step: passes

	if _, err := r.q.UpdateRules(context.Background(), db.UpdateRulesParams{AgentID: a, PerPurchaseMicro: 50 * unit, DailyMicro: 500 * unit, BlockedCategories: []string{}}); err != nil {
		t.Fatal(err)
	}
	retry := req(a, "card", unit)
	if _, err := r.svc.Reserve(context.Background(), retry); !errors.Is(err, budget.ErrCardUnsynced) {
		t.Fatalf("Reserve with unsynced rules: %v, want ErrCardUnsynced", err)
	}
	if n := r.count(t, "purchases", a); n != 1 {
		t.Fatalf("%d purchases, want only the first: a refusal for a lagging issuer is stored nowhere", n)
	}
	if got := r.used(t, a, today()); got != unit {
		t.Errorf("daily counter %d, want %d: the refused attempt must not count", got, unit)
	}
	if reasons.ProcessorUnavailable.Retryable() != true {
		t.Error("processor_unavailable must be retryable")
	}
	r.approved(t, req(a, "wallet", unit)) // wallet payments do not wait for the issuer

	r.synced(t, a)
	r.approved(t, retry)
}

// ADR 0035: a freeze or an unfreeze does not raise the rules version, but the card still waits for the issuer to have it.
func TestSync_UnsyncedFreezeState_RefusesCard(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.linked(t, a)
	frozen := req(a, "card", unit)

	if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a, Status: "frozen"}); err != nil {
		t.Fatal(err)
	}
	r.declined(t, req(a, "card", unit), reasons.AgentFrozen, budget.RuleFrozen) // the gateway's own rule comes first
	r.synced(t, a)
	if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Reserve(context.Background(), frozen); !errors.Is(err, budget.ErrCardUnsynced) {
		t.Fatalf("after an unfreeze the issuer still holds the freeze: %v, want ErrCardUnsynced", err)
	}
	r.synced(t, a)
	r.approved(t, frozen)
}

// A link that is closing or closed has no card to pay with.
func TestCardGate_ClosingLink_NoFundingSource(t *testing.T) {
	r := newRig(t, dbtest.New(t))
	a := r.agent(t, agentOpts{})
	r.linked(t, a)
	if _, err := r.q.StartOffboarding(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	d := r.declined(t, req(a, "card", unit), reasons.NoFundingSource, budget.RuleFundingSource)
	wantValues(t, d, map[string]int64{"amount_micro": unit})
	r.approved(t, req(a, "wallet", unit))
}
