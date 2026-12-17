package purchases

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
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
	// ErrSignatureRequired means a wallet payment from an owner-held wallet was confirmed without the owner's signature.
	ErrSignatureRequired = errors.New("purchases: this payment is confirmed only with the owner's signature")
	// ErrSignatureNotExpected means a signature was sent with the confirm of a purchase the gateway pays itself.
	ErrSignatureNotExpected = errors.New("purchases: this purchase is confirmed without a signature")
	// ErrSignatureInvalid means the owner's signature, or the expiry it was sent with, is not valid for this payment.
	ErrSignatureInvalid = errors.New("purchases: the owner's signature is not valid for this payment")
	// ErrChainUnavailable means the token's signing domain could not be read.
	ErrChainUnavailable = errors.New("purchases: the chain could not be read")

	errNoOwnerSignature = errors.New("purchases: an owner-held wallet's purchase was confirmed without the owner's signature")
)

// The window an owner's signature may expire in, measured from the confirm by the gateway's clock (ADR 0100).
const (
	ownerWindowMin = 30
	ownerWindowMax = 300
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
	// Signature (0x hex, v 27 or 28) and ValidBefore are the owner's, for an owner-held wallet, set by the signed confirm.
	Signature   string `json:"signature,omitempty"`
	ValidBefore int64  `json:"valid_before,omitempty"`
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
// retry; a state that cannot be sealed is a fault and ends it as unknown. pay is the payment an owner-held wallet signs,
// which the event carries; nil for every other purchase.
func (s *Service) park(ctx context.Context, id uuid.UUID, st resumeState, pay *events.Payment, wait time.Duration) (Result, error) {
	plain, err := json.Marshal(st)
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	sealed, err := s.sealer.Seal(plain, resumeAAD(id))
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	if err := s.parkSealed(ctx, id, sealed, pay, wait); err != nil {
		slog.ErrorContext(ctx, "pay: could not park a purchase; it stays reserved for the reconciler", "purchase_id", id, "error", err)
	}
	return s.result(ctx, id)
}

func (s *Service) parkSealed(ctx context.Context, id uuid.UUID, sealed []byte, pay *events.Payment, wait time.Duration) error {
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
	if err := events.RecordWithPayment(ctx, q, now, p, pay); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Resume pays a purchase the owner confirmed. An agent frozen, closed or expired since then declines it before anything
// leaves the gateway, as a new purchase from that agent would be declined (P8). It reads the seller's offer again: an
// amount or payee that differs from the one the owner saw, or a reply that is no longer an offer to pay, declines the
// purchase as seller_terms_changed and the reply is not kept; a seller that cannot be reached declines it with the
// reason the first call would have given.
// Otherwise it signs and pays by the normal path. For an owner-held wallet it sends the owner's stored signature in
// place of signing, unless that has expired, which declines the purchase as payment_expired with nothing sent (P9). A purchase that is not confirmed, or not reserved any more, is left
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

	ownerHeld := agent.WalletCustody == agents.CustodyOwner
	expired := budget.Decline{Reason: reasons.PaymentExpired, Values: values}
	if ownerHeld {
		// An empty state has no expiry either, so this comes first: it is a fault, not an expired signature.
		if st.Signature == "" {
			return s.failResume(ctx, id, errNoOwnerSignature)
		}
		if s.clock.Now().Unix() >= st.ValidBefore {
			_, err = s.abandon(ctx, id, expired)
			return err
		}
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
	if !ownerHeld {
		_, err = s.signAndPay(ctx, agent, r, id, required, option)
		return err
	}
	// The re-read can take seconds: a signature that expired meanwhile is not stored as paying and sent dead.
	if s.clock.Now().Unix() >= st.ValidBefore {
		_, err = s.abandon(ctx, id, expired)
		return err
	}
	auth := wallet.NewAuthorization(common.HexToAddress(agent.WalletAddress), common.HexToAddress(st.PayTo), amount, id)
	auth.ValidBefore = uint64(st.ValidBefore) //nolint:gosec // checked to be in the future above
	_, err = s.sendPayment(ctx, r, id, required, option, x402.ExactEVMPayload{Signature: st.Signature, Authorization: auth.Wire()})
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
// ErrSignatureRequired (only ConfirmSignedIn confirms one; it keeps waiting), and moves the purchase from
// awaiting_confirmation back to reserved, stamping confirmed_at and updated_at, only while its wait has not run out. It
// does not start the payment: the caller starts Resume once the transaction has committed. A purchase that is not the
// owner's is pgx.ErrNoRows.
func ConfirmIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) error {
	row, agent, err := lockWaiting(ctx, q, now, owner, id)
	if err != nil {
		return err
	}
	if ownerSigns(agent, row.Source) {
		return ErrSignatureRequired
	}
	return confirmWith(ctx, q, now, id, nil)
}

// ConfirmSignedIn is the owner's yes to a wallet payment from an owner-held wallet, with the owner's signature of it,
// on the caller's queries (P9, ADR 0100). After the checks of ConfirmIn, validBefore must be 30 to 300 seconds ahead of
// now, and signature must be the wallet's signature over exactly the stored payee, the reserved amount, the purchase's
// nonce and validBefore; otherwise it is ErrSignatureInvalid and the purchase keeps waiting. The accepted signature is
// sealed into the resume state by the confirm's own statement. Any other purchase is ErrSignatureNotExpected. The
// token's domain is read before the agent is locked; a failure is ErrChainUnavailable.
func (s *Service) ConfirmSignedIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID, validBefore int64, signature string) error {
	dom, err := s.domain(ctx)
	if err != nil {
		return ErrChainUnavailable
	}
	row, agent, err := lockWaiting(ctx, q, now, owner, id)
	if err != nil {
		return err
	}
	if !ownerSigns(agent, row.Source) {
		return ErrSignatureNotExpected
	}
	if validBefore < now.Unix()+ownerWindowMin || validBefore > now.Unix()+ownerWindowMax {
		return ErrSignatureInvalid
	}
	sig, ok := decodeSignature(signature)
	if !ok {
		return ErrSignatureInvalid
	}
	// Read after the lock: a confirm that lost the race finds no waiting row here.
	st, err := s.waitingState(ctx, q, id)
	if err != nil {
		return err
	}
	a := wallet.NewAuthorization(common.HexToAddress(agent.WalletAddress), common.HexToAddress(st.PayTo), row.AmountMicro, id)
	a.ValidBefore = uint64(validBefore) //nolint:gosec // in the window above, so positive
	if sig, ok = dom.Verify(a, sig); !ok {
		return ErrSignatureInvalid
	}
	st.Signature, st.ValidBefore = hexutil.Encode(sig), validBefore
	plain, err := json.Marshal(st)
	if err != nil {
		return err
	}
	sealed, err := s.sealer.Seal(plain, resumeAAD(id))
	if err != nil {
		return err
	}
	return confirmWith(ctx, q, now, id, sealed)
}

// PaymentToSign is the payment an owner-held wallet signs for a waiting purchase, as EIP-712 typed data that expires
// 300 seconds after now, on the caller's queries. A purchase that is not the owner's is pgx.ErrNoRows; one that is not
// waiting, or is not a wallet payment from an owner-held wallet, is ErrNotWaiting.
func (s *Service) PaymentToSign(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) (wallet.TypedData, error) {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return wallet.TypedData{}, err
	}
	if !waiting(row, now) {
		return wallet.TypedData{}, ErrNotWaiting
	}
	agent, err := q.GetAgent(ctx, row.AgentID)
	if err != nil {
		return wallet.TypedData{}, err
	}
	if !ownerSigns(agent, row.Source) {
		return wallet.TypedData{}, ErrNotWaiting
	}
	st, err := s.waitingState(ctx, q, id)
	if err != nil {
		return wallet.TypedData{}, err
	}
	dom, err := s.domain(ctx)
	if err != nil {
		return wallet.TypedData{}, ErrChainUnavailable
	}
	a := wallet.NewAuthorization(common.HexToAddress(agent.WalletAddress), common.HexToAddress(st.PayTo), row.AmountMicro, id)
	a.ValidBefore = uint64(now.Unix() + ownerWindowMax) //nolint:gosec // now is positive
	return dom.TypedData(a), nil
}

