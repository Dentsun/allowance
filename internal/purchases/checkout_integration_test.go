//go:build integration

package purchases_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
)

const (
	sessionCents  = 250
	sessionMicros = sessionCents * 10_000
	// pastTokenLife moves the clock past a token's 4 m 30 s life and the reconciler's minute of slack.
	pastTokenLife = 4*time.Minute + 30*time.Second + time.Minute + time.Second
)

// The checkout profile every rig's owner starts with (ADR 0074).
const (
	profileName       = "Ada Lovelace"
	profileEmail      = "ada@example.com"
	profilePhone      = "+15551234567"
	profileLineOne    = "1 Test Street"
	profileLineTwo    = "Apt 2"
	profileCity       = "Springfield"
	profileRegion     = "OR"
	profilePostalCode = "97477"
	profileCountry    = "US"
)

func testProfile() owners.Profile {
	return owners.Profile{
		Name: profileName, Email: profileEmail, Phone: profilePhone, LineOne: profileLineOne, LineTwo: profileLineTwo,
		City: profileCity, Region: profileRegion, PostalCode: profilePostalCode, Country: profileCountry,
	}
}

// countingCards counts how often a card number is opened.
type countingCards struct {
	inner purchases.CardOpener
	n     atomic.Int64
	// none makes the opener offer no issuer, as a gateway with its issuer turned off does.
	none bool
}

func (c *countingCards) Offers(name string) bool { return !c.none && c.inner.Offers(name) }

func (c *countingCards) OpenCard(l db.AgentIssuerLink) (string, error) {
	c.n.Add(1)
	return c.inner.OpenCard(l)
}

// checkoutRig is the purchases rig with a card: the fake issuer as "drizzle", an owner's connection to it, the shop
// double, and a Service that pays checkouts through the rig's pool, budget, chain and sealer.
type checkoutRig struct {
	*rig
	shop    *testShop
	issuer  *fake.Fake
	links   *links.Service
	cards   *countingCards
	co      *purchases.Service
	connRow db.IssuerConnection
}

func newCheckoutRig(t *testing.T) *checkoutRig { return newCheckoutRigOn(t, dbtest.New(t)) }

func newCheckoutRigOn(t *testing.T, pool *pgxpool.Pool) *checkoutRig {
	t.Helper()
	r := newRigOn(t, pool)
	shop := newTestShop(t, r.clk)
	f := fake.New(r.clk)
	secrets, err := wallet.NewKeystore(testKey, "issuer secrets")
	if err != nil {
		t.Fatal(err)
	}
	cardKS, err := wallet.NewKeystore(testKey, "issuer cards")
	if err != nil {
		t.Fatal(err)
	}
	ls := links.New(pool, pool, r.clk, map[string]issuer.Issuer{drizzle.Name: f}, secrets, cardKS)
	conn := f.Connect(1000 * unit)
	sealed, err := secrets.Seal([]byte(conn.Secret), connections.SecretAAD(r.owner, drizzle.Name))
	if err != nil {
		t.Fatal(err)
	}
	row, err := r.q.UpsertIssuerConnection(context.Background(), db.UpsertIssuerConnectionParams{
		OwnerID: r.owner, Issuer: drizzle.Name, BaseUrl: conn.BaseURL, ClientID: conn.ClientID, SecretEnc: sealed, IssuerAccountID: conn.AccountID,
	})
	if err != nil {
		t.Fatal(err)
	}
	cards := &countingCards{inner: ls}
	co := purchases.NewService(pool, r.clk, r.budget, r.chain, r.sealer, testKey, purchases.Settings{
		ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"},
		PaymentProviders: map[string]string{"mock": shop.url("/mock-acquirer")}, Cards: cards,
	})
	co.PollEvery = 20 * time.Millisecond
	c := &checkoutRig{rig: r, shop: shop, issuer: f, links: ls, cards: cards, co: co, connRow: row}
	c.setProfile(testProfile())
	return c
}

// setProfile replaces the owner's checkout profile.
func (c *checkoutRig) setProfile(p owners.Profile) {
	c.t.Helper()
	if _, err := c.q.UpsertOwnerProfile(context.Background(), db.UpsertOwnerProfileParams{
		OwnerID: c.owner, Name: p.Name, Email: p.Email, Phone: p.Phone, LineOne: p.LineOne, LineTwo: p.LineTwo,
		City: p.City, Region: p.Region, PostalCode: p.PostalCode, Country: p.Country,
	}); err != nil {
		c.t.Fatal(err)
	}
}

// clearProfile removes the owner's checkout profile.
func (c *checkoutRig) clearProfile() {
	c.t.Helper()
	if _, err := c.pool.Exec(context.Background(), "delete from owner_profiles where owner_id = $1", c.owner); err != nil {
		c.t.Fatal(err)
	}
}

// cardAgent stores an agent and connects it to the issuer. Onboarding comes after the agent's last clock sync, so a
// sync cannot push the fake clock past the code 14 window by accident.
func (c *checkoutRig) cardAgent(o agentOpts) db.Agent {
	c.t.Helper()
	a := c.agent(o)
	c.onboard(a)
	return a
}

func (c *checkoutRig) onboard(a db.Agent) {
	c.t.Helper()
	ctx := context.Background()
	if err := c.links.Intend(ctx, c.owner, a.ID, 0); err != nil {
		c.t.Fatal(err)
	}
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	agent, err := q.LockAgent(ctx, a.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	rules, err := q.GetRules(ctx, a.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	row, err := q.GetActiveIssuerConnectionForShare(ctx, db.GetActiveIssuerConnectionForShareParams{OwnerID: c.owner, Issuer: drizzle.Name})
	if err != nil {
		c.t.Fatal(err)
	}
	if _, _, err := c.links.Onboard(ctx, q, agent, rules, row, 0); err != nil {
		c.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		c.t.Fatal(err)
	}
}

// setCard is the issuer-side rule hook: the agent gets the card for o, and the gateway reads it from a new card.
func (c *checkoutRig) setCard(a db.Agent, o fake.Outcome) {
	c.t.Helper()
	ctx := context.Background()
	link, err := c.q.GetAgentIssuerLink(ctx, a.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	c.issuer.SetOutcome(link.IssuerAgentID, o)
	if _, err := c.links.ReplaceCard(ctx, c.q, link, c.connRow); err != nil {
		c.t.Fatal(err)
	}
}

func (c *checkoutRig) checkoutCtx(ctx context.Context, a db.Agent, session string) purchases.Result {
	c.t.Helper()
	res, err := c.co.Checkout(ctx, a, purchases.CheckoutInput{ShopURL: c.shop.url(""), SessionID: session})
	if err != nil {
		c.t.Fatalf("Checkout(%s): %v", session, err)
	}
	return res
}

// checkout pays the session and fails the test on an error or a call stuck for a minute.
func (c *checkoutRig) checkout(a db.Agent, session string) purchases.Result {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return c.checkoutCtx(ctx, a, session)
}

// key is the dedupe key of attempt n at the session.
func (c *checkoutRig) key(session string, n int) string {
	return "checkout " + strings.TrimPrefix(c.shop.url(""), "http://") + " " + session + "#" + strconv.Itoa(n)
}

func (c *checkoutRig) attempt(a db.Agent, session string, n int) row {
	c.t.Helper()
	return c.purchase(a, c.key(session, n))
}

func (c *checkoutRig) orderOf(id uuid.UUID) string {
	c.t.Helper()
	var o string
	if err := c.pool.QueryRow(context.Background(), "select order_id from purchases where id = $1", id).Scan(&o); err != nil {
		c.t.Fatal(err)
	}
	return o
}

func (c *checkoutRig) once(rec *purchases.Reconciler) {
	c.t.Helper()
	if err := rec.Once(context.Background()); err != nil {
		c.t.Fatal(err)
	}
}

func wantDeclined(t *testing.T, res purchases.Result, reason reasons.Reason, retryable bool) {
	t.Helper()
	if res.Status != "declined" || res.Reason != reason || res.Retryable != retryable {
		t.Fatalf("result = %s %s retryable=%v (%q), want declined %s retryable=%v", res.Status, res.Reason, res.Retryable, res.Message, reason, retryable)
	}
	if strings.Contains(res.Message, "request ID") || (retryable && !strings.Contains(res.Message, "pay_checkout again")) {
		t.Errorf("message %q: a checkout is retried by its session", res.Message)
	}
}

func wantCounts(t *testing.T, s *testShop, tokens, completes, orders int) {
	t.Helper()
	if gt, gc, go_ := s.counts(); gt != tokens || gc != completes || go_ != orders {
		t.Fatalf("shop saw %d token requests, %d completes, %d orders; want %d, %d, %d", gt, gc, go_, tokens, completes, orders)
	}
}

// B11: an agent pays a checkout with its card. The purchase is approved with the shop's order, the token is bounded to
// this merchant, this session and the total, and the wallet is not touched.
func TestPayCheckout_Approved(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	before := c.onChain(a)
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)

	if res.Status != "approved" || res.OrderID != "ord_1" || len(res.PaymentRef) != 15 || res.Currency != "USD" || res.Source != "card" || res.Amount != "2.50" {
		t.Fatalf("result = %+v", res)
	}
	p := c.attempt(a, session, 1)
	if p.ID != res.PurchaseID || p.Status != "approved" || p.Ref != res.PaymentRef || p.ReservationStatus != "committed" || c.orderOf(p.ID) != "ord_1" {
		t.Fatalf("purchase = %+v", p)
	}
	if got := c.used(a); got != sessionMicros {
		t.Errorf("daily counter %d, want %d", got, sessionMicros)
	}
	if got := c.onChain(a); got != before {
		t.Errorf("the wallet moved from %d to %d", before, got)
	}
	wantCounts(t, c.shop, 1, 1, 1)
	keys, bodies := c.shop.seenTokenKeys(), c.shop.seenTokenBodies()
	b := bodies[0]
	if keys[0] != res.PurchaseID.String() || b.MaxAmountMinor != sessionCents || b.Currency != "USD" || b.MerchantID != shopMerchant || b.CheckoutSessionID != session {
		t.Errorf("token request %q %+v", keys[0], b)
	}
	if ahead := b.ExpiresAt.Sub(c.clk.Now()); ahead <= 0 || ahead > 4*time.Minute+30*time.Second {
		t.Errorf("the token expires %v ahead, want at most 4m30s", ahead)
	}
	if got := c.shop.seenCompleteKeys(); !reflect.DeepEqual(got, []string{res.PurchaseID.String()}) {
		t.Errorf("complete keys %v", got)
	}
}

// B12: a card short of funds is declined with code 51, released and not retryable, and the same session replays it.
func TestPayCheckout_Declined51_ReleasedNotRetryable(t *testing.T) {
	c := newCheckoutRig(t)
	c.issuer.SetDefaultOutcome(fake.OutcomeInsufficientFunds)
	a := c.cardAgent(agentOpts{})
	before := c.onChain(a)
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.InsufficientFunds, false)
	if !strings.Contains(res.Message, "(response code 51)") {
		t.Errorf("message %q", res.Message)
	}
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" {
		t.Errorf("reservation %s, want released", p.ReservationStatus)
	}
	if c.used(a) != 0 || c.onChain(a) != before {
		t.Errorf("counter %d, wallet %d -> %d", c.used(a), before, c.onChain(a))
	}
	if again := c.checkout(a, session); !reflect.DeepEqual(again, res) {
		t.Fatalf("replay = %+v, want %+v", again, res)
	}
	wantCounts(t, c.shop, 1, 1, 0)
	if n := c.purchaseCount(a); n != 1 {
		t.Errorf("%d purchases, want 1", n)
	}
}

