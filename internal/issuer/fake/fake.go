// Package fake is an in-memory issuer for tests. It models what Drizzle does
// (see issuertest) and hands each agent one of Shop3's seeded test cards, so
// Shop3's mock acquirer decides a card payment by the card's number. It is safe
// for concurrent use.
package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
)

// Shop3's seeded test cards (shop3/internal/acquirer/mock/cards.go), copied so nothing imports Shop3.
const (
	CardApproved          = "4000000000000002"
	CardInsufficientFunds = "4000000000000010" // response code 51
	CardOverLimit         = "4000000000000028" // 61
	CardNotPermitted      = "4000000000000036" // 57
	CardRestricted        = "4000000000000044" // 62
	CardTimeout           = "4000000000000051" // 91, the issuer never answered
)

// Outcome names the card an agent holds, and so how Shop3's acquirer will answer its payments.
type Outcome string

// The outcomes, one per seeded card.
const (
	OutcomeApproved          Outcome = "approved"
	OutcomeInsufficientFunds Outcome = "insufficient_funds"
	OutcomeOverLimit         Outcome = "over_limit"
	OutcomeNotPermitted      Outcome = "not_permitted"
	OutcomeRestricted        Outcome = "restricted"
	OutcomeTimeout           Outcome = "timeout"
)

var cards = map[Outcome]string{
	OutcomeApproved:          CardApproved,
	OutcomeInsufficientFunds: CardInsufficientFunds,
	OutcomeOverLimit:         CardOverLimit,
	OutcomeNotPermitted:      CardNotPermitted,
	OutcomeRestricted:        CardRestricted,
	OutcomeTimeout:           CardTimeout,
}

const scopeSubAccounts = "sub-accounts"

type client struct {
	secret  string
	account string
	scopes  []string
	revoked bool
}

type agent struct {
	id, account, ref string
	spec             issuer.AgentSpec
	status           string
	allocation       issuer.AllocationStatus
	balance          int64
	outcome          Outcome
	limits           Limits
	sawClosing       bool
	moves            map[string]bool // route and key of each movement already made
}

// Limits is what SyncRules stored, in the issuer's own unit (cents).
type Limits struct {
	PerTxnMinor int64
	DailyMinor  int64
	ExpiresAt   *time.Time
}

// Fake implements issuer.Issuer.
type Fake struct {
	mu             sync.Mutex
	clk            clock.Clock
	clients        map[string]*client
	accounts       map[string]int64
	agents         map[string]*agent
	refs           map[string]*agent // account and reference
	defaultOutcome Outcome
	down           bool
	seq            int
}

var _ issuer.Issuer = (*Fake)(nil)

// New returns an empty fake. The clock sets card expiry dates.
func New(clk clock.Clock) *Fake {
	return &Fake{
		clk: clk, clients: map[string]*client{}, accounts: map[string]int64{},
		agents: map[string]*agent{}, refs: map[string]*agent{}, defaultOutcome: OutcomeApproved,
	}
}

// Connect creates an owner account holding fundsMicros and a client with the sub-accounts scope, and returns the
// connection for it.
func (f *Fake) Connect(fundsMicros int64) issuer.Connection {
	f.mu.Lock()
	defer f.mu.Unlock()
	account := f.next("account")
	f.accounts[account] = fundsMicros
	return f.newClient(account, scopeSubAccounts)
}

// WithoutScope creates a second client on c's account whose token lacks the sub-accounts scope.
func (f *Fake) WithoutScope(c issuer.Connection) issuer.Connection {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.newClient(c.AccountID)
}

// Revoke makes the issuer reject c's key pair from now on, as when the owner revokes the client.
func (f *Fake) Revoke(c issuer.Connection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cl := f.clients[c.ClientID]; cl != nil {
		cl.revoked = true
	}
}

// Fund adds micros to the main balance of c's account.
func (f *Fake) Fund(c issuer.Connection, micros int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cl := f.clients[c.ClientID]; cl != nil {
		f.accounts[cl.account] += micros
	}
}