// lockWaiting is the start of every confirm: the owner's purchase, which must be waiting with its wait not run out, and
// its agent, locked, which must be active.
func lockWaiting(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) (db.GetPurchaseForOwnerRow, db.Agent, error) {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return row, db.Agent{}, err
	}
	if !waiting(row, now) {
		return row, db.Agent{}, ErrNotWaiting
	}
	agent, err := q.LockAgentForOwner(ctx, db.LockAgentForOwnerParams{ID: row.AgentID, OwnerID: owner})
	if err != nil {
		return row, agent, err
	}
	if agent.Status != agents.StatusActive || (agent.ExpiresAt != nil && !now.Before(*agent.ExpiresAt)) {
		return row, agent, ErrAgentNotActive
	}
	return row, agent, nil
}

// confirmWith moves the purchase back to reserved; a non-nil sealed state replaces the stored one in the same statement.
func confirmWith(ctx context.Context, q *db.Queries, now time.Time, id uuid.UUID, sealed []byte) error {
	_, err := q.ConfirmPurchase(ctx, db.ConfirmPurchaseParams{ID: id, Now: now, ConfirmState: sealed})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotWaiting
	}
	return err
}

func waiting(row db.GetPurchaseForOwnerRow, now time.Time) bool {
	return row.Status == "awaiting_confirmation" && row.ConfirmBy != nil && row.ConfirmBy.After(now)
}

// ownerSigns reports whether a purchase is a wallet payment from an owner-held wallet: the one kind the owner signs.
func ownerSigns(agent db.Agent, source string) bool {
	return agent.WalletCustody == agents.CustodyOwner && source == "wallet"
}

// waitingState opens the sealed state of a purchase that is still waiting. No waiting row is ErrNotWaiting.
func (s *Service) waitingState(ctx context.Context, q *db.Queries, id uuid.UUID) (resumeState, error) {
	var st resumeState
	sealed, err := q.GetWaitingConfirmState(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrNotWaiting
	}
	if err != nil {
		return st, err
	}
	plain, err := s.sealer.Open(sealed, resumeAAD(id))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(plain, &st)
}

// decodeSignature reads "0x" and 130 hex digits.
func decodeSignature(sig string) ([]byte, bool) {
	hexPart, ok := strings.CutPrefix(sig, "0x")
	if !ok || len(hexPart) != 130 {
		return nil, false
	}
	b, err := hex.DecodeString(hexPart)
	return b, err == nil
}

// RejectIn is the owner's no, on the caller's queries: a waiting purchase whose wait has not run out is declined as
// confirmation_rejected, its reservation released and its event written in the caller's transaction. A purchase that is
// not the owner's is pgx.ErrNoRows.
func RejectIn(ctx context.Context, q *db.Queries, now time.Time, owner, id uuid.UUID) error {
	row, err := q.GetPurchaseForOwner(ctx, db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		return err
	}
	if !waiting(row, now) {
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