// A decline whose response code is not two digits still settles: Shop3 replays its stored 200, so leaving it paying
// would hold the session for good. The code never reaches the agent, and the purchase is unknown, released.
func TestPayCheckout_DeclinedWithOddCode_UnknownReleased(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.code = "5x" })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.Unknown, false)
	if strings.Contains(res.Message, "5x") {
		t.Errorf("message %q carries the shop's code", res.Message)
	}
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" || c.used(a) != 0 {
		t.Errorf("reservation %s, counter %d; want released and 0", p.ReservationStatus, c.used(a))
	}
	if again := c.checkout(a, session); !reflect.DeepEqual(again, res) {
		t.Fatalf("replay = %+v, want %+v", again, res)
	}
	wantCounts(t, c.shop, 1, 1, 0)
}

// B13: rules set at the issuer decline a payment the gateway's own rules allow.
func TestPayCheckout_IssuerRules_B13(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	for outcome, want := range map[fake.Outcome]reasons.Reason{
		fake.OutcomeOverLimit:    reasons.LimitExceeded,
		fake.OutcomeNotPermitted: reasons.SellerNotAllowed,
		fake.OutcomeRestricted:   reasons.AgentFrozen,
	} {
		c.setCard(a, outcome)
		res := c.checkout(a, c.shop.newSession(sessionCents))
		wantDeclined(t, res, want, false)
		if res.OrderID != "" {
			t.Errorf("%s: order %q", outcome, res.OrderID)
		}
	}
	if _, _, orders := c.shop.counts(); orders != 0 {
		t.Errorf("%d orders, want none", orders)
	}
}

// The shop's total rises after the gateway's re-read and before its complete: the token's maximum stops the charge, and
// the purchase is a payment mismatch, released.
func TestPayCheckout_PriceBump_PaymentMismatch(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.priceBumpAfter = 2 })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.PaymentMismatch, false)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" || c.orderOf(p.ID) != "" {
		t.Errorf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 1, 1, 0)
}

// ADR 0036: the acquirer authorized but the shop answered 503. The retry with the same key and token resolves the
// pending payment, and there is one order.
func TestPayCheckout_AcquirerTimeout_RetrySameKey_OneOrder(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.timeouts = 1 })
	a := c.cardAgent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	if res.Status != "approved" || res.OrderID != "ord_1" {
		t.Fatalf("result = %+v", res)
	}
	wantCounts(t, c.shop, 1, 2, 1)
	id := res.PurchaseID.String()
	if got := c.shop.seenCompleteKeys(); !reflect.DeepEqual(got, []string{id, id}) {
		t.Errorf("complete keys %v, want the purchase ID twice", got)
	}
}

// ADR 0036: two unclear answers leave the purchase paying, and a second call for the session waits rather than making
// attempt 2. The shop completes the session on its own, and the reconciler's replay finds the order, once.
func TestPayCheckout_CompleteFailsTwice_StaysPayingThenReconcilerSettles(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.timeouts = 2 })
	c.co.AwaitFor = 200 * time.Millisecond
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	if res.Status != purchases.StatusPending || !res.Retryable || !strings.Contains(res.Message, "pay_checkout again") {
		t.Fatalf("result = %+v", res)
	}
	if p := c.attempt(a, session, 1); p.Status != "paying" || p.ReservationStatus != "reserved" {
		t.Fatalf("purchase %+v", p)
	}
	if again := c.checkout(a, session); again.Status != purchases.StatusPending || again.PurchaseID != res.PurchaseID {
		t.Fatalf("second call = %+v, want the same pending purchase", again)
	}
	if n := c.purchaseCount(a); n != 1 {
		t.Fatalf("%d purchases: the second call made a new attempt", n)
	}
	c.shop.resolvePending(session)

	rec := purchases.NewReconciler(c.co)
	c.clk.Advance(11 * time.Second)
	c.once(rec)
	if p := c.attempt(a, session, 1); p.Status != "paying" {
		t.Fatalf("the reconciler settled before the token expired: %+v", p)
	}
	c.clk.Advance(pastTokenLife)
	c.once(rec)
	p := c.attempt(a, session, 1)
	if p.Status != "approved" || p.ReservationStatus != "committed" || c.orderOf(p.ID) != "ord_1" {
		t.Fatalf("purchase %+v order %q", p, c.orderOf(p.ID))
	}
	c.once(rec)
	wantCounts(t, c.shop, 1, 3, 1)
	if got := c.checkout(a, session); got.Status != "approved" || got.OrderID != "ord_1" {
		t.Errorf("after the reconciler: %+v", got)
	}
}

// ADR 0036: a connection cut during complete may have charged the card, so it is retried with the same key, never
// released as the shop's error.
func TestPayCheckout_ConnectionResetOnComplete_RetriedNotReleased(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.drop = 1 })
	a := c.cardAgent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	if res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	id := res.PurchaseID.String()
	if dropped, done := c.shop.seenDroppedKeys(), c.shop.seenCompleteKeys(); !reflect.DeepEqual(dropped, []string{id}) || !reflect.DeepEqual(done, []string{id}) {
		t.Errorf("dropped %v, completed %v: want the purchase ID on both", dropped, done)
	}
}

// ADR 0036: a provider that does not answer the token request sent nothing to the card network, so the purchase is
// released as retryable, no complete is sent, and the next call for the session makes attempt 2.
func TestPayCheckout_TokenUnavailable_ReleasedRetryable(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.tokenStatus = http.StatusServiceUnavailable })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.ProcessorUnavailable, true)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" || len(p.Signed) != 0 {
		t.Fatalf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 1, 0, 0)
	c.shop.set(func(s *testShop) { s.tokenStatus = 0 })
	if res := c.checkout(a, session); res.Status != "approved" || res.PurchaseID != c.attempt(a, session, 2).ID {
		t.Fatalf("attempt 2 = %+v", res)
	}
	if keys := c.shop.seenTokenKeys(); len(keys) != 2 || keys[0] == keys[1] {
		t.Errorf("token keys %v, want two different", keys)
	}
}

// A 409 on the first complete comes before the shop records any payment, so the purchase is released and no order is
// the agent's, even though another buyer's order exists.
func TestPayCheckout_FirstComplete409_ReleasedNothingCharged(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	c.shop.set(func(s *testShop) { s.onToken = func(*http.Request) { s.completeByOther(session) } })
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.SellerError, true)
	p := c.attempt(a, session, 1)
	if p.ReservationStatus != "released" || c.orderOf(p.ID) != "" || res.OrderID != "" {
		t.Errorf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 1, 1, 1)
}