// SetUnavailable makes every call fail with ErrUnavailable, as when the issuer answers 5xx.
func (f *Fake) SetUnavailable(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// SetDefaultOutcome picks the card that agents onboarded from now on receive.
func (f *Fake) SetDefaultOutcome(o Outcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaultOutcome = o
}

// SetOutcome is the issuer-side rule hook: it switches the agent to the card for o. The gateway learns the new
// number only from the next ReplaceCard.
func (f *Fake) SetOutcome(issuerAgentID string, o Outcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agents[issuerAgentID]; a != nil {
		a.outcome = o
	}
}

// AgentID returns the issuer's ID for the agent made from externalRef in c's account, or "" when there is none.
func (f *Fake) AgentID(c issuer.Connection, externalRef string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cl := f.clients[c.ClientID]; cl != nil {
		if a := f.refs[cl.account+"/"+externalRef]; a != nil {
			return a.id
		}
	}
	return ""
}

// Limits returns what SyncRules last stored for the agent.
func (f *Fake) Limits(issuerAgentID string) Limits {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agents[issuerAgentID]; a != nil {
		l := a.limits
		if l.ExpiresAt != nil {
			e := *l.ExpiresAt
			l.ExpiresAt = &e
		}
		return l
	}
	return Limits{}
}

func (f *Fake) next(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *Fake) newClient(account string, scopes ...string) issuer.Connection {
	id, secret := f.next("client"), f.next("secret")
	f.clients[id] = &client{secret: secret, account: account, scopes: scopes}
	return issuer.Connection{BaseURL: "http://fake-issuer", ClientID: id, Secret: secret, AccountID: account}
}

// auth checks the key pair and the scope, as the token exchange and the sub-account routes do.
func (f *Fake) auth(c issuer.Connection) (*client, error) {
	if f.down {
		return nil, issuer.ErrUnavailable
	}
	cl := f.clients[c.ClientID]
	if cl == nil || cl.revoked || cl.secret != c.Secret {
		return nil, issuer.ErrBroken
	}
	if !slices.Contains(cl.scopes, scopeSubAccounts) {
		return nil, issuer.ErrMissingScope
	}
	return cl, nil
}

// agentFor finds the agent in the caller's own account; another account's agent is as unknown as a missing one.
func (f *Fake) agentFor(c issuer.Connection, id string) (*agent, error) {
	cl, err := f.auth(c)
	if err != nil {
		return nil, err
	}
	a := f.agents[id]
	if a == nil || a.account != cl.account {
		return nil, issuer.ErrNotFound
	}
	return a, nil
}

// openAgentFor is agentFor for the calls a closing or closed agent refuses.
func (f *Fake) openAgentFor(c issuer.Connection, id string) (*agent, error) {
	a, err := f.agentFor(c, id)
	if err != nil {
		return nil, err
	}
	if a.status == issuer.StatusClosing || a.status == issuer.StatusClosed {
		return nil, issuer.ErrInvalidState
	}
	return a, nil
}

func (f *Fake) cardFor(a *agent) issuer.Card {
	n := cards[a.outcome]
	return issuer.Card{Number: n, Last4: n[12:], Expiry: f.clk.Now().AddDate(4, 0, 0).Format("0601")}
}

// Verify checks the key pair and returns the owner's account.
func (f *Fake) Verify(ctx context.Context, c issuer.Connection) (issuer.IssuerAccount, error) {
	return f.Account(ctx, c)
}

// Account returns the owner's account and its main balance.
func (f *Fake) Account(_ context.Context, c issuer.Connection) (issuer.IssuerAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cl, err := f.auth(c)
	if err != nil {
		return issuer.IssuerAccount{}, err
	}
	return issuer.IssuerAccount{ID: cl.account, AvailableMicros: f.accounts[cl.account]}, nil
}

// Onboard creates the agent once per spec.ID and returns the same agent, without a card, to a repeat.
func (f *Fake) Onboard(_ context.Context, c issuer.Connection, s issuer.AgentSpec) (issuer.IssuerAgent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cl, err := f.auth(c)
	if err != nil {
		return issuer.IssuerAgent{}, err
	}
	if s.ID == "" || len(s.ID) > 255 || s.Name == "" || len(s.Name) > 100 {
		return issuer.IssuerAgent{}, fmt.Errorf("%w: agent ID or name", issuer.ErrInvalidRequest)
	}
	if _, err := issuer.ExactCents(s.OpeningAllocationMicros); err != nil {
		return issuer.IssuerAgent{}, err
	}
	if a := f.refs[cl.account+"/"+s.ID]; a != nil {
		if !sameSpec(a.spec, s) {
			return issuer.IssuerAgent{}, issuer.ErrConflict
		}
		return issuer.IssuerAgent{ID: a.id, Status: a.status, Allocation: a.allocation}, nil
	}

	a := &agent{
		id: f.next("agent"), account: cl.account, ref: s.ID, spec: s, status: issuer.StatusActive,
		allocation: issuer.AllocationNone, outcome: f.defaultOutcome, moves: map[string]bool{},
		limits: limitsOf(s.Rules),
	}
	switch {
	case s.OpeningAllocationMicros == 0:
	case s.OpeningAllocationMicros > f.accounts[cl.account]:
		a.allocation = issuer.AllocationRefused
	default:
		f.accounts[cl.account] -= s.OpeningAllocationMicros
		a.balance = s.OpeningAllocationMicros
		a.allocation = issuer.AllocationAllocated
	}
	f.agents[a.id], f.refs[cl.account+"/"+s.ID] = a, a
	card := f.cardFor(a)
	return issuer.IssuerAgent{ID: a.id, Status: a.status, Allocation: a.allocation, Card: &card}, nil
}

func sameSpec(a, b issuer.AgentSpec) bool {
	return a.ID == b.ID && a.Name == b.Name && a.OpeningAllocationMicros == b.OpeningAllocationMicros &&
		a.Rules.PerPurchaseCapMicros == b.Rules.PerPurchaseCapMicros && a.Rules.DailyLimitMicros == b.Rules.DailyLimitMicros &&
		(a.Rules.ExpiresAt == nil) == (b.Rules.ExpiresAt == nil) &&
		(a.Rules.ExpiresAt == nil || a.Rules.ExpiresAt.Equal(*b.Rules.ExpiresAt))
}

// Balance reads the agent. Offboarding finishes on the second read after Offboard, so a caller sees closing first.
func (f *Fake) Balance(_ context.Context, c issuer.Connection, id string) (issuer.Balance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.agentFor(c, id)
	if err != nil {
		return issuer.Balance{}, err
	}
	if a.status == issuer.StatusClosing {
		if !a.sawClosing {
			a.sawClosing = true
			return issuer.Balance{AvailableMicros: a.balance, Status: a.status}, nil
		}
		f.accounts[a.account] += a.balance
		a.balance, a.status = 0, issuer.StatusClosed
	}
	return issuer.Balance{AvailableMicros: a.balance, Status: a.status}, nil
}

// Allocate moves money to the agent once per key.
func (f *Fake) Allocate(_ context.Context, c issuer.Connection, id string, micros int64, key string) error {
	return f.move(c, id, micros, key, "allocate", 1)
}

// Return moves money back to the main balance once per key.
func (f *Fake) Return(_ context.Context, c issuer.Connection, id string, micros int64, key string) error {
	return f.move(c, id, micros, key, "return", -1)
}

func (f *Fake) move(c issuer.Connection, id string, micros int64, key, route string, dir int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.openAgentFor(c, id)
	if err != nil {
		return err
	}
	if key == "" {
		return fmt.Errorf("%w: idempotency key", issuer.ErrInvalidRequest)
	}
	if cents, err := issuer.ExactCents(micros); err != nil {
		return err
	} else if cents == 0 {
		return fmt.Errorf("%w: amount must be positive", issuer.ErrInvalidRequest)
	}
	if a.moves[route+"/"+key] {
		return nil
	}
	avail := f.accounts[a.account]
	delta := micros
	if dir < 0 {
		delta = -micros
	}
	if avail < delta || a.balance < -delta {
		return issuer.ErrInsufficientFunds // a refusal is not stored, so the key can be used again
	}
	f.accounts[a.account] = avail - delta
	a.balance += delta
	a.moves[route+"/"+key] = true
	return nil
}

// SyncRules stores the cap and the daily limit in whole cents, at least 1. A nil expiry keeps the stored one, as
// Drizzle can move an expiry but never remove it.
func (f *Fake) SyncRules(_ context.Context, c issuer.Connection, id string, r issuer.Rules) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.openAgentFor(c, id)
	if err != nil {
		return err
	}
	kept := a.limits.ExpiresAt
	a.limits = limitsOf(r)
	if a.limits.ExpiresAt == nil {
		a.limits.ExpiresAt = kept
	}
	return nil
}

