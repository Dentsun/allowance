//go:build integration

package api_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func (e *env) listAgents(token, query string) (int, []api.Agent) {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/agents"+query, token, "", "")
	var list []api.Agent
	if rec.Code == http.StatusOK {
		decode(e.t, rec, &list)
	}
	return rec.Code, list
}

// onboardedAgents connects n agents to the owner's card, each with 5.00 USD.
func (e *env) onboardedAgents(token string, n int) []uuid.UUID {
	e.t.Helper()
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = e.onboarded(token, "5.00")
	}
	return ids
}

func (e *env) hangCards(agents ...uuid.UUID) {
	e.t.Helper()
	e.spy.mu.Lock()
	defer e.spy.mu.Unlock()
	e.spy.hangBalance = map[string]bool{}
	for _, a := range agents {
		e.spy.hangBalance[e.issuerID(a)] = true
	}
}

func byID(list []api.Agent) map[uuid.UUID]api.Agent {
	out := map[uuid.UUID]api.Agent{}
	for _, a := range list {
		out[a.Id] = a
	}
	return out
}

// P6: the batch reads only the caller's agents, and never touches the chain for anyone else's.
func TestAgentsList_IncludeBalances_OwnerOnly(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	mine := e.onboardedAgents(token, 2)
	other := e.signUpToken("b@example.com")
	theirs := e.mustCreateAgent(other)
	reads := e.wallet.reads()

	status, list := e.listAgents(token, "?include=balances")
	if status != http.StatusOK || len(list) != 2 {
		t.Fatalf("status %d with %d agents, want 200 with the caller's 2", status, len(list))
	}
	got := byID(list)
	for _, id := range mine {
		b := got[id].Balances
		if b == nil || b.Wallet.Available != "12.50" || b.Card.Available == nil || *b.Card.Available != "5.00" {
			t.Errorf("agent %s balances = %+v, want 12.50 USDC and 5.00 on the card", id, b)
		}
	}
	if _, ok := got[theirs.Id]; ok {
		t.Error("another owner's agent is in the list")
	}
	if n := e.wallet.reads() - reads; n != 2 {
		t.Errorf("%d chain reads, want 2 (one per agent of the caller)", n)
	}
}

// One issuer that never answers costs that agent its card figure only: the wallet part still answers.
func TestAgentsList_IncludeBalances_HungIssuerOnlyThatAgentUnavailable(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("hung@example.com", 100)
	ids := e.onboardedAgents(token, 3)
	e.reader.Timeout = 200 * time.Millisecond
	e.hangCards(ids[1])

	status, list := e.listAgents(token, "?include=balances")
	if status != http.StatusOK || len(list) != 3 {
		t.Fatalf("status %d with %d agents, want 200 with 3", status, len(list))
	}
	got := byID(list)
	hung := got[ids[1]].Balances
	if hung == nil || hung.Wallet.Available != "12.50" || hung.Card.Status == nil || *hung.Card.Status != "unavailable" || hung.Card.Available != nil {
		t.Errorf("the agent with the hung issuer = %+v, want its wallet and a card that is unavailable", hung)
	}
	for _, id := range []uuid.UUID{ids[0], ids[2]} {
		if b := got[id].Balances; b == nil || b.Card.Available == nil || *b.Card.Available != "5.00" {
			t.Errorf("agent %s = %+v, want its card balance: one hung issuer must not touch the others", id, b)
		}
	}
}

// The bound covers the whole batch, not each agent: with 20 agents and 3 hung issuers the reply comes at the bound.
func TestAgentsList_IncludeBalances_AnswersWithinOverallBound(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("bound@example.com", 200)
	ids := e.onboardedAgents(token, 20)
	e.reader.Timeout = time.Second
	e.hangCards(ids[0], ids[7], ids[13])

	start := time.Now()
	status, list := e.listAgents(token, "?include=balances")
	if took := time.Since(start); status != http.StatusOK || took > e.reader.Timeout+time.Second {
		t.Errorf("status %d after %v, want 200 within the bound %v plus a small margin", status, took, e.reader.Timeout)
	}
	unavailable := 0
	for _, a := range list {
		if a.Balances == nil {
			t.Errorf("agent %s has no balances: only its card was hung", a.Id)
		} else if a.Balances.Card.Status != nil && *a.Balances.Card.Status == "unavailable" {
			unavailable++
		}
	}
	if len(list) != 20 || unavailable != 3 {
		t.Errorf("%d agents, %d with a card that is unavailable, want 20 and 3", len(list), unavailable)
	}
}

// When the chain hangs for everyone, 20 agents read 8 at a time would take three bounds one after another; one overall
// bound ends the wait for all of them, and each agent simply has no balances.
func TestAgentsList_IncludeBalances_HungChainStaysInsideOneBound(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("chain@example.com")
	for range 20 {
		e.mustCreateAgent(token)
	}
	e.reader.Timeout = 500 * time.Millisecond
	e.wallet.set(func(w *fakeWallet) { w.hang = true })

	start := time.Now()
	status, list := e.listAgents(token, "?include=balances")
	if took := time.Since(start); status != http.StatusOK || took > 2*e.reader.Timeout {
		t.Errorf("status %d after %v, want 200 within one bound (%v)", status, took, e.reader.Timeout)
	}
	for _, a := range list {
		if a.Balances != nil {
			t.Errorf("agent %s has balances although its wallet could not be read", a.Id)
		}
	}
	if len(list) != 20 {
		t.Errorf("%d agents, want all 20 listed", len(list))
	}
}

func TestAgentsList_WithoutInclude_NoChainOrIssuerCall(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("plain@example.com", 100)
	e.onboardedAgents(token, 2)
	reads, issuerReads := e.wallet.reads(), e.spy.n("Balance")

	status, list := e.listAgents(token, "")
	if status != http.StatusOK || len(list) != 2 {
		t.Fatalf("status %d with %d agents, want 200 with 2", status, len(list))
	}
	for _, a := range list {
		if a.Balances != nil {
			t.Errorf("agent %s carries balances that were not asked for", a.Id)
		}
	}
	if n, m := e.wallet.reads()-reads, e.spy.n("Balance")-issuerReads; n != 0 || m != 0 {
		t.Errorf("%d chain reads and %d issuer reads, want none", n, m)
	}
}

func TestAgentsList_UnknownInclude_400(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("odd@example.com")
	if status, _ := e.listAgents(token, "?include=secrets"); status != http.StatusBadRequest {
		t.Errorf("status %d, want 400", status)
	}
}

// Each row carries its own agent's digits from its own link row, also when its issuer did not answer, and an agent
// with no card carries none.
func TestAgentsList_IncludeBalances_CarriesLast4(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("digits@example.com", 100)
	ids := e.onboardedAgents(token, 2)
	bare := e.mustCreateAgent(token)
	e.reader.Timeout = 200 * time.Millisecond
	e.hangCards(ids[1])

	status, list := e.listAgents(token, "?include=balances")
	if status != http.StatusOK || len(list) != 3 {
		t.Fatalf("status %d with %d agents, want 200 with 3", status, len(list))
	}
	got := byID(list)
	for _, id := range ids {
		want := e.linkRow(id).CardLast4
		if b := got[id].Balances; want == "" || b == nil || b.Card.Last4 == nil || *b.Card.Last4 != want {
			t.Errorf("agent %s = %+v, want last four %q from its link row", id, b, want)
		}
	}
	if b := got[bare.Id].Balances; b == nil || b.Card.Last4 != nil {
		t.Errorf("the agent with no card = %+v, want no last four", b)
	}
}
