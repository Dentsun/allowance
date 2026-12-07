// Package issuer is the gateway's view of a card issuer such as Drizzle and Pour: one interface the gateway
// calls, the types it passes, and the errors an adapter returns. The fake in issuer/fake and the Drizzle
// adapter both have to pass the suite in issuer/issuertest. Amounts are int64 micros here (1 cent is 10,000
// micros); an adapter converts to the issuer's own unit with ExactCents or the Rules helpers.
package issuer

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Drizzle is the name of the Drizzle and Pour issuer in a route and in issuer_connections.issuer.
const Drizzle = "drizzle"

// Verifier is the part of Issuer that linking an owner needs: a connection check with a fresh token.
type Verifier interface {
	Verify(ctx context.Context, c Connection) (IssuerAccount, error)
}

// Issuer is optional per owner. Every method takes the owner's Connection and returns one of the package's
// sentinel errors (wrapped or not) when the issuer says no.
type Issuer interface {
	// Verify gets a fresh token, checks its scope and returns the owner's account at the issuer.
	Verify(ctx context.Context, c Connection) (IssuerAccount, error)
	// Account returns the owner's account with its main available balance.
	Account(ctx context.Context, c Connection) (IssuerAccount, error)
	// Onboard creates the sub-account, the spender and the card. It is keyed on a.ID: the same ID and body
	// returns the same agent with no card number (the reply was lost; call ReplaceCard), a different body is
	// ErrConflict. An opening allocation the main balance cannot cover is not an error: the agent comes back
	// with Allocation set to AllocationRefused.
	Onboard(ctx context.Context, c Connection, a AgentSpec) (IssuerAgent, error)
	// Balance reads the agent's sub-account and its status.
	Balance(ctx context.Context, c Connection, issuerAgentID string) (Balance, error)
	// Allocate moves money from the owner's main balance to the agent. A repeat of key moves nothing.
	Allocate(ctx context.Context, c Connection, issuerAgentID string, micros int64, key string) error
	// Return moves unspent money from the agent back to the main balance. A repeat of key moves nothing.
	Return(ctx context.Context, c Connection, issuerAgentID string, micros int64, key string) error
	// SyncRules sends the per-purchase cap, the daily limit and the expiry. A nil ExpiresAt leaves the issuer's expiry
	// as it is: an issuer can move an expiry but not remove one, and the gateway sends it once (ADR 0035).
	SyncRules(ctx context.Context, c Connection, issuerAgentID string, r Rules) error
	// Freeze freezes or unfreezes the agent's card.
	Freeze(ctx context.Context, c Connection, issuerAgentID string, frozen bool) error
	// ReplaceCard closes the agent's open card and returns a new one, number included. It takes no key from the
	// caller: a repeat of one key returns the same card without its number, so an implementation that needs a key
	// must mint a fresh one for each call.
	ReplaceCard(ctx context.Context, c Connection, issuerAgentID string) (Card, error)
	// Offboard starts closing the agent. The issuer waits for holds to end and returns what is left to the main
	// balance; Balance reports StatusClosed when it is done. Repeating it changes nothing.
	Offboard(ctx context.Context, c Connection, issuerAgentID string) error
}

// The agent statuses an issuer reports.
const (
	StatusPending = "pending"
	StatusActive  = "active"
	StatusFrozen  = "frozen"
	StatusClosing = "closing"
	StatusClosed  = "closed"
)

// The errors an adapter returns, so the gateway can map them with reasons.FromIssuer.
var (
	// ErrBroken is a rejected key pair: wrong, unknown or revoked.
	ErrBroken = errors.New("issuer: the connection's key pair was rejected")
	// ErrMissingScope is a token that does not carry the sub-accounts scope, or a call answered 403.
	ErrMissingScope = errors.New("issuer: the token lacks the sub-accounts scope")
	// ErrUnavailable is a timeout or a 5xx. Nothing is wrong with the connection.
	ErrUnavailable = errors.New("issuer: unavailable")
	// ErrInsufficientFunds is an allocation above the main balance or a return above the agent's available funds.
	ErrInsufficientFunds = errors.New("issuer: insufficient funds")
	// ErrConflict is an Onboard with a known ID and a different body.
	ErrConflict = errors.New("issuer: the same agent ID was sent with a different request")
	// ErrInvalidState is a call the agent's status does not allow, such as an allocation to a closing agent.
	ErrInvalidState = errors.New("issuer: the agent's status does not allow this")
	// ErrNotFound is an unknown agent, or one that belongs to another account.
	ErrNotFound = errors.New("issuer: not found")
	// ErrNoSingleAccount is a client whose customer has none or several accounts, so the gateway cannot tell which
	// one is the owner's main balance.
	ErrNoSingleAccount = errors.New("issuer: the client's customer must have exactly one account")
	// ErrInvalidRequest is a request the issuer would refuse as malformed, such as a sub-cent amount.
	ErrInvalidRequest = errors.New("issuer: invalid request")
)

// Connection is what an adapter needs to call the issuer for one owner. The secret is never printed.
type Connection struct {
	BaseURL   string
	ClientID  string
	Secret    string `json:"-"` // never encoded: a Connection inside any logged or stored struct stays safe
	AccountID string
}

// String keeps the secret out of any format verb.
func (c Connection) String() string {
	return "issuer.Connection{client_id=" + c.ClientID + " account_id=" + c.AccountID + " secret=<redacted>}"
}

// GoString makes %#v redact too.
func (c Connection) GoString() string { return c.String() }

// LogValue makes slog print the redacted form instead of encoding the struct.
func (c Connection) LogValue() slog.Value { return slog.StringValue(c.String()) }

// IssuerAccount is the owner's account at the issuer. AvailableMicros is the main balance still free to hand out.
type IssuerAccount struct {
	ID              string
	AvailableMicros int64
}

// AgentSpec is everything Onboard sends. ID is the gateway's agent ID and the issuer's idempotency key.
type AgentSpec struct {
	ID                      string
	Name                    string
	Rules                   Rules
	OpeningAllocationMicros int64
}

// Rules is the part of an agent's rules the issuer enforces. Categories and sellers stay in the gateway (ADR 0028).
type Rules struct {
	PerPurchaseCapMicros int64
	DailyLimitMicros     int64
	ExpiresAt            *time.Time
}

// AllocationStatus says what became of an opening allocation.
type AllocationStatus string

// The outcomes of an opening allocation.
const (
	AllocationNone      AllocationStatus = "none"
	AllocationAllocated AllocationStatus = "allocated"
	AllocationRefused   AllocationStatus = "refused"
)

// IssuerAgent is the issuer's record of an onboarded agent. Card is nil when the reply was a repeat.
type IssuerAgent struct {
	ID         string
	Status     string
	Allocation AllocationStatus
	Card       *Card
}

// Card is an agent's card. Number is set only in the reply that issued it, and is never printed.
type Card struct {
	Number string `json:"-"` // never encoded, for the same reason as Connection.Secret
	Last4  string
	Expiry string // YYMM
}

// String keeps the number out of any format verb.
func (c Card) String() string {
	return "issuer.Card{last4=" + c.Last4 + " expiry=" + c.Expiry + " number=<redacted>}"
}

// GoString makes %#v redact too.
func (c Card) GoString() string { return c.String() }

// LogValue makes slog print the redacted form instead of encoding the struct.
func (c Card) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Balance is an agent's sub-account and its status.
type Balance struct {
	AvailableMicros int64
	HeldMicros      int64
	Status          string
}
