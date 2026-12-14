package purchases

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/x402"
)

// RuleConfirmation and RuleSellerTerms name the rules that decline a purchase after it waited for its owner (ADR 0090).
const (
	RuleConfirmation = "confirmation" // the owner rejected it, the wait ran out, or the card rail cannot wait yet
	RuleSellerTerms  = "seller_terms" // the seller's offer changed while the owner decided
)

const defaultConfirmWait = 15 * time.Minute

var (
	// ErrNotWaiting means the purchase is not waiting for a confirmation, or its wait is over: it was confirmed, rejected
	// or expired already, or the caller lost a race to whoever did.
	ErrNotWaiting = errors.New("purchases: the purchase is not waiting for a confirmation")
	// ErrAgentNotActive means the agent is frozen, closed or past its expiry, so its purchase keeps waiting.
	ErrAgentNotActive = errors.New("purchases: the agent is not active")
)

// resumeState is what a payment needs to resume after the owner's confirm: the request the agent made, as the gateway
// sent it to the seller, and the payee the seller's offer named. It is sealed with its own associated data, because the
// body can hold the owner's delivery address.
type resumeState struct {
	URL    string `json:"url"`
	Method string `json:"method"`
	Body   string `json:"body"`
	PayTo  string `json:"pay_to"`
}

func resumeAAD(id uuid.UUID) []byte { return []byte("purchase-resume:" + id.String()) }

// park moves a reserved purchase that needs its owner's confirmation to awaiting_confirmation, with the sealed state to
// resume from, and writes its event in the same transaction. The reservation is untouched. The agent hears the
// waiting result; the purchase's row says what happened if another settler got there first. The agent is locked shared
// first: closing it rejects the purchases that wait, so a purchase reserved before the close and parked after it is
// declined here instead of waiting on an agent nobody can confirm for.
func (s *Service) park(ctx context.Context, agentID, id uuid.UUID, r request, option x402.Requirements) (Result, error) {
	plain, err := json.Marshal(resumeState{URL: r.url, Method: r.method, Body: r.body, PayTo: option.PayTo})
	if err != nil {
		return Result{}, err
	}
	sealed, err := s.sealer.Seal(plain, resumeAAD(id))
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	now := s.clock.Now()
	agent, err := q.LockAgentShared(ctx, agentID)
	if err != nil {
		return Result{}, err
	}
	if agent.Status == agents.StatusClosed {
		t, err := waitingDecline(reasons.ConfirmationRejected)
		if err != nil {
			return Result{}, err
		}
		t.from = "reserved"
		if _, err := transitionIn(ctx, q, now, id, t); err != nil {
			return Result{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return Result{}, err
		}
		return s.result(ctx, id)
	}
	p, err := q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: id, ConfirmBy: now.Add(s.ConfirmWait), ConfirmState: sealed, Now: now})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return s.result(ctx, id) // the reconciler took the purchase
	case err != nil:
		return Result{}, err
	}
	if err := events.Record(ctx, q, now, p); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Result{}, err
	}
	return s.result(ctx, id)
}

// Resume pays a purchase the owner confirmed. It reads the seller's offer again: an amount or payee that differs from
// the one the owner saw, or a reply that is no longer an offer to pay, declines the purchase as seller_terms_changed
// and the reply is not kept; a seller that cannot be reached declines it with the reason the first call would have given.
// Otherwise it signs and pays by the normal path. A purchase that is not confirmed, or not reserved any more, is left
// alone, so a second start pays nothing. The caller's cancellation (a shutdown) leaves the purchase reserved for the
// reconciler.
func (s *Service) Resume(ctx context.Context, id uuid.UUID) error {
	err := s.resume(ctx, id)
	if ctx.Err() != nil {
		return nil // a shutdown is not a failure: the purchase stays reserved for the reconciler
	}
	return err
}

