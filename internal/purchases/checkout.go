package purchases

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/reasons"
)

const (
	tokenLife           = 4*time.Minute + 30*time.Second // the provider refuses more than five minutes ahead
	completeTimeout     = 30 * time.Second
	checkoutSettleSlack = time.Minute // the reconciler replays complete this long after the token expired
	onboardingWindow    = 10 * time.Second

	microsPerCent    = 10_000
	maxCheckoutCents = 999_999_999_999 // the largest amount the card network carries
	maxTokenBytes    = 512             // the shop accepts at most 512 characters on complete; we count bytes, which is stricter

	readyForPayment    = "ready_for_payment"
	notReadyForPayment = "not_ready_for_payment"
	tokenRejected      = "token_rejected"
)

var (
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	lifecyclePattern = regexp.MustCompile(`^[0-9]{15}$`)
	orderIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// CheckoutInput is a request to pay a shop's checkout session with the agent's card. It holds no amount, merchant,
// card or provider: those come from the session, the issuer link and the gateway's settings.
type CheckoutInput struct {
	ShopURL   string
	SessionID string
	TaskID    *uuid.UUID // the agent's open task, nil when it has none
}

// checkoutRecord is the non-secret record of a card payment in flight, kept in the purchase's raw detail under
// "checkout". It holds what a replay of the complete call needs, apart from the token, which is sealed in
// signed_payment. It never holds the card number.
type checkoutRecord struct {
	Origin         string    `json:"origin"`
	SessionID      string    `json:"session_id"`
	APIVersion     string    `json:"api_version"`
	HandlerID      string    `json:"handler_id"`
	MerchantID     string    `json:"merchant_id"`
	Provider       string    `json:"provider"`
	MaxMinor       int64     `json:"max_minor"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
}

// cardResult is what the shop said about the card payment, each string kept only in its expected shape.
type cardResult struct {
	Approved     bool   `json:"approved"`
	ResponseCode string `json:"response_code,omitempty"`
	LifecycleID  string `json:"lifecycle_id,omitempty"`
	Error        string `json:"error,omitempty"`
}

// acpSession is the part of an ACP 2026-04-17 checkout session the gateway reads. Everything in it is shop text.
type acpSession struct {
	Status   string `json:"status"`
	Currency string `json:"currency"`
	Totals   []struct {
		Type   string `json:"type"`
		Amount int64  `json:"amount"`
	} `json:"totals"`
	Capabilities struct {
		Payment struct {
			Handlers []struct {
				ID     string `json:"id"`
				PSP    string `json:"psp"`
				Config struct {
					MerchantID string `json:"merchant_id"`
				} `json:"config"`
			} `json:"handlers"`
		} `json:"payment"`
	} `json:"capabilities"`
}

// shopSession is a checkout session that passed the gateway's checks.
type shopSession struct {
	handlerID, merchantID, provider string
	totalCents                      int64
}

// completeReply is the part of the shop's answer to complete (or its 409) the gateway reads.
type completeReply struct {
	Status string `json:"status"`
	Order  *struct {
		ID string `json:"id"`
	} `json:"order"`
	PaymentResult *struct {
		Approved     bool   `json:"approved"`
		ResponseCode string `json:"response_code"`
		LifecycleID  string `json:"lifecycle_id"`
		Error        string `json:"error"`
	} `json:"payment_result"`
}

// tokenRequest is the payment provider's token request: the card and the bounds the token may be used within.
type tokenRequest struct {
	Card struct {
		Number string `json:"number"`
		Expiry string `json:"expiry"`
	} `json:"card"`
	Allowance struct {
		MerchantID        string    `json:"merchant_id"`
		CheckoutSessionID string    `json:"checkout_session_id"`
		MaxAmountMinor    int64     `json:"max_amount_minor"`
		Currency          string    `json:"currency"`
		ExpiresAt         time.Time `json:"expires_at"`
	} `json:"allowance"`
}

// checkoutKey is the dedupe key of attempt n at a session. Its spaces keep it apart from every x402 request ID, which
// validRequestID refuses with a space, so no request ID can name a checkout purchase (ADR 0036).
func checkoutKey(descKey, sessionID string, n int) string {
	return "checkout " + descKey + " " + sessionID + "#" + strconv.Itoa(n)
}

func (s *Service) validateCheckout(in CheckoutInput) (request, error) {
	r, u, err := s.sellerURL(in.ShopURL)
	if err != nil {
		return request{}, err
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(in.ShopURL, "?#") ||
		!sessionIDPattern.MatchString(in.SessionID) {
		return request{}, ErrInvalidInput
	}
	return r, nil
}

// Checkout pays a shop's checkout session with the agent's card. It returns an error only for ErrInvalidInput and for
// internal faults; a decline and a payment still settling are Results. The session plays the part of the request ID:
// the same session returns the same result while an attempt is open or has ended for good, and after a retryable
// failure the next call makes a new attempt (ADR 0036). Every card checkout ships goods, so the owner's checkout
// profile must be complete before the session is read, and it goes to the shop only once the purchase is reserved,
// so every owner rule has run first (ADR 0074).
func (s *Service) Checkout(ctx context.Context, agent db.Agent, in CheckoutInput) (Result, error) {
	r, err := s.validateCheckout(in)
	if err != nil {
		return Result{}, err
	}
	key, prior, err := s.nextAttempt(ctx, agent.ID, r.descKey, in.SessionID)
	if err != nil {
		return Result{}, err
	}
	if prior != uuid.Nil {
		return s.await(ctx, prior)
	}

	desc, refusal, err := s.descriptor(ctx, r)
	switch {
	case err != nil:
		return Result{}, err
	case refusal != "":
		return s.refusedBeforeReserve(ctx, agent.ID, key, unrecordedCheckout(refusal))
	}
	link, ok, err := s.fundingLink(ctx, agent.ID)
	switch {
	case err != nil:
		return Result{}, err
	case !ok:
		return s.refusedBeforeReserve(ctx, agent.ID, key, unrecordedCheckout(reasons.NoFundingSource))
	}
	profile, err := s.checkoutProfile(ctx, agent.OwnerID)
	if err != nil {
		return Result{}, err
	}
	if missing := profile.Missing(); len(missing) > 0 {
		return s.refusedBeforeReserve(ctx, agent.ID, key, unrecordedProfile(missing))
	}
	sess, refusal, err := s.readSession(ctx, r, desc.ApiVersion, in.SessionID, false)
	switch {
	case err != nil:
		return Result{}, err
	case refusal != "":
		return s.refusedBeforeReserve(ctx, agent.ID, key, unrecordedCheckout(refusal))
	}
	providerURL, ok := s.providers[sess.provider]
	if !ok { // P5: the card goes only to a provider the operator named
		return s.refusedBeforeReserve(ctx, agent.ID, key, unrecordedCheckout(reasons.SellerError))
	}
	amount := sess.totalCents * microsPerCent

	out, err := s.budget.Reserve(ctx, budget.Request{
		AgentID: agent.ID, DedupeKey: key, Rail: "checkout", Source: "card", SellerHost: r.host, Category: desc.Category, Currency: "USD", AmountMicro: amount,
		TaskID: in.TaskID,
	})
	switch {
	case errors.Is(err, budget.ErrCardUnsynced):
		return unrecordedCheckout(reasons.ProcessorUnavailable), nil
	case err != nil:
		return Result{}, err
	case out.Decline != nil || out.Replayed:
		return s.await(ctx, out.Purchase.ID)
	}
	id := out.Purchase.ID
	values := map[string]int64{"amount_micro": amount}

	if out.Reservation.AmountMicro != amount {
		slog.ErrorContext(ctx, "checkout: reservation differs from the session total", "purchase_id", id)
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.Unknown, Values: values})
	}
	if desc.MerchantID != "" && desc.MerchantID != sess.merchantID {
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.PaymentMismatch, Rule: RuleMerchant, Values: values})
	}
	if out.Confirm {
		// P7: the owner has not said yes, so nothing is sent to the shop or the provider until a confirm resumes the flow.
		return s.park(ctx, id, resumeState{Checkout: &checkoutResume{
			Origin: r.origin, SessionID: in.SessionID, APIVersion: desc.ApiVersion, HandlerID: sess.handlerID, MerchantID: sess.merchantID,
			Provider: sess.provider, TotalCents: sess.totalCents,
		}}, nil, min(s.ConfirmWait, maxCheckoutWait))
	}
	return s.payCheckout(ctx, r, desc.ApiVersion, in.SessionID, id, amount, profile, sess, providerURL, link, nil)
}

// payCheckout is the end of the card flow, from the profile on: the end of Checkout for a purchase that needs no
// confirmation and of Resume for one that had it. sess is the session as the first read saw it. A difference in the
// session after the profile is sent declines the purchase as payment_mismatch, or as the decline in changed when a
// resume gives one.
func (s *Service) payCheckout(ctx context.Context, r request, apiVersion, sessionID string, id uuid.UUID, amount int64, profile owners.Profile,
	sess shopSession, providerURL string, link db.AgentIssuerLink, changed *budget.Decline) (Result, error) {
	values := map[string]int64{"amount_micro": amount}
	if res, stopped, err := s.agentStopped(ctx, id, link.AgentID, amount); stopped {
		return res, err
	}
	refusal := s.sendProfile(ctx, r, apiVersion, sessionID, id, profile)
	if ctx.Err() != nil {
		return s.result(ctx, id) // the caller left: as at the token step, the reconciler expires the reserved purchase
	}
	if refusal != "" {
		return s.abandon(ctx, id, budget.Decline{Reason: refusal, Values: values})
	}
	body, refusal, err := s.fetchSession(ctx, r, apiVersion, sessionID)
	switch {
	case err != nil:
		return s.abandonOnFault(ctx, id, err)
	case refusal != "":
		return s.abandon(ctx, id, budget.Decline{Reason: refusal, Values: values})
	}
	again, payable := parseSession(body, true)
	switch {
	case (!payable || again != sess) && changed != nil: // no longer a session that can be paid, or not the one the owner saw
		return s.abandon(ctx, id, *changed)
	case !payable:
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.SellerError, Values: values})
	case again != sess:
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.PaymentMismatch, Values: values})
	}
	if res, stopped, err := s.agentStopped(ctx, id, link.AgentID, amount); stopped {
		return res, err
	}
	card, err := s.cards.OpenCard(link)
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	expiresAt := s.clock.Now().Add(tokenLife).UTC().Truncate(time.Second)
	treq, err := tokenRequestFor(card, link.CardExpiry, sess.merchantID, sessionID, amount, expiresAt)
	if err != nil {
		slog.ErrorContext(ctx, "checkout: the reserved amount is not a whole number of cents", "purchase_id", id)
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.Unknown, Values: values})
	}
	token, refusal := s.paymentToken(ctx, providerURL, id, treq)
	if ctx.Err() != nil {
		return s.result(ctx, id) // the caller left: the purchase stays reserved, no complete is sent, and the reconciler expires it
	}
	if refusal != "" {
		return s.abandon(ctx, id, budget.Decline{Reason: refusal, Values: values})
	}

	rec := checkoutRecord{
		Origin: r.origin, SessionID: sessionID, APIVersion: apiVersion, HandlerID: sess.handlerID, MerchantID: sess.merchantID,
		Provider: sess.provider, MaxMinor: treq.Allowance.MaxAmountMinor, TokenExpiresAt: expiresAt,
	}
	paying, err := s.storeCheckout(ctx, id, rec, token)
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	if !paying {
		return s.await(ctx, id) // the reconciler took the purchase, or its agent was stopped: nothing is sent
	}

	// One retry with the same key and token: an unclear first answer may have charged the card, so the attempt is never
	// released on it (ADR 0036).
	reply, callErr := s.complete(ctx, rec, id, token)
	o := classifyComplete(reply, callErr, true)
	if o.kind == completeUnclear && ctx.Err() == nil {
		reply, callErr = s.complete(ctx, rec, id, token)
		o = classifyComplete(reply, callErr, false)
	}
	return s.settleCheckout(ctx, id, rec, o, link.OnboardedAt, "caller")
}

// nextAttempt walks the session's attempts from the first. It returns the purchase that answers the call, one still
// open or one that ended for good, or else the key of the first attempt not yet made. An expired attempt and a
// retryable decline let the walk go on to the next.
func (s *Service) nextAttempt(ctx context.Context, agentID uuid.UUID, descKey, sessionID string) (string, uuid.UUID, error) {
	q := db.New(s.pool)
	for n := 1; ; n++ {
		key := checkoutKey(descKey, sessionID, n)
		p, err := q.GetPurchaseByRequest(ctx, db.GetPurchaseByRequestParams{AgentID: agentID, DedupeKey: key})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return key, uuid.Nil, nil
		case err != nil:
			return "", uuid.Nil, err
		case p.Status == "expired" || (p.Status == "declined" && reasons.Reason(p.Reason).Retryable()):
			continue
		}
		return key, p.ID, nil
	}
}

// refusedBeforeReserve answers a call refused before it reserved. A duplicate can get here after the call that
// reserved under the same attempt key has paid, and the shop then reads the session as completed; that purchase is
// awaited and its result returned, the answer Reserve would have replayed. Only with no purchase under the key does
// the call keep its own refusal (ADR 0095).
func (s *Service) refusedBeforeReserve(ctx context.Context, agentID uuid.UUID, key string, refusal Result) (Result, error) {
	p, err := db.New(s.pool).GetPurchaseByRequest(ctx, db.GetPurchaseByRequestParams{AgentID: agentID, DedupeKey: key})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return refusal, nil
	case err != nil:
		return Result{}, err
	}
	return s.await(ctx, p.ID)
}

// fundingLink returns the agent's issuer link when it holds a card through a connection that works and an issuer the
// gateway still offers. A closing or closed link is returned too, because check-and-reserve records that decline
// (ADR 0035). With no card opener there is none.
func (s *Service) fundingLink(ctx context.Context, agentID uuid.UUID) (db.AgentIssuerLink, bool, error) {
	if s.cards == nil {
		return db.AgentIssuerLink{}, false, nil
	}
	q := db.New(s.pool)
	link, err := q.GetAgentIssuerLink(ctx, agentID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return db.AgentIssuerLink{}, false, nil
	case err != nil:
		return db.AgentIssuerLink{}, false, err
	case link.OnboardedAt == nil:
		return db.AgentIssuerLink{}, false, nil
	}
	conn, err := q.GetIssuerConnectionByID(ctx, link.ConnectionID)
	if err != nil {
		return db.AgentIssuerLink{}, false, err
	}
	return link, conn.Status == "active" && s.cards.Offers(conn.Issuer), nil
}

// acpHeader is the header of a call to the shop: the API version from the shop's descriptor when it gave one, and the
// idempotency key when the call can move money.
func acpHeader(apiVersion, key string) http.Header {
	h := http.Header{}
	if apiVersion != "" {
		h.Set("API-Version", apiVersion)
	}
	if key != "" {
		h.Set("Idempotency-Key", key)
	}
	return h
}

// checkoutProfile reads the owner's checkout profile, empty when none is saved.
func (s *Service) checkoutProfile(ctx context.Context, ownerID uuid.UUID) (owners.Profile, error) {
	row, err := db.New(s.pool).GetOwnerProfile(ctx, ownerID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return owners.Profile{}, err
	}
	return owners.ProfileOf(row), nil
}

// sendProfile sends the owner's profile to the shop as the session's ACP buyer and fulfillment address, keyed by the
// purchase ID, so a profile edited before a later attempt never reuses a key with another body. A refusal is the reason
// to release the purchase with. The body is personal data and the reply carries nothing the gateway needs, so neither
// is logged or read.
func (s *Service) sendProfile(ctx context.Context, r request, apiVersion, sessionID string, id uuid.UUID, p owners.Profile) reasons.Reason {
	type buyer struct {
		FullName    string `json:"full_name"`
		Email       string `json:"email"`
		PhoneNumber string `json:"phone_number,omitempty"`
	}
	type address struct {
		Name       string `json:"name"`
		LineOne    string `json:"line_one"`
		LineTwo    string `json:"line_two,omitempty"`
		City       string `json:"city"`
		State      string `json:"state"`
		PostalCode string `json:"postal_code"`
		Country    string `json:"country"`
	}
	var body struct {
		Buyer              buyer `json:"buyer"`
		FulfillmentDetails struct {
			Address address `json:"address"`
		} `json:"fulfillment_details"`
	}
	body.Buyer = buyer{FullName: p.Name, Email: p.Email, PhoneNumber: p.Phone}
	body.FulfillmentDetails.Address = address{
		Name: p.Name, LineOne: p.LineOne, LineTwo: p.LineTwo, City: p.City, State: p.Region, PostalCode: p.PostalCode, Country: p.Country,
	}
	b, err := json.Marshal(body)
	if err != nil {
		return reasons.Unknown
	}
	reply, err := s.call(ctx, request{
		method: http.MethodPost, url: r.origin + "/checkout_sessions/" + sessionID, body: string(b), header: acpHeader(apiVersion, id.String()),
	}, "", firstCallTimeout)
	switch {
	case err != nil:
		return reasons.FromTransport(err)
	case reply.status == http.StatusOK:
		return ""
	}
	slog.WarnContext(ctx, "checkout: the shop refused the checkout profile", "purchase_id", id, "status", reply.status)
	if reason := reasons.FromHTTPStatus(reply.status); reason != reasons.Unknown {
		return reason
	}
	return reasons.SellerError
}

// fetchSession reads the checkout session and returns the body of a 200 reply. Otherwise it returns the reason to
// answer with: the transport's or the HTTP status's own.
func (s *Service) fetchSession(ctx context.Context, r request, apiVersion, sessionID string) ([]byte, reasons.Reason, error) {
	reply, err := s.call(ctx, request{method: http.MethodGet, url: r.origin + "/checkout_sessions/" + sessionID, header: acpHeader(apiVersion, "")}, "", firstCallTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, reasons.FromTransport(err), nil
	}
	if reply.status != http.StatusOK {
		if reason := reasons.FromHTTPStatus(reply.status); reason != reasons.Unknown {
			return nil, reason, nil
		}
		return nil, reasons.SellerError, nil
	}
	return reply.body, "", nil
}

// readSession reads the checkout session and checks it can be paid by card: in US dollars, with a total and a payment
// handler that names a provider and a merchant, and ready for payment. With ready false it also accepts a session not
// ready for payment yet, as a goods session is until the gateway sends the address. A refusal is the reason to answer
// with.
func (s *Service) readSession(ctx context.Context, r request, apiVersion, sessionID string, ready bool) (shopSession, reasons.Reason, error) {
	body, refusal, err := s.fetchSession(ctx, r, apiVersion, sessionID)
	if err != nil || refusal != "" {
		return shopSession{}, refusal, err
	}
	sess, ok := parseSession(body, ready)
	if !ok {
		return shopSession{}, reasons.SellerError, nil
	}
	return sess, "", nil
}

func parseSession(body []byte, ready bool) (shopSession, bool) {
	var a acpSession
	if json.Unmarshal(body, &a) != nil {
		return shopSession{}, false
	}
	payable := a.Status == readyForPayment || (!ready && a.Status == notReadyForPayment)
	if !payable || !strings.EqualFold(a.Currency, "usd") || len(a.Capabilities.Payment.Handlers) == 0 {
		return shopSession{}, false
	}
	h := a.Capabilities.Payment.Handlers[0]
	sess := shopSession{handlerID: h.ID, merchantID: h.Config.MerchantID, provider: h.PSP}
	for _, t := range a.Totals {
		if t.Type == "total" {
			sess.totalCents = t.Amount
			break
		}
	}
	for _, v := range []string{sess.handlerID, sess.merchantID, sess.provider} {
		if v == "" || !plainText(v) {
			return shopSession{}, false
		}
	}
	return sess, sess.totalCents > 0 && sess.totalCents <= maxCheckoutCents
}

// tokenRequestFor builds the token request. Its bound is the reserved amount in whole cents: an amount that would have
// to be rounded is refused, so the card can never be charged other than what was reserved.
func tokenRequestFor(card, expiry, merchantID, sessionID string, reservedMicro int64, expiresAt time.Time) (tokenRequest, error) {
	cents, err := issuer.ExactCents(reservedMicro)
	if err != nil {
		return tokenRequest{}, err
	}
	var t tokenRequest
	t.Card.Number, t.Card.Expiry = card, expiry
	t.Allowance.MerchantID, t.Allowance.CheckoutSessionID, t.Allowance.MaxAmountMinor = merchantID, sessionID, cents
	t.Allowance.Currency, t.Allowance.ExpiresAt = "USD", expiresAt
	return t, nil
}

// paymentToken swaps the card for a one-time token at the provider, keyed by the purchase ID. A refusal is the reason
// to release the purchase with: no answer, or a 5xx, means the provider sent nothing to the card network, so a new
// attempt may follow. The request carries the card number, so neither it nor the call's error is logged.
func (s *Service) paymentToken(ctx context.Context, providerURL string, id uuid.UUID, t tokenRequest) (string, reasons.Reason) {
	body, err := json.Marshal(t)
	if err != nil {
		return "", reasons.Unknown
	}
	reply, err := s.call(ctx, request{
		method: http.MethodPost, url: providerURL + "/v1/acquirer/payment_tokens", body: string(body), header: acpHeader("", id.String()), operator: true,
	}, "", firstCallTimeout)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "checkout: the payment provider did not answer", "purchase_id", id)
		}
		return "", reasons.ProcessorUnavailable
	case reply.status >= http.StatusInternalServerError:
		slog.WarnContext(ctx, "checkout: the payment provider failed", "purchase_id", id, "status", reply.status)
		return "", reasons.ProcessorUnavailable
	case reply.status != http.StatusCreated:
		slog.WarnContext(ctx, "checkout: the payment provider refused the token request", "purchase_id", id, "status", reply.status)
		return "", reasons.SellerError
	}
	var got struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if json.Unmarshal(reply.body, &got) != nil || !validToken(got.Token) || !got.ExpiresAt.Equal(t.Allowance.ExpiresAt) {
		slog.WarnContext(ctx, "checkout: the payment provider's token reply does not match the request", "purchase_id", id)
		return "", reasons.SellerError
	}
	return got.Token, ""
}

// validToken accepts 1 to 512 visible ASCII characters, a subset of what the shop takes on complete.
func validToken(t string) bool {
	if t == "" || len(t) > maxTokenBytes {
		return false
	}
	for i := range len(t) {
		if t[i] < 0x21 || t[i] > 0x7e {
			return false
		}
	}
	return true
}

// storeCheckout seals the token and, in one statement, stores it with the checkout record and moves the purchase to
// paying. Complete is sent only after this, so a crash after it leaves a purchase the reconciler can replay. It reports
// false when the purchase was no longer reserved.
func (s *Service) storeCheckout(ctx context.Context, id uuid.UUID, rec checkoutRecord, token string) (bool, error) {
	sealed, err := s.sealer.Seal([]byte(token), []byte("purchases:"+id.String()))
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(map[string]checkoutRecord{"checkout": rec})
	if err != nil {
		return false, err
	}
	return s.markPaying(ctx, id, sealed, raw)
}

// complete sends the session's complete call with the token, keyed by the purchase ID, so a repeat (the caller's one
// retry, or the reconciler's replay) is the same request to the shop. net/http may also resend it by itself when a
// reused connection drops before any reply, because it carries an Idempotency-Key; that is the same request again.
func (s *Service) complete(ctx context.Context, rec checkoutRecord, id uuid.UUID, token string) (sellerReply, error) {
	type credential struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	type instrument struct {
		Type       string     `json:"type"`
		Credential credential `json:"credential"`
	}
	type paymentData struct {
		HandlerID  string     `json:"handler_id"`
		Instrument instrument `json:"instrument"`
	}
	body, err := json.Marshal(struct {
		PaymentData paymentData `json:"payment_data"`
	}{paymentData{HandlerID: rec.HandlerID, Instrument: instrument{Type: "card", Credential: credential{Type: "spt", Token: token}}}})
	if err != nil {
		return sellerReply{}, err
	}
	return s.call(ctx, request{
		method: http.MethodPost, url: rec.Origin + "/checkout_sessions/" + rec.SessionID + "/complete", body: string(body),
		header: acpHeader(rec.APIVersion, id.String()),
	}, "", completeTimeout)
}

// completeKind is what a complete answer settles.
type completeKind int

const (
	completeUnclear       completeKind = iota // the card may or may not have been charged: the purchase stays paying
	completeApproved                          // the session completed: the money moved
	completeDeclined                          // the card network declined; a code that is missing or of another shape is unknown
	completeTokenRejected                     // the token did not fit the payment, or had expired
	completeRefused                           // the shop refused the call before any payment was recorded
	completeEnded                             // the session can no longer be paid and no order is ours
)

type completeOutcome struct {
	kind    completeKind
	status  int
	reason  reasons.Reason // for completeRefused
	orderID string
	card    cardResult
}

// classifyComplete reads a complete answer. The first call settles on a parseable 200, and releases on a 400, 404 or
// 409 (the shop answers those before it records a payment) or a 422 (a bug). After the retry, and on a reconciler
// replay, a 409 that carries an order means the payment made it, and a 404 or a 409 without one means the session
// ended unpaid. Anything else, a transport error included, is unclear: it is never the shop's refusal.
func classifyComplete(reply sellerReply, callErr error, first bool) completeOutcome {
	if callErr != nil {
		return completeOutcome{kind: completeUnclear}
	}
	o := completeOutcome{kind: completeUnclear, status: reply.status}
	var c completeReply
	parsed := json.Unmarshal(reply.body, &c) == nil
	switch {
	case reply.status == http.StatusOK && parsed:
		o = completedOutcome(o, c)
	case first && (reply.status == http.StatusBadRequest || reply.status == http.StatusNotFound || reply.status == http.StatusConflict):
		o.kind, o.reason = completeRefused, reasons.SellerError
	case first && reply.status == http.StatusUnprocessableEntity:
		o.kind, o.reason = completeRefused, reasons.Unknown
	case !first && reply.status == http.StatusConflict && parsed && c.Order != nil:
		o.kind, o.orderID = completeApproved, checkedOrderID(c.Order.ID)
	case !first && (reply.status == http.StatusNotFound || (reply.status == http.StatusConflict && parsed)):
		o.kind = completeEnded
	}
	return o
}

func completedOutcome(o completeOutcome, c completeReply) completeOutcome {
	if c.PaymentResult != nil {
		o.card.Approved = c.PaymentResult.Approved
		if cardCode.MatchString(c.PaymentResult.ResponseCode) {
			o.card.ResponseCode = c.PaymentResult.ResponseCode
		}
		if lifecyclePattern.MatchString(c.PaymentResult.LifecycleID) {
			o.card.LifecycleID = c.PaymentResult.LifecycleID
		}
	}
	switch {
	case c.PaymentResult != nil && c.PaymentResult.Error == tokenRejected:
		o.kind, o.card.Error = completeTokenRejected, tokenRejected
	case c.Status == "completed":
		o.kind = completeApproved
		if c.Order != nil {
			o.orderID = checkedOrderID(c.Order.ID)
		}
	case c.PaymentResult != nil && !c.PaymentResult.Approved: // a code that fails the check was dropped above and maps to unknown
		o.kind = completeDeclined
	}
	return o
}

func checkedOrderID(id string) string {
	if orderIDPattern.MatchString(id) {
		return id
	}
	return "" // the money moved all the same; the owner finds the order at the shop
}

// settleCheckout ends a paying checkout purchase by what complete answered. onboarded is when the agent's card was
// opened, which tells a code 14 from a card still opening; nil counts as long ago. An unclear outcome leaves the
// purchase paying for the reconciler. Whoever loses the compare-and-set reads the winner's row.
func (s *Service) settleCheckout(ctx context.Context, id uuid.UUID, rec checkoutRecord, o completeOutcome, onboarded *time.Time, by string) (Result, error) {
	detail := map[string]any{"settlement": settlementDetail{ResolvedBy: by, ReplyStatus: o.status}, "card_result": o.card}
	values := map[string]int64{"amount_micro": rec.MaxMinor * microsPerCent}
	decline := func(d budget.Decline) transition {
		detail["decline"] = d
		return transition{from: "paying", to: "declined", reason: string(d.Reason)}
	}
	var t transition
	switch o.kind {
	case completeApproved:
		t = transition{from: "paying", to: "approved", ref: o.card.LifecycleID, order: o.orderID, commit: true}
	case completeDeclined:
		justOnboarded := onboarded != nil && s.clock.Now().Sub(*onboarded) < onboardingWindow
		t = decline(budget.Decline{Reason: reasons.FromCardCode(o.card.ResponseCode, justOnboarded), Rule: RuleCardCode, Subject: o.card.ResponseCode, Values: values})
	case completeTokenRejected:
		if by == "reconciler" { // the token died unused
			t = transition{from: "paying", to: "expired", reason: string(reasons.PaymentExpired)}
		} else { // the payment did not fit the token's bounds, as when the total rose after the read
			t = decline(budget.Decline{Reason: reasons.PaymentMismatch, Values: values})
		}
	case completeRefused:
		if o.reason == reasons.Unknown {
			slog.ErrorContext(ctx, "checkout: the shop says the key was used with another body", "purchase_id", id, "status", o.status)
		}
		t = decline(budget.Decline{Reason: o.reason, Values: values})
	case completeEnded:
		t = transition{from: "paying", to: "expired", reason: string(reasons.PaymentExpired)}
	default:
		return s.result(ctx, id)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return Result{}, err
	}
	t.raw = raw
	if err := s.transition(ctx, id, t); err != nil {
		return Result{}, err
	}
	return s.result(ctx, id)
}