// ADR 0029: a retryable decline does not hold the session; the next call makes a new purchase with a new token key.
func TestPayCheckout_Retryable91_NewPurchaseAllowed(t *testing.T) {
	c := newCheckoutRig(t)
	c.issuer.SetDefaultOutcome(fake.OutcomeTimeout)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	first := c.checkout(a, session)
	wantDeclined(t, first, reasons.ProcessorUnavailable, true)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" {
		t.Errorf("attempt 1 reservation %s", p.ReservationStatus)
	}
	c.setCard(a, fake.OutcomeApproved)
	second := c.checkout(a, session)
	if second.Status != "approved" || second.PurchaseID == first.PurchaseID || second.PurchaseID != c.attempt(a, session, 2).ID {
		t.Fatalf("second = %+v", second)
	}
	if n := c.purchaseCount(a); n != 2 {
		t.Errorf("%d purchases, want 2", n)
	}
	wantCounts(t, c.shop, 2, 2, 1)
	if keys := c.shop.seenTokenKeys(); keys[0] == keys[1] {
		t.Errorf("both attempts used token key %s", keys[0])
	}
}

// Code 14 right after onboarding is the card still opening (retryable); ten seconds later it means no usable card.
func TestPayCheckout_Code14_ByOnboardingAge(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.code = "14" })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.ProcessorUnavailable, true)
	c.clk.Advance(11 * time.Second)
	wantDeclined(t, c.checkout(a, session), reasons.NoFundingSource, false)
}

// P5: a provider the operator did not name gets no card: nothing is reserved and the card is never opened.
func TestPayCheckout_UnknownProvider_NoCardSent(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.psp = "evil" })
	a := c.cardAgent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.SellerError, true)
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 || c.cards.n.Load() != 0 {
		t.Errorf("purchase %v, %d rows, card opened %d times", res.PurchaseID, c.purchaseCount(a), c.cards.n.Load())
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// A session whose merchant differs from the shop's descriptor is a payment mismatch, released before any token.
func TestPayCheckout_MerchantMismatch_PaymentMismatch(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.descMerchant = "other" })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.PaymentMismatch, false)
	if !strings.Contains(res.Message, "merchant ID") {
		t.Errorf("message %q", res.Message)
	}
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" {
		t.Errorf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// B20: an agent with no issuer link has no funding source. Nothing is recorded and the shop is asked only for its
// descriptor.
func TestPayCheckout_NoLink_NoFundingSourceNothingReserved(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.agent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.NoFundingSource, false)
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 || c.reservationCount(a) != 0 {
		t.Errorf("purchase %v, %d rows, %d reservations", res.PurchaseID, c.purchaseCount(a), c.reservationCount(a))
	}
	if c.shop.reads() != 0 {
		t.Errorf("the session was read %d times", c.shop.reads())
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// B21 (the card half): a broken connection is the same as no link.
func TestPayCheckout_BrokenConnection_NoFundingSource(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	if _, err := c.pool.Exec(context.Background(), "update issuer_connections set status = 'broken' where id = $1", c.connRow.ID); err != nil {
		t.Fatal(err)
	}
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.NoFundingSource, false)
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 {
		t.Errorf("purchase %v, %d rows", res.PurchaseID, c.purchaseCount(a))
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// P7: an agent whose owner asks to confirm is not paid: the purchase waits with its reservation, and nothing goes to
// the shop or the payment provider before a confirm: no profile, no token request, no payment.
func TestPayCheckout_P7_AgentThatNeedsConfirmationIsNotPaid(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	if res.Status != purchases.StatusAwaitingConfirmation || res.Reason != "" || res.Retryable {
		t.Fatalf("result = %+v, want awaiting_confirmation", res)
	}
	if p := c.attempt(a, session, 1); p.ReservationStatus != "reserved" || p.Status != "awaiting_confirmation" || p.Signed != nil {
		t.Errorf("purchase %+v", p)
	}
	if n := c.shop.updates(); n != 0 {
		t.Errorf("the shop got %d profile updates", n)
	}
	if n := c.cards.n.Load(); n != 0 {
		t.Errorf("the card was opened %d times", n)
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// B22: an agent linked before its issuer was turned off cannot pay by card: the decline is the one a broken connection
// gives, the payment provider hears nothing and the daily counter does not move.
func TestCheckout_B22_SwitchedOffIssuerCannotPay(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	c.cards.none = true
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.NoFundingSource, false)
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 || c.used(a) != 0 {
		t.Errorf("purchase %v, %d rows, daily counter %d", res.PurchaseID, c.purchaseCount(a), c.used(a))
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// ADR 0035: until the issuer holds the agent's current rules, a card payment is processor_unavailable and nothing is
// recorded; once the sync lands, the same call goes through.
func TestPayCheckout_Unsynced_ProcessorUnavailable(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	if _, err := c.q.UpdateRules(context.Background(), db.UpdateRulesParams{AgentID: a.ID, PerPurchaseMicro: 6 * unit, DailyMicro: 20 * unit, BlockedCategories: []string{}}); err != nil {
		t.Fatal(err)
	}
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	wantDeclined(t, res, reasons.ProcessorUnavailable, true)
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 {
		t.Fatalf("purchase %v, %d rows", res.PurchaseID, c.purchaseCount(a))
	}
	if err := c.links.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res := c.checkout(a, session); res.Status != "approved" {
		t.Fatalf("after the sync: %+v", res)
	}
}

// B17 (the card half): a link that is closing records a no_funding_source decline and asks for no token.
func TestPayCheckout_ClosingLink_NoFundingSource(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	if _, err := c.q.StartOffboarding(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.NoFundingSource, false)
	if res.PurchaseID == uuid.Nil || c.purchaseCount(a) != 1 {
		t.Errorf("purchase %v, %d rows: want one recorded decline", res.PurchaseID, c.purchaseCount(a))
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// P3, AGENTS rule 5: the same call twice gives the same bytes, one purchase, one token and one complete.
func TestPayCheckout_Duplicate(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	first, err := json.Marshal(c.checkout(a, session))
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(c.checkout(a, session))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) || !strings.Contains(string(first), `"Status":"approved"`) {
		t.Fatalf("first %s\nsecond %s", first, second)
	}
	if n := c.purchaseCount(a); n != 1 {
		t.Errorf("%d purchases, want 1", n)
	}
	wantCounts(t, c.shop, 1, 1, 1)
}

// ADR 0067: a checkout is keyed by its session and takes no fingerprint. Two sessions are two purchases, a session
// replays its stored result, and no checkout row carries a request hash.
func TestPayCheckout_KeyIsTheSession_DifferentSessionNotRefused(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	one, two := c.shop.newSession(sessionCents), c.shop.newSession(sessionCents)

	first, second := c.checkout(a, one), c.checkout(a, two)
	if first.Status != "approved" || second.Status != "approved" || first.PurchaseID == second.PurchaseID {
		t.Fatalf("results %+v and %+v", first, second)
	}
	if again := c.checkout(a, one); !reflect.DeepEqual(again, first) {
		t.Fatalf("replay = %+v, want the stored result %+v", again, first)
	}
	var rows, hashed int
	if err := c.pool.QueryRow(context.Background(), "select count(*), count(request_hash) from purchases where agent_id = $1", a.ID).Scan(&rows, &hashed); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || hashed != 0 {
		t.Fatalf("%d checkout rows, %d with a request hash; want 2 and 0", rows, hashed)
	}
}

// P3, AGENTS rule 5: twenty concurrent calls on one session make one purchase and one order, and all answer alike.
func TestPayCheckout_Concurrent(t *testing.T) {
	c := newCheckoutRigOn(t, dbtest.NewLimited(t, 2))
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results := make([]purchases.Result, 20)
	errs := make([]error, 20)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			<-start
			results[i], errs[i] = c.co.Checkout(ctx, a, purchases.CheckoutInput{ShopURL: c.shop.url(""), SessionID: session})
		})
	}
	close(start)
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("the burst did not finish within 30 seconds")
	}
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if !reflect.DeepEqual(results[i], results[0]) {
			t.Fatalf("call %d differs:\n %+v\n %+v", i, results[i], results[0])
		}
	}
	if results[0].Status != "approved" {
		t.Fatalf("result = %+v", results[0])
	}
	if n := c.purchaseCount(a); n != 1 {
		t.Errorf("%d purchases, want 1", n)
	}
	wantCounts(t, c.shop, 1, 1, 1)
	if n := c.shop.updates(); n != 1 {
		t.Errorf("%d profile updates, want 1", n)
	}
}

// ADR 0095: a duplicate that looked for the session's purchase before the first call reserved, and reads the session
// after the first call paid, sees it completed. It answers the stored result, not a refusal of its own.
func TestPayCheckout_LateDuplicate_ReturnsTheStoredResult(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)

	parked, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) }) // runs before the shop closes, so a failure cannot hang
	c.shop.set(func(s *testShop) {
		s.onRead = func(*http.Request) {
			if first.CompareAndSwap(false, true) {
				close(parked)
				<-release
			}
		}
	})

	type answer struct {
		res purchases.Result
		err error
	}
	late := make(chan answer, 1)
	go func() {
		res, err := c.co.Checkout(context.Background(), a, purchases.CheckoutInput{ShopURL: c.shop.url(""), SessionID: session})
		late <- answer{res, err}
	}()
	select {
	case <-parked: // the late call found no purchase and now waits on its session read
	case <-time.After(5 * time.Second):
		t.Fatal("the late call never read the session")
	}

	winner := c.checkout(a, session)
	if winner.Status != "approved" {
		t.Fatalf("winner = %+v", winner)
	}
	releaseOnce.Do(func() { close(release) })

	var got answer
	select {
	case got = <-late:
	case <-time.After(30 * time.Second):
		t.Fatal("the late call did not answer")
	}
	if got.err != nil {
		t.Fatalf("late call: %v", got.err)
	}
	if !reflect.DeepEqual(got.res, winner) {
		t.Fatalf("late call = %+v, want the stored result %+v", got.res, winner)
	}
	if n := c.purchaseCount(a); n != 1 {
		t.Errorf("%d purchases, want 1", n)
	}
	wantCounts(t, c.shop, 1, 1, 1)
	if n := c.shop.updates(); n != 1 {
		t.Errorf("%d profile updates, want 1", n)
	}
}

