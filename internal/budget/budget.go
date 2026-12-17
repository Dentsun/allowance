// Package budget decides whether an agent may spend an amount and reserves it: the rules, the daily counter and
// the reservations. Everything one payment needs is read and written in one transaction behind the agent's row
// lock, so an agent's payments are serial and two of them can never both pass a limit.
package budget

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/reasons"
)

// The rule that declined a payment, as stored in Decline.Rule.
const (
	RuleFrozen          = "frozen"
	RuleExpired         = "expired"
	RuleAllowedSellers  = "allowed_sellers"
	RuleBlockedCategory = "blocked_category"
	RulePerPurchaseCap  = "per_purchase_cap"
	RuleDailyLimit      = "daily_limit"
	RuleFunds           = "funds"
	RuleFundingSource   = "funding_source"
)

// Errors that are not declines: nothing is written for any of them.
var (
	ErrInvalidRequest     = errors.New("budget: invalid request")
	ErrNoAgent            = errors.New("budget: no such agent")
	ErrAgentClosed        = errors.New("budget: agent is closed")
	ErrNoReservation      = errors.New("budget: no reservation for this purchase")
	ErrBalanceUnavailable = errors.New("budget: wallet balance unavailable")
	// ErrCardUnsynced is a card payment for an agent whose issuer does not yet hold its current rules or freeze state.
	// The pay flow answers processor_unavailable. It is no decline, so the same request ID can be tried again once the
	// sync has landed.
	ErrCardUnsynced = errors.New("budget: the card issuer has not caught up with the agent's rules")
)

const defaultBalanceTimeout = 5 * time.Second

// sourceCurrency is the one currency each funding source pays in. Limits count both in micros of a dollar.
var sourceCurrency = map[string]string{"wallet": "USDC", "card": "USD"}

// BalanceReader reads a wallet's spendable balance in micros.
type BalanceReader interface {
	Balance(ctx context.Context, walletAddress string) (int64, error)
}

// Service runs check-and-reserve and settles reservations.
type Service struct {
	pool     *pgxpool.Pool
	clock    clock.Clock
	balances BalanceReader

	// BalanceTimeout caps one balance read. The read happens under the agent lock, on a pool connection.
	BalanceTimeout time.Duration
}

// NewService returns a Service with a 5 second balance timeout.
func NewService(pool *pgxpool.Pool, clk clock.Clock, balances BalanceReader) *Service {
	return &Service{pool: pool, clock: clk, balances: balances, BalanceTimeout: defaultBalanceTimeout}
}

// Request is one payment the agent intends. DedupeKey is the agent's request ID.
type Request struct {
	AgentID     uuid.UUID
	DedupeKey   string
	Rail        string // x402 or checkout
	Source      string // wallet or card
	SellerHost  string
	Currency    string
	Category    string // empty when the seller gave none
	AmountMicro int64
	TaskID      *uuid.UUID // the agent's open task, nil when it has none
	RequestHash []byte     // the pay request's fingerprint (ADR 0067); nil for checkout
}

// Decline says which rule refused a payment and with what numbers. It holds no floats so it stores as stable JSON.
type Decline struct {
	Reason  reasons.Reason   `json:"reason"`
	Rule    string           `json:"rule"`
	Subject string           `json:"subject,omitempty"` // the host, the category or the RFC 3339 expiry
	Values  map[string]int64 `json:"values"`
}

// Outcome is the stored result of a Reserve call: a reserved purchase or a declined one. Confirm says the purchase needs
// its owner's confirmation before it is paid (ADR 0090); it is read from the purchase, so a replay answers as the first call did.
type Outcome struct {
	Purchase    db.Purchase
	Reservation *db.Reservation
	Decline     *Decline
	Replayed    bool
	Confirm     bool
}

