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
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// RuleConfirmation and RuleSellerTerms name the rules that decline a purchase after it waited for its owner (ADR 0090).
const (
	RuleConfirmation = "confirmation" // the owner rejected it or the wait ran out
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

// resumeState is what a payment needs to resume after the owner's confirm: for x402, the request the agent made, as the
// gateway sent it to the seller, and the payee the seller's offer named; for a card checkout, the session as the first
// read saw it. It is sealed with its own associated data, because the body can hold the owner's delivery address.
type resumeState struct {
	URL      string          `json:"url,omitempty"`
	Method   string          `json:"method,omitempty"`
	Body     string          `json:"body,omitempty"`
	PayTo    string          `json:"pay_to,omitempty"`
	Checkout *checkoutResume `json:"checkout,omitempty"`
}

// checkoutResume is the session a card purchase was parked on: where it is, and the handler, merchant, provider and
// total the first read gave. Resume reads the session again and declines the purchase if any of them differ.
type checkoutResume struct {
	Origin     string `json:"origin"`
	SessionID  string `json:"session_id"`
	APIVersion string `json:"api_version"`
	HandlerID  string `json:"handler_id"`
	MerchantID string `json:"merchant_id"`
	Provider   string `json:"provider"`
	TotalCents int64  `json:"total_cents"`
}

// maxCheckoutWait is the longest a card purchase waits: the shop's checkout session lives 15 minutes (ADR 0090).
const maxCheckoutWait = 10 * time.Minute

func resumeAAD(id uuid.UUID) []byte { return []byte("purchase-resume:" + id.String()) }

// park moves a reserved purchase that needs its owner's confirmation to awaiting_confirmation, with the sealed state to
// resume from, and writes its event in the same transaction. The reservation is untouched. The agent hears the
// waiting result; the purchase's row says what happened if another settler got there first. It does not lock the agent:
// a purchase parked for an agent that was closed in the meantime is rejected by the reconciler's next pass. A database
// error leaves the purchase reserved for the reconciler, which expires it as payment_expired, a reason the agent may
// retry; a state that cannot be sealed is a fault and ends it as unknown.
func (s *Service) park(ctx context.Context, id uuid.UUID, st resumeState, wait time.Duration) (Result, error) {
	plain, err := json.Marshal(st)
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	sealed, err := s.sealer.Seal(plain, resumeAAD(id))
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	if err := s.parkSealed(ctx, id, sealed, wait); err != nil {
		slog.ErrorContext(ctx, "pay: could not park a purchase; it stays reserved for the reconciler", "purchase_id", id, "error", err)
	}
	return s.result(ctx, id)
}

func (s *Service) parkSealed(ctx context.Context, id uuid.UUID, sealed []byte, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	now := s.clock.Now()
	p, err := q.ParkPurchase(ctx, db.ParkPurchaseParams{ID: id, ConfirmBy: now.Add(wait), ConfirmState: sealed, Now: now})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil // the reconciler took the purchase
	case err != nil:
		return err
	}
	if err := events.Record(ctx, q, now, p); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Resume pays a purchase the owner confirmed. An agent frozen, closed or expired since then declines it before anything
// leaves the gateway, as a new purchase from that agent would be declined (P8). It reads the seller's offer again: an
// amount or payee that differs from the one the owner saw, or a reply that is no longer an offer to pay, declines the
// purchase as seller_terms_changed and the reply is not kept; a seller that cannot be reached declines it with the
// reason the first call would have given.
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
	plain, err := s.sealer.Open(row.ConfirmState, resumeAAD(id))
	if err != nil {
		return s.failResume(ctx, id, err)
	}
	var st resumeState
	if err := json.Unmarshal(plain, &st); err != nil {
		return s.failResume(ctx, id, err)
	}
	agent, err := db.New(s.pool).GetAgent(ctx, row.AgentID)
	if err != nil {
		return s.failResume(ctx, id, err)
	}
	// P8: the owner may have frozen or closed the agent, or it expired, since the confirm. Nothing is asked of the seller.
	if d := budget.AgentStopped(agent, s.clock.Now(), row.AmountMicro); d != nil {
		_, err = s.abandon(ctx, id, *d)
		return err
	}
	values := map[string]int64{"amount_micro": row.AmountMicro}
	changed := budget.Decline{Reason: reasons.SellerTermsChanged, Rule: RuleSellerTerms, Values: values}
	if st.Checkout != nil {
		return s.resumeCheckout(ctx, agent, id, row.AmountMicro, *st.Checkout, changed)
	}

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
	if reply.status == http.StatusTooManyRequests || reply.status == http.StatusRequestTimeout || reply.status >= http.StatusInternalServerError {
		_, err = s.abandon(ctx, id, budget.Decline{Reason: reasons.FromHTTPStatus(reply.status), Values: values}) // trouble, not changed terms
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

// failResume ends a confirmed purchase that hit an internal fault, as unknown, and returns the fault only if even that failed.
func (s *Service) failResume(ctx context.Context, id uuid.UUID, fault error) error {
	_, err := s.abandonOnFault(ctx, id, fault)
	return err
}

// resumeCheckout pays a confirmed card purchase. The wait may have outlasted what the first call checked, so the
// funding link, the issuer's sync and the owner's profile are checked again before the profile is sent; a failure ends
// the purchase with the reason a fresh call would have had. The session is read again before the profile is sent, and
// a changed total, merchant, handler or provider, or one that cannot be paid any more, declines as seller_terms_changed.
// The rest is the normal path, with the same check once the profile is sent.
func (s *Service) resumeCheckout(ctx context.Context, agent db.Agent, id uuid.UUID, amount int64, ck checkoutResume, changed budget.Decline) error {
	end := func(d budget.Decline) error {
		d.Values = changed.Values
		_, err := s.abandon(ctx, id, d)
		return err
	}
	link, ok, err := s.fundingLink(ctx, agent.ID)
	switch {
	case err != nil:
		return s.failResume(ctx, id, err)
	case !ok || link.Status != links.StatusActive:
		return end(budget.Decline{Reason: reasons.NoFundingSource, Rule: budget.RuleFundingSource})
	}
	rules, err := db.New(s.pool).GetRules(ctx, agent.ID)
	if err != nil {
		return s.failResume(ctx, id, err)
	}
	if !links.Synced(link, agent, rules) {
		return end(budget.Decline{Reason: reasons.ProcessorUnavailable})
	}
	profile, err := s.checkoutProfile(ctx, agent.OwnerID)
	if err != nil {
		return s.failResume(ctx, id, err)
	}
	if missing := profile.Missing(); len(missing) > 0 {
		return end(budget.Decline{Reason: reasons.ProfileIncomplete, Rule: RuleProfile, Subject: strings.Join(missing, ", ")})
	}
	providerURL, ok := s.providers[ck.Provider]
	if !ok {
		return end(budget.Decline{Reason: reasons.SellerError}) // P5: the card goes only to a provider the operator named
	}
	r, _, err := s.sellerURL(ck.Origin)
	if err != nil {
		return end(changed)
	}
	sess := shopSession{handlerID: ck.HandlerID, merchantID: ck.MerchantID, provider: ck.Provider, totalCents: ck.TotalCents}
	// The profile is the owner's personal data: it goes to the shop only for a session that is still the one the owner saw.
	body, refusal, err := s.fetchSession(ctx, r, ck.APIVersion, ck.SessionID)
	switch {
	case err != nil:
		return s.failResume(ctx, id, err)
	case refusal != "":
		return end(budget.Decline{Reason: refusal})
	}
	if seen, ok := parseSession(body, false); !ok || seen != sess {
		return end(changed)
	}
	_, err = s.payCheckout(ctx, r, ck.APIVersion, ck.SessionID, id, amount, profile, sess, providerURL, link, &changed)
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
// past its expiry (the purchase keeps waiting), refuses a wallet payment from an owner-held wallet with
// wallet.ErrOwnerSigns (the gateway has nothing to sign it with; it keeps waiting), and moves the purchase from awaiting_confirmation back to reserved,
// stamping confirmed_at and updated_at, only while its wait has not run out. It does not start the payment: the caller
// starts Resume once the transaction has committed. A purchase that is not the owner's is pgx.ErrNoRows.
func ConfirmIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) error {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return err
	}
	if row.Status != "awaiting_confirmation" || row.ConfirmBy == nil || !row.ConfirmBy.After(now) {
		return ErrNotWaiting
	}
	agent, err := q.LockAgentForOwner(ctx, db.LockAgentForOwnerParams{ID: row.AgentID, OwnerID: owner})
	if err != nil {
		return err
	}
	if agent.Status != agents.StatusActive || (agent.ExpiresAt != nil && !now.Before(*agent.ExpiresAt)) {
		return ErrAgentNotActive
	}
	if agent.WalletCustody == agents.CustodyOwner && row.Source == "wallet" {
		return wallet.ErrOwnerSigns
	}
	_, err = q.ConfirmPurchase(ctx, db.ConfirmPurchaseParams{ID: id, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotWaiting
	}
	return err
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

// expireConfirmations declines the waiting purchases whose wait has run out, as confirmation_expired, and those whose
// agent was closed, as confirmation_rejected (one parked after the close could not see it), releasing their
// reservations. A purchase that was confirmed or rejected in the meantime is left to the winner.
func (r *Reconciler) expireConfirmations(ctx context.Context) error {
	s := r.s
	rows, err := db.New(s.pool).ListExpiredConfirmations(ctx, s.clock.Now())
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reason := reasons.ConfirmationExpired
		if row.AgentClosed {
			reason = reasons.ConfirmationRejected
		}
		t, err := waitingDecline(reason)
		if err == nil {
			err = s.transition(ctx, row.ID, t)
		}
		if err != nil {
			slog.ErrorContext(ctx, "reconciler: could not end a waiting purchase", "purchase_id", row.ID, "error", err)
		}
	}
	return nil
}