// ADR 0095: a session someone else paid, with no purchase of this agent under the attempt, keeps the call's own refusal.
func TestPayCheckout_RefusedWithNoPurchase_StillRefuses(t *testing.T) {
	t.Run("no attempt before", func(t *testing.T) {
		c := newCheckoutRig(t)
		a := c.cardAgent(agentOpts{})
		session := c.shop.newSession(sessionCents)
		c.shop.completeByOther(session)

		res := c.checkout(a, session)
		wantDeclined(t, res, reasons.SellerError, true)
		if res.PurchaseID != uuid.Nil {
			t.Errorf("purchase ID %s, want none", res.PurchaseID)
		}
		if n := c.purchaseCount(a); n != 0 {
			t.Errorf("%d purchases, want 0", n)
		}
		wantCounts(t, c.shop, 0, 0, 1)
		if n := c.shop.updates(); n != 0 {
			t.Errorf("%d profile updates, want 0", n)
		}
	})
	t.Run("an earlier attempt ended retryable", func(t *testing.T) {
		c := newCheckoutRig(t)
		c.issuer.SetDefaultOutcome(fake.OutcomeTimeout)
		a := c.cardAgent(agentOpts{})
		session := c.shop.newSession(sessionCents)
		wantDeclined(t, c.checkout(a, session), reasons.ProcessorUnavailable, true)
		c.shop.completeByOther(session)

		res := c.checkout(a, session) // attempt 2 has no purchase, so the old decline is not its answer
		wantDeclined(t, res, reasons.SellerError, true)
		if res.PurchaseID != uuid.Nil {
			t.Errorf("purchase ID %s, want none", res.PurchaseID)
		}
		if n := c.purchaseCount(a); n != 1 {
			t.Errorf("%d purchases, want 1", n)
		}
	})
}

// Every outside effect is written down before the next one, so a crash at either point settles once and the session
// can be paid by a later attempt.
func TestPayCheckout_CrashAfterTokenBeforeComplete_SettlesOnce(t *testing.T) {
	t.Run("complete never processed", func(t *testing.T) {
		c := newCheckoutRig(t)
		c.shop.set(func(s *testShop) { s.drop = 2 })
		a := c.cardAgent(agentOpts{})
		session := c.shop.newSession(sessionCents)
		res := c.checkout(a, session)
		if res.Status != purchases.StatusPending {
			t.Fatalf("result = %+v", res)
		}
		p := c.attempt(a, session, 1)
		if p.Status != "paying" || len(p.Signed) == 0 {
			t.Fatalf("purchase %+v", p)
		}
		wantCounts(t, c.shop, 1, 0, 0)
		if id := res.PurchaseID.String(); !reflect.DeepEqual(c.shop.seenDroppedKeys(), []string{id, id}) {
			t.Fatalf("dropped %v: want the first call and its one retry, both under the purchase ID", c.shop.seenDroppedKeys())
		}
		rec := purchases.NewReconciler(c.co)
		c.clk.Advance(pastTokenLife)
		c.once(rec)
		if p := c.attempt(a, session, 1); p.Status != "expired" || p.ReservationStatus != "released" {
			t.Fatalf("after the replay: %+v", p)
		}
		c.once(rec)
		wantCounts(t, c.shop, 1, 1, 0)
		if res := c.checkout(a, session); res.Status != "approved" || res.PurchaseID != c.attempt(a, session, 2).ID {
			t.Fatalf("attempt 2 = %+v", res)
		}
		wantCounts(t, c.shop, 2, 2, 1)
	})
	t.Run("crash before the mark", func(t *testing.T) {
		c := newCheckoutRig(t)
		a := c.cardAgent(agentOpts{})
		session := c.shop.newSession(sessionCents)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c.shop.set(func(s *testShop) {
			s.onToken = func(r *http.Request) {
				cancel()
				<-r.Context().Done() // the gateway has hung up: the token is never read
			}
		})
		if res := c.checkoutCtx(ctx, a, session); res.Status != purchases.StatusPending {
			t.Fatalf("result = %+v", res)
		}
		c.shop.set(func(s *testShop) { s.onToken = nil })
		if p := c.attempt(a, session, 1); p.Status != "reserved" || len(p.Signed) != 0 {
			t.Fatalf("purchase %+v", p)
		}
		rec := purchases.NewReconciler(c.co)
		c.touch(a, c.key(session, 1))
		c.clk.Advance(2*time.Minute + time.Second)
		c.once(rec)
		if p := c.attempt(a, session, 1); p.Status != "expired" || p.ReservationStatus != "released" {
			t.Fatalf("after the reconciler: %+v", p)
		}
		if res := c.checkout(a, session); res.Status != "approved" {
			t.Fatalf("attempt 2 = %+v", res)
		}
		wantCounts(t, c.shop, 2, 1, 1)
	})
}

// The shop completed the session but the caller left before reading the reply. The reconciler's replay gets the
// stored 200 and approves with the order.
func TestReconciler_Checkout_ReplayFindsCompletion(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.shop.set(func(s *testShop) {
		s.onPaid = func(r *http.Request) {
			cancel()
			<-r.Context().Done()
		}
	})
	if res := c.checkoutCtx(ctx, a, session); res.Status != purchases.StatusPending {
		t.Fatalf("result = %+v", res)
	}
	c.shop.set(func(s *testShop) { s.onPaid = nil })
	c.clk.Advance(pastTokenLife)
	c.once(purchases.NewReconciler(c.co))
	p := c.attempt(a, session, 1)
	if p.Status != "approved" || p.ReservationStatus != "committed" || c.orderOf(p.ID) != "ord_1" || len(p.Ref) != 15 {
		t.Fatalf("purchase %+v order %q", p, c.orderOf(p.ID))
	}
	wantCounts(t, c.shop, 1, 2, 1)
}

// The session was cancelled while the purchase was paying and nothing was authorized: the replay gets a 409 with no
// order, and the purchase expires, released.
func TestReconciler_Checkout_409WithoutOrder_Released(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.drop = 2 })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	if res.Status != purchases.StatusPending {
		t.Fatalf("result = %+v", res)
	}
	if id := res.PurchaseID.String(); !reflect.DeepEqual(c.shop.seenDroppedKeys(), []string{id, id}) {
		t.Fatalf("dropped %v", c.shop.seenDroppedKeys())
	}
	c.shop.cancelSession(session)
	c.clk.Advance(pastTokenLife)
	c.once(purchases.NewReconciler(c.co))
	if p := c.attempt(a, session, 1); p.Status != "expired" || p.ReservationStatus != "released" {
		t.Fatalf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 1, 1, 0)
}