// Reserve checks the agent's rules for the request and, if they all pass, reserves the amount. A decline is
// recorded as a declined purchase and returned in the Outcome, not as an error. The same DedupeKey always
// returns the first result, without checking anything again.
func (s *Service) Reserve(ctx context.Context, req Request) (Outcome, error) {
	req, err := normalize(req)
	if err != nil {
		return Outcome{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Outcome{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // after Commit this is a no-op
	q := db.New(tx)

	agent, err := q.LockAgent(ctx, req.AgentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Outcome{}, ErrNoAgent
	}
	if err != nil {
		return Outcome{}, err
	}
	if agent.Status == "closed" {
		return Outcome{}, ErrAgentClosed
	}

	if p, err := q.GetPurchaseByDedupe(ctx, db.GetPurchaseByDedupeParams{AgentID: req.AgentID, DedupeKey: req.DedupeKey}); err == nil {
		return replay(ctx, q, p)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Outcome{}, err
	}

	now := s.clock.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	rules, err := q.GetRules(ctx, req.AgentID)
	if err != nil {
		return Outcome{}, err
	}
	d, err := s.checkRules(ctx, q, agent, rules, req, now)
	if err != nil {
		return Outcome{}, err
	}
	if d == nil && req.Source == "card" {
		d, err = cardGate(ctx, q, agent, rules, req)
		if err != nil {
			return Outcome{}, err
		}
	}
	if d == nil {
		d, err = s.reserveDaily(ctx, q, rules, req, day)
		if err != nil {
			return Outcome{}, err
		}
	}
	if d == nil && req.Source == "wallet" {
		d, err = s.CheckWalletFunds(ctx, q, agent, req.AmountMicro)
		if err != nil {
			return Outcome{}, err
		}
		if d != nil { // the counter was raised above and must not stay raised by a decline
			if err := q.LowerUsage(ctx, db.LowerUsageParams{AgentID: req.AgentID, UsageDate: day, AmountMicro: req.AmountMicro}); err != nil {
				return Outcome{}, err
			}
		}
	}

	// Read under the agent lock with the other rules, so a purchase never gains or loses the flag later. An owner-held
	// wallet always asks, whatever the rules say: only the owner can sign for it (ADR 0099).
	confirm := d == nil && (agent.WalletCustody == agents.CustodyOwner || rules.ConfirmAboveMicro != nil && req.AmountMicro > *rules.ConfirmAboveMicro)
	out, err := record(ctx, q, req, now, day, d, confirm)
	if err != nil {
		return Outcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Outcome{}, err
	}
	return out, nil
}

// normalize validates the request and puts the host and category in the form the agent's rules are stored in.
func normalize(req Request) (Request, error) {
	host, err := agents.NormalizeHost(req.SellerHost)
	if err != nil {
		return Request{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	req.SellerHost = host
	if req.Category != "" {
		if req.Category, err = agents.NormalizeCategory(req.Category); err != nil {
			return Request{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
	}
	if req.AmountMicro <= 0 || req.DedupeKey == "" || req.Currency == "" || req.Currency != sourceCurrency[req.Source] ||
		(req.Rail != "x402" && req.Rail != "checkout") {
		return Request{}, ErrInvalidRequest
	}
	return req, nil
}

// AgentStopped returns the decline for a purchase of amount by an agent that is not active at now, or nil when it is.
// A closed agent is declined as frozen: Reserve refuses it before any rule, so it has no decline of its own (P8).
func AgentStopped(agent db.Agent, now time.Time, amount int64) *Decline {
	values := map[string]int64{"amount_micro": amount}
	switch {
	case agent.Status != "active":
		return &Decline{Reason: reasons.AgentFrozen, Rule: RuleFrozen, Values: values}
	case agent.ExpiresAt != nil && !now.Before(*agent.ExpiresAt):
		return &Decline{Reason: reasons.AgentExpired, Rule: RuleExpired, Subject: agent.ExpiresAt.UTC().Format(time.RFC3339), Values: values}
	}
	return nil
}

func (s *Service) checkRules(ctx context.Context, q *db.Queries, agent db.Agent, rules db.Rule, req Request, now time.Time) (*Decline, error) {
	if d := AgentStopped(agent, now, req.AmountMicro); d != nil {
		return d, nil
	}
	values := map[string]int64{"amount_micro": req.AmountMicro}
	if !rules.AnySeller {
		ok, err := q.SellerAllowed(ctx, db.SellerAllowedParams{AgentID: req.AgentID, Host: req.SellerHost})
		if err != nil {
			return nil, err
		}
		if !ok {
			return &Decline{Reason: reasons.SellerNotAllowed, Rule: RuleAllowedSellers, Subject: req.SellerHost, Values: values}, nil
		}
	}
	if req.Category != "" {
		if slices.Contains(rules.BlockedCategories, req.Category) {
			return &Decline{Reason: reasons.SellerNotAllowed, Rule: RuleBlockedCategory, Subject: req.Category, Values: values}, nil
		}
	}
	if req.AmountMicro > rules.PerPurchaseMicro {
		values["cap_micro"] = rules.PerPurchaseMicro
		return &Decline{Reason: reasons.LimitExceeded, Rule: RulePerPurchaseCap, Values: values}, nil
	}
	return nil, nil
}

// cardGate refuses a card payment for an agent whose card link is closing or closed (no funding source), and returns
// ErrCardUnsynced while the issuer lacks the current rules version or freeze state. An agent with no link at all is
// not judged here: the card flow needs the link for the card number and answers for that case itself.
func cardGate(ctx context.Context, q *db.Queries, agent db.Agent, rules db.Rule, req Request) (*Decline, error) {
	link, err := q.GetAgentIssuerLink(ctx, req.AgentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if link.Status != links.StatusActive {
		return &Decline{Reason: reasons.NoFundingSource, Rule: RuleFundingSource, Values: map[string]int64{"amount_micro": req.AmountMicro}}, nil
	}
	if !links.Synced(link, agent, rules) {
		return nil, ErrCardUnsynced
	}
	return nil, nil
}

func (s *Service) reserveDaily(ctx context.Context, q *db.Queries, rules db.Rule, req Request, day time.Time) (*Decline, error) {
	if err := q.EnsureUsageRow(ctx, db.EnsureUsageRowParams{AgentID: req.AgentID, UsageDate: day}); err != nil {
		return nil, err
	}
	if req.AmountMicro <= rules.DailyMicro {
		n, err := q.ReserveDaily(ctx, db.ReserveDailyParams{AgentID: req.AgentID, UsageDate: day, AmountMicro: req.AmountMicro, LimitMicro: rules.DailyMicro})
		if err != nil {
			return nil, err
		}
		if n == 1 {
			return nil, nil
		}
	}
	used, err := q.GetUsage(ctx, db.GetUsageParams{AgentID: req.AgentID, UsageDate: day})
	if err != nil {
		return nil, err
	}
	return &Decline{Reason: reasons.LimitExceeded, Rule: RuleDailyLimit,
		Values: map[string]int64{"amount_micro": req.AmountMicro, "limit_micro": rules.DailyMicro, "used_micro": used}}, nil
}

// CheckWalletFunds declines amountMicro when it is above the wallet balance less open wallet reservations and pending
// withdrawals. The caller must hold the agent row lock in q's transaction. It reads the open reservations before the
// balance: a commit that lands between the two reads can then only make the agent look poorer, never richer (the
// money moves before its reservation commits).
func (s *Service) CheckWalletFunds(ctx context.Context, q *db.Queries, agent db.Agent, amountMicro int64) (*Decline, error) {
	reserved, err := q.WalletReservedTotal(ctx, agent.ID)
	if err != nil {
		return nil, err
	}
	balance, err := readBalance(ctx, s.balances, agent.WalletAddress, s.BalanceTimeout)
	if err != nil {
		return nil, err
	}
	available := balance - reserved
	if amountMicro <= available {
		return nil, nil
	}
	return &Decline{Reason: reasons.InsufficientFunds, Rule: RuleFunds, Values: map[string]int64{
		"amount_micro": amountMicro, "balance_micro": balance, "reserved_micro": reserved, "available_micro": available}}, nil
}

// record writes the purchase (and its reservation when approved) and returns the Outcome.
func record(ctx context.Context, q *db.Queries, req Request, now, day time.Time, d *Decline, confirm bool) (Outcome, error) {
	p := db.InsertPurchaseParams{
		AgentID: req.AgentID, SellerHost: req.SellerHost, Rail: req.Rail, Source: req.Source, DedupeKey: req.DedupeKey,
		AmountMicro: req.AmountMicro, Currency: req.Currency, Status: "reserved", Raw: []byte("{}"), TaskID: req.TaskID,
		RequestHash: req.RequestHash, NeedsConfirmation: confirm,
		CreatedAt: now, // the clock's, so the Today read counts a decline on the day the clock says
	}
	if d != nil {
		raw, err := json.Marshal(map[string]*Decline{"decline": d})
		if err != nil {
			return Outcome{}, err
		}
		p.Status, p.Reason, p.Raw = "declined", string(d.Reason), raw
	}
	purchase, err := q.InsertPurchase(ctx, p)
	if err != nil {
		return Outcome{}, err
	}
	if d != nil {
		if err := events.Record(ctx, q, now, purchase); err != nil {
			return Outcome{}, err
		}
		return Outcome{Purchase: purchase, Decline: d}, nil
	}
	r, err := q.InsertReservation(ctx, db.InsertReservationParams{
		AgentID: req.AgentID, PurchaseID: purchase.ID, Source: req.Source, AmountMicro: req.AmountMicro, UsageDate: day})
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Purchase: purchase, Reservation: &r, Confirm: purchase.NeedsConfirmation}, nil
}

func replay(ctx context.Context, q *db.Queries, p db.Purchase) (Outcome, error) {
	out := Outcome{Purchase: p, Replayed: true, Confirm: p.NeedsConfirmation}
	if p.Status == "declined" {
		var raw struct {
			Decline *Decline `json:"decline"`
		}
		if err := json.Unmarshal(p.Raw, &raw); err != nil {
			return Outcome{}, err
		}
		out.Decline = raw.Decline
		return out, nil
	}
	r, err := q.GetReservationByPurchase(ctx, p.ID)
	if errors.Is(err, pgx.ErrNoRows) { // record() writes the purchase and its reservation together
		return Outcome{}, fmt.Errorf("budget: purchase %s has no reservation", p.ID)
	}
	if err != nil {
		return Outcome{}, err
	}
	out.Reservation = &r
	return out, nil
}

// Commit marks the purchase's reservation committed, the money having moved. The daily counter keeps the amount.
// It returns the reservation's status after the call, so a second call, or one after a release, changes nothing.
func (s *Service) Commit(ctx context.Context, purchaseID uuid.UUID) (string, error) {
	return CommitIn(ctx, db.New(s.pool), purchaseID)
}

// CommitIn is Commit on the caller's queries, so the commit can share a transaction with the caller's own writes.
func CommitIn(ctx context.Context, q *db.Queries, purchaseID uuid.UUID) (string, error) {
	n, err := q.CommitReservation(ctx, purchaseID)
	if err != nil {
		return "", err
	}
	if n == 1 {
		return "committed", nil
	}
	return currentStatus(ctx, q, purchaseID)
}

// Release frees the purchase's reservation and lowers the daily counter for the reservation's own day. It returns
// the status after the call; releasing twice, or after a commit, changes nothing.
func (s *Service) Release(ctx context.Context, purchaseID uuid.UUID) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	status, err := ReleaseIn(ctx, db.New(tx), purchaseID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return status, nil
}

// ReleaseIn is Release on the caller's queries: the reservation and the counter change in the caller's transaction.
func ReleaseIn(ctx context.Context, q *db.Queries, purchaseID uuid.UUID) (string, error) {
	return lowerIn(ctx, q, purchaseID, q.ReleaseReservation)
}

// RefundIn releases a committed reservation, because the shop refunded the purchase, and lowers the daily counter for
// the reservation's own day. Only a committed reservation moves, so a second call changes nothing.
func RefundIn(ctx context.Context, q *db.Queries, purchaseID uuid.UUID) (string, error) {
	return lowerIn(ctx, q, purchaseID, q.ReleaseCommittedReservation)
}

// lowerIn moves the reservation with release and, only if it moved, lowers the counter of the reservation's day.
func lowerIn(ctx context.Context, q *db.Queries, purchaseID uuid.UUID, release func(context.Context, uuid.UUID) (db.Reservation, error)) (string, error) {
	r, err := release(ctx, purchaseID)
	if errors.Is(err, pgx.ErrNoRows) {
		return currentStatus(ctx, q, purchaseID)
	}
	if err != nil {
		return "", err
	}
	if err := q.LowerUsage(ctx, db.LowerUsageParams{AgentID: r.AgentID, UsageDate: r.UsageDate, AmountMicro: r.AmountMicro}); err != nil {
		return "", err
	}
	return r.Status, nil
}

func currentStatus(ctx context.Context, q *db.Queries, purchaseID uuid.UUID) (string, error) {
	r, err := q.GetReservationByPurchase(ctx, purchaseID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoReservation
	}
	if err != nil {
		return "", err
	}
	return r.Status, nil
}