// limitsOf copies the expiry so a caller that reuses its time variable cannot change a stored rule.
func limitsOf(r issuer.Rules) Limits {
	l := Limits{PerTxnMinor: r.PerPurchaseCapCents(), DailyMinor: r.DailyLimitCents()}
	if r.ExpiresAt != nil {
		e := *r.ExpiresAt
		l.ExpiresAt = &e
	}
	return l
}

// Freeze freezes or unfreezes the agent.
func (f *Fake) Freeze(_ context.Context, c issuer.Connection, id string, frozen bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.openAgentFor(c, id)
	if err != nil {
		return err
	}
	a.status = issuer.StatusActive
	if frozen {
		a.status = issuer.StatusFrozen
	}
	return nil
}

// ReplaceCard issues a new card for the agent's current outcome, number included.
func (f *Fake) ReplaceCard(_ context.Context, c issuer.Connection, id string) (issuer.Card, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.openAgentFor(c, id)
	if err != nil {
		return issuer.Card{}, err
	}
	return f.cardFor(a), nil
}

// Offboard marks the agent closing. Repeating it changes nothing.
func (f *Fake) Offboard(_ context.Context, c issuer.Connection, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, err := f.agentFor(c, id)
	if err != nil {
		return err
	}
	if a.status != issuer.StatusClosing && a.status != issuer.StatusClosed {
		a.status = issuer.StatusClosing
	}
	return nil
}