// A paying checkout is not listed until its token has been expired a minute, so rows not yet due never fill the
// reconciler's batch and hold up x402 purchases or expiries; a replay that stays unclear moves it to the back.
func TestReconciler_Checkout_DueAfterTokenExpiry_UnclearReplayRequeued(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.timeouts = 3 })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	if res := c.checkout(a, session); res.Status != purchases.StatusPending {
		t.Fatalf("result = %+v", res)
	}
	id := c.attempt(a, session, 1).ID
	listed := func() bool {
		t.Helper()
		now := c.clk.Now()
		rows, err := c.q.ListDuePurchases(context.Background(), db.ListDuePurchasesParams{
			UpdatedBefore: now.Add(-10 * time.Second), TokenExpiredBefore: now.Add(-time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	c.clk.Advance(11 * time.Second)
	if listed() {
		t.Fatal("listed before its token expired")
	}
	c.clk.Advance(pastTokenLife)
	if !listed() {
		t.Fatal("not listed a minute after its token expired")
	}
	rec := purchases.NewReconciler(c.co)
	c.once(rec)
	if p := c.attempt(a, session, 1); p.Status != "paying" {
		t.Fatalf("a 503 replay settled the purchase: %+v", p)
	}
	if listed() {
		t.Fatal("the unclear replay left the purchase at the front of the queue")
	}
	c.clk.Advance(11 * time.Second)
	c.once(rec)
	if p := c.attempt(a, session, 1); p.Status != "approved" || p.ReservationStatus != "committed" {
		t.Fatalf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 1, 4, 1)
}

// P4: neither the card number nor the payment token appears in a log line, a result, the raw detail or the stored
// payment bytes; the token is stored sealed and opens only under its purchase.
func TestPayCheckout_CardNumberAndTokenNeverStoredOrLogged_P4(t *testing.T) {
	logs := captureLogs(t)
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	approved := c.checkout(a, c.shop.newSession(sessionCents))
	c.shop.set(func(s *testShop) { s.timeouts = 2 })
	pending := c.checkout(a, c.shop.newSession(sessionCents))
	c.shop.set(func(s *testShop) { s.priceBumpAfter = 2 })
	mismatch := c.checkout(a, c.shop.newSession(sessionCents))
	if approved.Status != "approved" || pending.Status != purchases.StatusPending || mismatch.Reason != reasons.PaymentMismatch {
		t.Fatalf("results %s, %s, %s", approved.Status, pending.Status, mismatch.Reason)
	}

	var seen strings.Builder
	seen.WriteString(logs.String())
	for _, res := range []purchases.Result{approved, pending, mismatch} {
		b, _ := json.Marshal(res)
		seen.Write(b)
	}
	rows, err := c.pool.Query(context.Background(), "select id, raw::text, coalesce(signed_payment, '') from purchases where agent_id = $1", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	type stored struct {
		id     uuid.UUID
		raw    string
		signed []byte
	}
	var all []stored
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.id, &s.raw, &s.signed); err != nil {
			t.Fatal(err)
		}
		all = append(all, s)
		seen.WriteString(s.raw)
		seen.Write(s.signed)
	}
	rows.Close()
	tokens := c.shop.mintedTokens()
	if len(tokens) != 3 || len(all) != 3 {
		t.Fatalf("%d tokens, %d purchases", len(tokens), len(all))
	}
	for _, secret := range append(tokens, fake.CardApproved) {
		if strings.Contains(seen.String(), secret) {
			t.Fatalf("a secret appears in logs, results or stored purchases") // the value itself is not printed
		}
	}
	for _, s := range all {
		want := c.shop.tokenFor(s.id.String())
		got, err := c.sealer.Open(s.signed, []byte("purchases:"+s.id.String()))
		if err != nil || string(got) != want {
			t.Errorf("purchase %s: the sealed token does not open to the minted one (%v)", s.id, err)
		}
		if _, err := c.sealer.Open(s.signed, []byte("purchases:"+uuid.NewString())); err == nil {
			t.Errorf("purchase %s: the sealed token opens under another purchase", s.id)
		}
	}
}

// The address the testProfile sends, in the shop's shape.
func wantAddress() map[string]any {
	return map[string]any{
		"name": profileName, "line_one": profileLineOne, "line_two": profileLineTwo, "city": profileCity, "state": profileRegion,
		"postal_code": profilePostalCode, "country": profileCountry,
	}
}

// ADR 0074: with no profile, a card checkout is refused before the session is read and before any card, token or
// update. Only the shop's descriptor (GET /v1/merchant, cached for an hour) may already have been read.
func TestPayCheckout_NoProfile_ProfileIncompleteBeforeAnyShopOrCardCall(t *testing.T) {
	c := newCheckoutRig(t)
	c.clearProfile()
	a := c.cardAgent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.ProfileIncomplete, false)
	if !strings.Contains(res.Message, "name, email, line_one, city, region, postal_code, country") {
		t.Errorf("message %q does not name all seven fields", res.Message)
	}
	if res.PurchaseID != uuid.Nil || c.purchaseCount(a) != 0 || c.reservationCount(a) != 0 {
		t.Errorf("purchase %v, %d rows, %d reservations", res.PurchaseID, c.purchaseCount(a), c.reservationCount(a))
	}
	if c.shop.reads() != 0 || c.shop.updates() != 0 || c.cards.n.Load() != 0 {
		t.Errorf("%d session reads, %d updates, card opened %d times", c.shop.reads(), c.shop.updates(), c.cards.n.Load())
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

func TestPayCheckout_PartialProfile_MessageNamesOnlyTheMissingFields(t *testing.T) {
	c := newCheckoutRig(t)
	p := testProfile()
	p.City, p.PostalCode = "", ""
	c.setProfile(p)
	a := c.cardAgent(agentOpts{})
	res := c.checkout(a, c.shop.newSession(sessionCents))
	wantDeclined(t, res, reasons.ProfileIncomplete, false)
	if !strings.Contains(res.Message, "missing city, postal_code, so") || strings.Contains(res.Message, "line_one") {
		t.Errorf("message %q", res.Message)
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// ADR 0074: the gateway sends the buyer and the address from the owner's profile, keyed by the purchase, after the
// reservation and before the token.
func TestPayCheckout_SendsTheExactBuyerAndAddressBeforeTheToken(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	if res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	want := map[string]any{
		"buyer":               map[string]any{"full_name": profileName, "email": profileEmail, "phone_number": profilePhone},
		"fulfillment_details": map[string]any{"address": wantAddress()},
	}
	bodies, keys := c.shop.seenUpdateBodies(), c.shop.seenUpdateKeys()
	if len(bodies) != 1 || !reflect.DeepEqual(bodies[0], want) {
		t.Fatalf("update bodies %v, want %v", bodies, want)
	}
	if keys[0] != res.PurchaseID.String() {
		t.Errorf("update key %q, want the purchase ID %s", keys[0], res.PurchaseID)
	}
	if got := c.shop.callOrder(); !reflect.DeepEqual(got, []string{"read", "update", "read", "token", "complete"}) {
		t.Errorf("calls %v, want read, update, read, token, complete", got)
	}
	if got := c.shop.addressOf(session); !reflect.DeepEqual(got, wantAddress()) {
		t.Errorf("the shop holds %v", got)
	}
}

// An empty phone or line two is left out of the body, never sent as "".
func TestPayCheckout_OptionalFieldsAreLeftOut(t *testing.T) {
	c := newCheckoutRig(t)
	p := testProfile()
	p.Phone, p.LineTwo = "", ""
	c.setProfile(p)
	a := c.cardAgent(agentOpts{})
	if res := c.checkout(a, c.shop.newSession(sessionCents)); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	body := c.shop.seenUpdateBodies()[0]
	buyer := body["buyer"].(map[string]any)
	address := body["fulfillment_details"].(map[string]any)["address"].(map[string]any)
	if _, ok := buyer["phone_number"]; ok {
		t.Errorf("buyer %v carries phone_number", buyer)
	}
	if _, ok := address["line_two"]; ok {
		t.Errorf("address %v carries line_two", address)
	}
}

// ADR 0074: a session already ready for payment may hold an address the model set through the shop's own tools, which
// the shop never echoes, so the gateway always overwrites it.
func TestPayCheckout_ReadySessionWithAnotherAddress_IsOverwritten(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	other := map[string]any{"name": "Mallory", "line_one": "9 Elsewhere", "city": "Nowhere", "state": "NV", "postal_code": "00000", "country": "US"}
	session := c.shop.newReadySession(sessionCents, other)
	if res := c.checkout(a, session); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	if c.shop.updates() != 1 || !reflect.DeepEqual(c.shop.addressOf(session), wantAddress()) {
		t.Fatalf("%d updates; the shop holds %v", c.shop.updates(), c.shop.addressOf(session))
	}
}

// ADR 0074: a rule decline comes from the reservation, before the update, so the owner's personal data never goes to a
// seller the owner did not allow, or for an agent that may not pay.
func TestPayCheckout_RulesDeclineSendsNoProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		opts agentOpts
		want reasons.Reason
	}{
		"seller not on the allowed list": {agentOpts{sellers: []string{"other.example"}}, reasons.SellerNotAllowed},
		"frozen agent":                   {agentOpts{status: "frozen"}, reasons.AgentFrozen},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(tc.opts)
			res := c.checkout(a, c.shop.newSession(sessionCents))
			wantDeclined(t, res, tc.want, false)
			if res.PurchaseID == uuid.Nil || c.purchaseCount(a) != 1 {
				t.Errorf("purchase %v, %d rows: want one recorded decline", res.PurchaseID, c.purchaseCount(a))
			}
			if c.shop.updates() != 0 {
				t.Errorf("%d profile updates, want none", c.shop.updates())
			}
			wantCounts(t, c.shop, 0, 0, 0)
		})
	}
}

// The shop refuses the update: the purchase is released as seller_error, retryable, and no token is minted.
func TestPayCheckout_ProfileUpdateRefused_ReleasedRetryable(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.updateStatus = http.StatusBadRequest })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.SellerError, true)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" || c.used(a) != 0 {
		t.Errorf("purchase %+v, counter %d", p, c.used(a))
	}
	wantCounts(t, c.shop, 0, 0, 0)
	if c.cards.n.Load() != 0 {
		t.Errorf("card opened %d times", c.cards.n.Load())
	}
}