func (s *Service) resume(ctx context.Context, id uuid.UUID) error {
	row, err := db.New(s.pool).GetConfirmedPurchase(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// From here the purchase is confirmed and reserved: a fault ends it with a reason rather than leaving it to expire.
	fail := func(err error) error {
		_, abandonErr := s.abandonOnFault(ctx, id, err)
		return abandonErr
	}
	plain, err := s.sealer.Open(row.ConfirmState, resumeAAD(id))
	if err != nil {
		return fail(err)
	}
	var st resumeState
	if err := json.Unmarshal(plain, &st); err != nil {
		return fail(err)
	}
	agent, err := db.New(s.pool).GetAgent(ctx, row.AgentID)
	if err != nil {
		return fail(err)
	}
	values := map[string]int64{"amount_micro": row.AmountMicro}
	changed := budget.Decline{Reason: reasons.SellerTermsChanged, Rule: RuleSellerTerms, Values: values}

	r, _, err := s.sellerURL(st.URL)
	if err != nil {
		_, err = s.abandon(ctx, id, changed)
		return err
	}
	r.method, r.body = st.Method, st.Body
	reply, err := s.call(ctx, r, "", firstCallTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err = s.abandon(ctx, id, budget.Decline{Reason: reasons.FromTransport(err), Values: values})
		return err
	}
	required, option, amount, ok := reoffer(reply, s.network, s.asset)
	if !ok || amount != row.AmountMicro || !strings.EqualFold(option.PayTo, st.PayTo) {
		_, err = s.abandon(ctx, id, changed)
		return err
	}
	_, err = s.signAndPay(ctx, agent, r, id, required, option)
	return err
}

// reoffer reads a seller's reply as an offer to pay on the gateway's network and asset, and says whether it is one.
func reoffer(reply sellerReply, network, asset string) (x402.PaymentRequired, x402.Requirements, int64, bool) {
	if reply.status != http.StatusPaymentRequired {
		return x402.PaymentRequired{}, x402.Requirements{}, 0, false
	}
	required, err := x402.ParsePaymentRequired(reply.header.Get(x402.HeaderRequired))
	if err != nil {
		return x402.PaymentRequired{}, x402.Requirements{}, 0, false
	}
	option, ok := required.Select(network, asset)
	if !ok {
		return x402.PaymentRequired{}, x402.Requirements{}, 0, false
	}
	amount, err := option.AmountMicro()
	return required, option, amount, err == nil
}

// ConfirmIn is the owner's yes, on the caller's queries: it locks the agent, refuses while the agent is frozen, closed or
// past its expiry (the purchase keeps waiting), and moves the purchase from awaiting_confirmation back to reserved,
// stamping confirmed_at and updated_at, only while its wait has not run out. It does not start the payment: the caller
// starts Resume once the transaction has committed. A purchase that is not the owner's is pgx.ErrNoRows.
func ConfirmIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) (db.Purchase, error) {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return db.Purchase{}, err
	}
	if row.Status != "awaiting_confirmation" || row.ConfirmBy == nil || !row.ConfirmBy.After(now) {
		return db.Purchase{}, ErrNotWaiting
	}
	agent, err := q.LockAgentForOwner(ctx, db.LockAgentForOwnerParams{ID: row.AgentID, OwnerID: owner})
	if err != nil {
		return db.Purchase{}, err
	}
	if agent.Status != agents.StatusActive || (agent.ExpiresAt != nil && !now.Before(*agent.ExpiresAt)) {
		return db.Purchase{}, ErrAgentNotActive
	}
	p, err := q.ConfirmPurchase(ctx, db.ConfirmPurchaseParams{ID: id, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Purchase{}, ErrNotWaiting
	}
	return p, err
}

// RejectIn is the owner's no, on the caller's queries: a waiting purchase whose wait has not run out is declined as
// confirmation_rejected, its reservation released and its event written in the caller's transaction. A purchase that is
// not the owner's is pgx.ErrNoRows.
func RejectIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) error {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return err
	}
	if row.Status != "awaiting_confirmation" || row.ConfirmBy == nil || !row.ConfirmBy.After(now) {
		return ErrNotWaiting
	}
	ok, err := declineWaiting(ctx, q, now, id, reasons.ConfirmationRejected)
	if err == nil && !ok {
		err = ErrNotWaiting
	}
	return err
}

// RejectWaitingIn rejects every purchase the agent has waiting, in the caller's transaction. Closing an agent calls it,
// so a closed agent holds no reservation for a purchase that can never be paid. The deadline is not consulted: a
// purchase past its wait that the reconciler has not yet expired is rejected as well.
func RejectWaitingIn(ctx context.Context, q *db.Queries, now time.Time, agentID uuid.UUID) error {
	ids, err := q.ListWaitingForAgent(ctx, agentID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := declineWaiting(ctx, q, now, id, reasons.ConfirmationRejected); err != nil {
			return err
		}
	}
	return nil
}

// declineWaiting moves a waiting purchase to declined for reason and releases its reservation. It reports false when the
// purchase was no longer waiting.
func declineWaiting(ctx context.Context, q *db.Queries, now time.Time, id uuid.UUID, reason reasons.Reason) (bool, error) {
	t, err := waitingDecline(reason)
	if err != nil {
		return false, err
	}
	return transitionIn(ctx, q, now, id, t)
}

// waitingDecline is the transition from waiting to declined, with the decline the owner reads in the purchase's detail.
func waitingDecline(reason reasons.Reason) (transition, error) {
	raw, err := json.Marshal(map[string]budget.Decline{"decline": {Reason: reason, Rule: RuleConfirmation, Values: map[string]int64{}}})
	return transition{from: "awaiting_confirmation", to: "declined", reason: string(reason), raw: raw}, err
}

// expireConfirmations declines the waiting purchases whose wait has run out, releasing their reservations. A purchase
// that was confirmed or rejected in the meantime is left to the winner.
func (r *Reconciler) expireConfirmations(ctx context.Context) error {
	s := r.s
	ids, err := db.New(s.pool).ListExpiredConfirmations(ctx, s.clock.Now())
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.expireConfirmation(ctx, id); err != nil {
			slog.ErrorContext(ctx, "reconciler: could not expire a waiting purchase", "purchase_id", id, "error", err)
		}
	}
	return nil
}

func (s *Service) expireConfirmation(ctx context.Context, id uuid.UUID) error {
	t, err := waitingDecline(reasons.ConfirmationExpired)
	if err != nil {
		return err
	}
	return s.transition(ctx, id, t)
}