// The session still needs something after the update (here the shop ignored the address): seller_error, released, no
// token.
func TestPayCheckout_StillNotReadyAfterTheUpdate_ReleasedSellerError(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.ignoreAddress = true })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.SellerError, true)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" {
		t.Errorf("purchase %+v", p)
	}
	if c.shop.updates() != 1 {
		t.Errorf("%d updates, want 1", c.shop.updates())
	}
	wantCounts(t, c.shop, 0, 0, 0)
}

// The total moves between the first read and the re-read after the update: payment_mismatch, released, no token.
func TestPayCheckout_TotalChangesAfterTheProfileUpdate_PaymentMismatchNoToken(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.priceBumpAfter = 1 })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.PaymentMismatch, false)
	if p := c.attempt(a, session, 1); p.ReservationStatus != "released" {
		t.Errorf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 0, 0, 0)
	if c.cards.n.Load() != 0 {
		t.Errorf("card opened %d times", c.cards.n.Load())
	}
}

// ADR 0074: the update is keyed by the purchase, so after a retryable decline and a profile edit the next attempt sends
// the new body under a new key, and the shop accepts it.
func TestPayCheckout_ProfileEditedBetweenAttempts_NewKeyAccepted(t *testing.T) {
	c := newCheckoutRig(t)
	c.shop.set(func(s *testShop) { s.updateStatus = http.StatusServiceUnavailable })
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)
	wantDeclined(t, c.checkout(a, session), reasons.SellerError, true)
	p := testProfile()
	p.City = "Portland"
	c.setProfile(p)
	c.shop.set(func(s *testShop) { s.updateStatus = 0 })
	res := c.checkout(a, session)
	if res.Status != "approved" || res.PurchaseID != c.attempt(a, session, 2).ID {
		t.Fatalf("attempt 2 = %+v", res)
	}
	keys, bodies := c.shop.seenUpdateKeys(), c.shop.seenUpdateBodies()
	if len(keys) != 2 || keys[0] == keys[1] || keys[1] != res.PurchaseID.String() {
		t.Fatalf("update keys %v, want two, the second the purchase ID", keys)
	}
	if city := bodies[1]["fulfillment_details"].(map[string]any)["address"].(map[string]any)["city"]; city != "Portland" {
		t.Errorf("second update city %v, want Portland", city)
	}
}

// ADR 0074: the profile reaches only the shop. It is never in a log line, a result or a purchase's raw detail.
func TestPayCheckout_ProfileNeverLoggedOrStored(t *testing.T) {
	logs := captureLogs(t)
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{})
	approved := c.checkout(a, c.shop.newSession(sessionCents))
	c.shop.set(func(s *testShop) { s.updateStatus = http.StatusBadRequest })
	refused := c.checkout(a, c.shop.newSession(sessionCents))
	if approved.Status != "approved" || refused.Reason != reasons.SellerError {
		t.Fatalf("results %+v and %+v", approved, refused)
	}
	var seen strings.Builder
	seen.WriteString(logs.String())
	for _, res := range []purchases.Result{approved, refused} {
		b, _ := json.Marshal(res)
		seen.Write(b)
	}
	rows, err := c.pool.Query(context.Background(), "select raw::text from purchases where agent_id = $1", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(raws) != 2 {
		t.Fatalf("%d purchases, %v", len(raws), err)
	}
	for _, r := range raws {
		seen.WriteString(r)
	}
	for _, v := range []string{profileEmail, profilePhone, profileLineOne, profilePostalCode} {
		if strings.Contains(seen.String(), v) {
			t.Errorf("%q appears in a log, a result or a stored purchase", v)
		}
	}
}

// B25: a card purchase that needs the owner's confirmation waits after the amount and merchant checks and before the
// profile goes to the shop. The confirm starts Resume, which checks the link, the issuer and the profile again.

// resume pays a confirmed purchase the way the gateway does after the owner's confirm.
func (c *checkoutRig) resume(id uuid.UUID) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := c.co.Resume(ctx, id); err != nil {
		c.t.Fatalf("Resume: %v", err)
	}
}

// parkedCheckout pays the session once and expects the purchase to be waiting.
func (c *checkoutRig) parkedCheckout(a db.Agent, session string) purchases.Result {
	c.t.Helper()
	res := c.checkout(a, session)
	if res.Status != purchases.StatusAwaitingConfirmation || res.PurchaseID == uuid.Nil {
		c.t.Fatalf("result = %+v, want awaiting_confirmation", res)
	}
	return res
}

// concurrentCheckouts calls pay_checkout n times at once for the session, released together.
func (c *checkoutRig) concurrentCheckouts(a db.Agent, session string, n int) []purchases.Result {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	results := make([]purchases.Result, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			<-start
			results[i], errs[i] = c.co.Checkout(ctx, a, purchases.CheckoutInput{ShopURL: c.shop.url(""), SessionID: session})
		})
	}
	close(start)
	wg.Wait()
	if ctx.Err() != nil {
		c.t.Fatal("the burst did not finish within 60 seconds")
	}
	for i, err := range errs {
		if err != nil {
			c.t.Errorf("Checkout %d: %v", i, err)
		}
	}
	return results
}

// P7: with confirm always, neither a replay, twenty calls at once, nor a reconciler pass sends the profile, opens the
// card, asks the payment provider for a token or pays. No token request reaches the provider before a confirm.
func TestCheckout_P7_NeverPaidWithoutConfirmation(t *testing.T) {
	c := newCheckoutRigOn(t, dbtest.NewLimited(t, 4))
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)
	ctx := context.Background()
	nothingSent := func(when string) {
		t.Helper()
		tokens, completes, orders := c.shop.counts()
		if tokens != 0 || completes != 0 || orders != 0 || c.shop.updates() != 0 || c.cards.n.Load() != 0 {
			t.Fatalf("%s: the shop saw %d token requests, %d completes, %d orders, %d profile updates; the card was opened %d times",
				when, tokens, completes, orders, c.shop.updates(), c.cards.n.Load())
		}
		if n := dbtest.Count(t, c.pool, "select count(*) from purchases where agent_id = $1 and (signed_payment is not null or status in ('paying', 'approved'))", a.ID); n != 0 {
			t.Fatalf("%s: %d purchases hold a token or were paid", when, n)
		}
	}

	results := c.concurrentCheckouts(a, session, 20)
	waiting := results[0]
	for i, res := range results {
		if res.Status != purchases.StatusAwaitingConfirmation || res.PurchaseID != waiting.PurchaseID || res.PurchaseID == uuid.Nil {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	nothingSent("after twenty calls for one session")

	// A purchase that was reserved but never parked is expired by the reconciler, never paid.
	unparkedKey := c.key("cs_never_parked", 1)
	unparked, err := c.budget.Reserve(ctx, budget.Request{AgentID: a.ID, DedupeKey: unparkedKey, Rail: "checkout", Source: "card", SellerHost: "localhost", Currency: "USD", AmountMicro: sessionMicros})
	if err != nil || !unparked.Confirm {
		t.Fatalf("Reserve: %+v, %v", unparked, err)
	}
	c.touch(a, unparkedKey)

	rec := purchases.NewReconciler(c.co)
	for _, step := range []time.Duration{time.Minute, 4 * time.Minute, 4 * time.Minute} { // nine minutes: inside the wait
		c.clk.Advance(step)
		c.once(rec)
		nothingSent("after a reconciler pass")
	}
	if p := c.attempt(a, session, 1); p.Status != "awaiting_confirmation" {
		t.Fatalf("the waiting purchase: %+v", p)
	}
	if p := c.purchase(a, unparkedKey); p.Status != "expired" || p.Signed != nil {
		t.Fatalf("an unparked purchase: %+v", p)
	}
	c.resume(waiting.PurchaseID) // nobody confirmed: nothing to resume
	nothingSent("after a Resume of a purchase that was not confirmed")

	if err := c.confirm(waiting.PurchaseID); err != nil {
		t.Fatal(err)
	}
	c.resume(waiting.PurchaseID)
	wantCounts(t, c.shop, 1, 1, 1)
	if got := c.checkout(a, session); got.Status != "approved" || got.PurchaseID != waiting.PurchaseID {
		t.Fatalf("after the confirm: %+v", got)
	}
}

func TestCheckout_B25_ConfirmPays(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)

	first := c.parkedCheckout(a, session)
	if first.Amount != "2.50" || first.Currency != "USD" || first.Source != "card" || first.Reason != "" || first.Retryable ||
		!strings.Contains(first.Message, "confirm") || !strings.Contains(first.Message, "pay_checkout again") || strings.Contains(first.Message, "request ID") {
		t.Fatalf("result = %+v", first)
	}
	cr := c.confirmRow(first.PurchaseID)
	if cr.Status != "awaiting_confirmation" || !cr.NeedsConfirmation || cr.ConfirmedAt != nil || cr.HasSignedPayment || !cr.HasConfirmSet ||
		cr.ConfirmBy == nil || !cr.ConfirmBy.Equal(c.clk.Now().Add(10*time.Minute)) {
		t.Fatalf("row = %+v, now %s", cr, c.clk.Now())
	}
	if c.reservationOf(first.PurchaseID) != "reserved" || c.used(a) != sessionMicros {
		t.Fatalf("reservation %s, counter %d", c.reservationOf(first.PurchaseID), c.used(a))
	}
	if strings.Contains(cr.Raw, session) || strings.Contains(cr.Raw, shopMerchant) {
		t.Errorf("the resume state is in the purchase detail: %s", cr.Raw)
	}
	wantCounts(t, c.shop, 0, 0, 0)
	if again := c.checkout(a, session); !reflect.DeepEqual(again, first) {
		t.Fatalf("replay differs:\n first  %+v\n replay %+v", first, again)
	}
	if c.purchaseCount(a) != 1 || c.shop.updates() != 0 || c.shop.reads() != 1 {
		t.Fatalf("a replay made a purchase (%d) or reached the shop (%d reads, %d updates)", c.purchaseCount(a), c.shop.reads(), c.shop.updates())
	}
	wantTypes(t, c.rig, first.PurchaseID, "purchase.awaiting_confirmation")

	if err := c.confirm(first.PurchaseID); err != nil {
		t.Fatal(err)
	}
	c.resume(first.PurchaseID)
	final := c.checkout(a, session)
	if final.Status != "approved" || final.PurchaseID != first.PurchaseID || final.OrderID != "ord_1" || len(final.PaymentRef) != 15 {
		t.Fatalf("after the confirm: %+v", final)
	}
	wantCounts(t, c.shop, 1, 1, 1)
	if got, want := c.shop.callOrder(), []string{"read", "read", "update", "read", "token", "complete"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the shop saw %v, want %v", got, want)
	}
	if got := c.shop.seenUpdateKeys(); !reflect.DeepEqual(got, []string{first.PurchaseID.String()}) {
		t.Errorf("update keys %v", got)
	}
	if c.reservationOf(first.PurchaseID) != "committed" || c.used(a) != sessionMicros || c.purchaseCount(a) != 1 {
		t.Errorf("reservation %s, counter %d, %d purchases", c.reservationOf(first.PurchaseID), c.used(a), c.purchaseCount(a))
	}
	wantTypes(t, c.rig, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.approved")
	c.resume(first.PurchaseID) // a second start finds nothing to resume
	wantCounts(t, c.shop, 1, 1, 1)
	if cr := c.confirmRow(first.PurchaseID); cr.HasConfirmSet {
		t.Error("the sealed resume state outlived the purchase's wait")
	}
}

func TestCheckout_B25_TwentyCallsWhileWaitingMakeOnePurchase(t *testing.T) {
	c := newCheckoutRigOn(t, dbtest.NewLimited(t, 4))
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)

	first := c.concurrentCheckouts(a, session, 20)
	for i, res := range first {
		if res.Status != purchases.StatusAwaitingConfirmation || res.PurchaseID != first[0].PurchaseID || res.PurchaseID == uuid.Nil {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	for i, res := range c.concurrentCheckouts(a, session, 20) {
		if !reflect.DeepEqual(res, first[0]) {
			t.Fatalf("repeat call %d: %+v, want %+v", i, res, first[0])
		}
	}
	if c.purchaseCount(a) != 1 || c.reservationCount(a) != 1 || c.used(a) != sessionMicros {
		t.Fatalf("%d purchases, %d reservations, counter %d", c.purchaseCount(a), c.reservationCount(a), c.used(a))
	}
	wantTypes(t, c.rig, first[0].PurchaseID, "purchase.awaiting_confirmation")
	wantCounts(t, c.shop, 0, 0, 0)
	if c.shop.updates() != 0 {
		t.Errorf("the shop got %d profile updates", c.shop.updates())
	}
}

// The seller's session changes while the owner decides, in the total, the merchant, the payment handler or the provider,
// or it can no longer be paid: the purchase is declined as seller_terms_changed before the profile is sent, and the card
// is never charged.
func TestCheckout_B25_SessionChangedDeclines(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(s *testShop, session string)
	}{
		{"total", func(s *testShop, session string) { s.sessions[session].total = sessionCents + 50 }},
		{"merchant ID", func(s *testShop, _ string) { s.merchantID = "another-merchant" }},
		{"provider", func(s *testShop, _ string) { s.psp = "another-provider" }},
		{"handler", func(s *testShop, _ string) { s.handlerID = "another_handler" }},
		{"no longer payable", func(s *testShop, session string) { s.sessions[session].status = "canceled" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{confirmAbove: always()})
			session := c.shop.newSession(sessionCents)
			first := c.parkedCheckout(a, session)

			c.shop.set(func(s *testShop) { tc.change(s, session) })
			if err := c.confirm(first.PurchaseID); err != nil {
				t.Fatal(err)
			}
			c.resume(first.PurchaseID)

			p := c.attempt(a, session, 1)
			d := purchases.DeclineOf([]byte(p.Raw))
			if p.Status != "declined" || p.Reason != string(reasons.SellerTermsChanged) || p.ReservationStatus != "released" || d == nil || d.Rule != purchases.RuleSellerTerms {
				t.Fatalf("purchase %+v, decline %+v", p, d)
			}
			wantCounts(t, c.shop, 0, 0, 0)
			if c.shop.updates() != 0 || c.cards.n.Load() != 0 {
				t.Errorf("the shop got %d profile updates; the card was opened %d times", c.shop.updates(), c.cards.n.Load())
			}
			wantTypes(t, c.rig, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
			if tc.name == "total" { // the next call for the session makes a new attempt at the new total
				next := c.parkedCheckout(a, session)
				if next.PurchaseID == first.PurchaseID || next.Amount != "3.00" {
					t.Fatalf("the new attempt: %+v", next)
				}
			}
		})
	}
}

// A shop that cannot be reached, or answers the re-read with an error, is a shop in trouble and not one whose terms
// changed: the purchase ends with the reason the first call would have given. Before the profile is sent when the
// first re-read fails, and after it when the second does.
func TestCheckout_B25_ShopTroubleAtConfirmKeepsItsOwnReason(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fail        func(c *checkoutRig)
		want        reasons.Reason
		wantUpdates int
	}{
		{"refused connection", func(c *checkoutRig) { c.shop.srv.Close() }, reasons.SellerError, 0},
		{"503 before the profile", func(c *checkoutRig) { c.shop.set(func(s *testShop) { s.readStatus, s.readStatusAfter = 503, 1 }) }, reasons.SellerError, 0},
		{"429 before the profile", func(c *checkoutRig) { c.shop.set(func(s *testShop) { s.readStatus, s.readStatusAfter = 429, 1 }) }, reasons.SellerError, 0},
		{"504 before the profile", func(c *checkoutRig) { c.shop.set(func(s *testShop) { s.readStatus, s.readStatusAfter = 504, 1 }) }, reasons.ProcessorUnavailable, 0},
		{"503 after the profile", func(c *checkoutRig) { c.shop.set(func(s *testShop) { s.readStatus, s.readStatusAfter = 503, 2 }) }, reasons.SellerError, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{confirmAbove: always()})
			session := c.shop.newSession(sessionCents)
			first := c.parkedCheckout(a, session)
			tc.fail(c)
			if err := c.confirm(first.PurchaseID); err != nil {
				t.Fatal(err)
			}
			c.resume(first.PurchaseID)

			p := c.attempt(a, session, 1)
			if p.Status != "declined" || p.Reason != string(tc.want) || p.ReservationStatus != "released" || c.used(a) != 0 {
				t.Fatalf("purchase %+v, counter %d, want declined %s", p, c.used(a), tc.want)
			}
			if tokens, completes, _ := c.shop.counts(); tokens != 0 || completes != 0 || c.shop.updates() != tc.wantUpdates || c.cards.n.Load() != 0 {
				t.Errorf("the shop saw %d tokens, %d completes, %d profile updates (want %d); the card was opened %d times", tokens, completes, c.shop.updates(), tc.wantUpdates, c.cards.n.Load())
			}
		})
	}
}

// A provider the operator no longer lists is never sent a card (P5), even one the first call accepted.
func TestCheckout_B25_ProviderUnlistedAtConfirmDeclines(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)
	first := c.parkedCheckout(a, session)
	if err := c.confirm(first.PurchaseID); err != nil {
		t.Fatal(err)
	}
	unlisted := purchases.NewService(c.pool, c.clk, c.budget, c.chain, c.sealer, testKey, purchases.Settings{
		ChainID: chaintest.ChainID, Token: chaintest.Token, HTTPHosts: []string{"localhost"},
		PaymentProviders: map[string]string{"another": c.shop.url("/mock-acquirer")}, Cards: c.cards,
	})
	if err := unlisted.Resume(context.Background(), first.PurchaseID); err != nil {
		t.Fatal(err)
	}
	wantEndedBeforeTheShop(t, c, a, session, reasons.SellerError)
	if c.shop.reads() != 1 {
		t.Errorf("the shop was read %d times, want only the first call's", c.shop.reads())
	}
}

// A park that fails on the database leaves the card purchase reserved for the reconciler, as on the wallet rail.
func TestCheckout_B25_AFailedParkLeavesThePurchaseReservedForTheReconciler(t *testing.T) {
	c := newCheckoutRig(t)
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	refuseParks(t, c.pool)
	session := c.shop.newSession(sessionCents)
	res := c.checkout(a, session)
	if res.Status != purchases.StatusPending || res.Reason != reasons.ProcessorUnavailable || !res.Retryable || res.PurchaseID == uuid.Nil {
		t.Fatalf("result = %+v", res)
	}
	if p := c.attempt(a, session, 1); p.Status != "reserved" || p.ReservationStatus != "reserved" {
		t.Fatalf("purchase %+v", p)
	}
	wantCounts(t, c.shop, 0, 0, 0)
	c.clk.Advance(3 * time.Minute)
	c.once(purchases.NewReconciler(c.co))
	if p := c.attempt(a, session, 1); p.Status != "expired" || p.Reason != string(reasons.PaymentExpired) || p.ReservationStatus != "released" || c.used(a) != 0 {
		t.Fatalf("after the reconciler: %+v, counter %d", p, c.used(a))
	}
}

// The wait ran out and the reconciler declined it: the next call for the session opens one new attempt, however many
// calls come, and that attempt waits for the owner afresh.
func TestCheckout_B25_ExpiredWaitOpensOneNewAttempt(t *testing.T) {
	c := newCheckoutRigOn(t, dbtest.NewLimited(t, 4))
	a := c.cardAgent(agentOpts{confirmAbove: always()})
	session := c.shop.newSession(sessionCents)
	first := c.parkedCheckout(a, session)

	c.clk.Advance(10*time.Minute + time.Second)
	c.once(purchases.NewReconciler(c.co))
	p := c.attempt(a, session, 1)
	if p.Status != "declined" || p.Reason != string(reasons.ConfirmationExpired) || p.ReservationStatus != "released" || c.used(a) != 0 {
		t.Fatalf("the first attempt %+v, counter %d", p, c.used(a))
	}

	results := c.concurrentCheckouts(a, session, 20)
	second := results[0]
	for i, res := range results {
		if res.Status != purchases.StatusAwaitingConfirmation || res.PurchaseID != second.PurchaseID || res.PurchaseID == first.PurchaseID || res.PurchaseID == uuid.Nil {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	if c.attempt(a, session, 2).ID != second.PurchaseID || c.purchaseCount(a) != 2 || c.reservationCount(a) != 2 || c.used(a) != sessionMicros {
		t.Fatalf("%d purchases, %d reservations, counter %d", c.purchaseCount(a), c.reservationCount(a), c.used(a))
	}
	wantTypes(t, c.rig, first.PurchaseID, "purchase.awaiting_confirmation", "purchase.declined")
	wantTypes(t, c.rig, second.PurchaseID, "purchase.awaiting_confirmation")
	wantCounts(t, c.shop, 0, 0, 0)

	if err := c.confirm(second.PurchaseID); err != nil {
		t.Fatal(err)
	}
	c.resume(second.PurchaseID)
	wantCounts(t, c.shop, 1, 1, 1)
}

// The shop's session lives 15 minutes, so a card purchase waits at most 10, whatever the setting: a longer setting is
// capped and a shorter one is kept.
func TestCheckout_B25_WaitIsCappedAtTenMinutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		want time.Duration
	}{
		{"default fifteen minutes", 0, 10 * time.Minute},
		{"a day", 24 * time.Hour, 10 * time.Minute},
		{"two minutes", 2 * time.Minute, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCheckoutRig(t)
			if tc.wait != 0 {
				c.co.ConfirmWait = tc.wait
			}
			a := c.cardAgent(agentOpts{confirmAbove: always()})
			parkedAt := c.clk.Now()
			res := c.parkedCheckout(a, c.shop.newSession(sessionCents))
			if cr := c.confirmRow(res.PurchaseID); cr.ConfirmBy == nil || !cr.ConfirmBy.Equal(parkedAt.Add(tc.want)) {
				t.Fatalf("confirm_by = %v, want %v after parking", cr.ConfirmBy, tc.want)
			}
			if err := c.confirmAt(c.owner, res.PurchaseID, parkedAt.Add(tc.want)); !errors.Is(err, purchases.ErrNotWaiting) {
				t.Fatalf("a confirm when the wait is over: %v", err)
			}
			if err := c.confirmAt(c.owner, res.PurchaseID, parkedAt.Add(tc.want-time.Second)); err != nil {
				t.Fatalf("a confirm a second before: %v", err)
			}
		})
	}
}

// The agent's card link is gone, or its issuer is not offered any more, by the time the owner confirms: the purchase is
// declined as no_funding_source, its reservation is released and nothing reaches the shop or the provider.
func TestCheckout_B25_LinkGoneAtConfirmDeclines(t *testing.T) {
	for _, tc := range []struct {
		name string
		gone func(c *checkoutRig, a db.Agent)
	}{
		{"link closed", func(c *checkoutRig, a db.Agent) {
			if _, err := c.pool.Exec(context.Background(), "update agent_issuer_links set status = 'closed' where agent_id = $1", a.ID); err != nil {
				c.t.Fatal(err)
			}
		}},
		{"issuer switched off", func(c *checkoutRig, _ db.Agent) { c.cards.none = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCheckoutRig(t)
			a := c.cardAgent(agentOpts{confirmAbove: always()})
			session := c.shop.newSession(sessionCents)
			first := c.parkedCheckout(a, session)
			tc.gone(c, a)
			if err := c.confirm(first.PurchaseID); err != nil {
				t.Fatal(err)
			}
			c.resume(first.PurchaseID)
			wantEndedBeforeTheShop(t, c, a, session, reasons.NoFundingSource)
			wantDeclined(t, c.checkout(a, session), reasons.NoFundingSource, false)
		})
	}
}

// The issuer has not caught up with the rules, or the owner's profile lost a field, while the owner decided: the
// purchase ends with the reason a fresh call would have had, and the profile is not sent.
func TestCheckout_B25_IssuerBehindOrProfileGoneAtConfirmDeclines(t *testing.T) {
	t.Run("issuer behind", func(t *testing.T) {
		c := newCheckoutRig(t)
		a := c.cardAgent(agentOpts{confirmAbove: always()})
		session := c.shop.newSession(sessionCents)
		first := c.parkedCheckout(a, session)
		if _, err := c.q.UpdateRules(context.Background(), db.UpdateRulesParams{AgentID: a.ID, PerPurchaseMicro: 6 * unit, DailyMicro: 20 * unit, BlockedCategories: []string{}}); err != nil {
			t.Fatal(err)
		}
		if err := c.confirm(first.PurchaseID); err != nil {
			t.Fatal(err)
		}
		c.resume(first.PurchaseID)
		wantEndedBeforeTheShop(t, c, a, session, reasons.ProcessorUnavailable)
	})
	t.Run("profile incomplete", func(t *testing.T) {
		c := newCheckoutRig(t)
		a := c.cardAgent(agentOpts{confirmAbove: always()})
		session := c.shop.newSession(sessionCents)
		first := c.parkedCheckout(a, session)
		c.clearProfile()
		if err := c.confirm(first.PurchaseID); err != nil {
			t.Fatal(err)
		}
		c.resume(first.PurchaseID)
		wantEndedBeforeTheShop(t, c, a, session, reasons.ProfileIncomplete)
		if d := purchases.DeclineOf([]byte(c.attempt(a, session, 1).Raw)); d == nil || d.Rule != purchases.RuleProfile || !strings.Contains(d.Subject, "name") {
			t.Errorf("decline %+v", d)
		}
	})
}

// wantEndedBeforeTheShop expects the session's first attempt declined for reason with its reservation released, and
// the shop and the payment provider never asked for anything since the purchase parked.
func wantEndedBeforeTheShop(t *testing.T, c *checkoutRig, a db.Agent, session string, reason reasons.Reason) {
	t.Helper()
	p := c.attempt(a, session, 1)
	if p.Status != "declined" || p.Reason != string(reason) || p.ReservationStatus != "released" || c.used(a) != 0 {
		t.Fatalf("purchase %+v, counter %d, want declined %s", p, c.used(a), reason)
	}
	wantCounts(t, c.shop, 0, 0, 0)
	if c.shop.updates() != 0 || c.cards.n.Load() != 0 {
		t.Errorf("the shop got %d profile updates; the card was opened %d times", c.shop.updates(), c.cards.n.Load())
	}
	wantTypes(t, c.rig, p.ID, "purchase.awaiting_confirmation", "purchase.declined")
}
