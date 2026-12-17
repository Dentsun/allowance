//go:build integration

package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/web"
)

// fixedBalance is a chain where every wallet holds the same amount.
type fixedBalance int64

func (f fixedBalance) Balance(context.Context, string) (int64, error) { return int64(f), nil }

var testKey = []byte(strings.Repeat("k", 32))

const fakePassword = "correct horse battery" //nolint:gosec // test value

func newSite(t *testing.T, maxConns int) (http.Handler, func(string) int) {
	t.Helper()
	r := newRig(t, maxConns)
	return r.site, r.count
}

// rig is a site over a real API with the fake issuer wired in, so a test can link a card to an agent.
type rig struct {
	site, api http.Handler
	count     func(string) int
	pool      *pgxpool.Pool
	issuer    *fake.Fake
	links     *links.Service
	started   atomic.Int64 // payments the confirm route started
}

func newRig(t *testing.T, maxConns int) *rig { return newRigWith(t, maxConns, nil) }

// newRigWith is a rig whose gateway has real money on for the given methods, as the pages and the API are told.
func newRigWith(t *testing.T, maxConns int, realMoney []string) *rig {
	t.Helper()
	return newRigGateway(t, maxConns, realMoney, false, true)
}

// newRigGateway is a rig whose gateway is hosted or not, and offers the Drizzle issuer or none, as the gateway's main
// wires them: a hosted gateway has no webhook keystore, so the API answers 503 webhooks_off. Each option changes the
// API's dependencies before the router is built.
func newRigGateway(t *testing.T, maxConns int, realMoney []string, hosted, withIssuer bool, options ...func(*api.Deps)) *rig {
	t.Helper()
	pool := dbtest.NewLimited(t, maxConns)
	tokens, err := owners.NewTokens(testKey, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	replies, err := wallet.NewKeystore(testKey, "idempotency replies")
	if err != nil {
		t.Fatal(err)
	}
	wallets, err := wallet.NewKeystore(testKey, "wallet keys")
	if err != nil {
		t.Fatal(err)
	}
	issuerSecrets, err := wallet.NewKeystore(testKey, "issuer secrets")
	if err != nil {
		t.Fatal(err)
	}
	cardKeys, err := wallet.NewKeystore(testKey, "issuer cards")
	if err != nil {
		t.Fatal(err)
	}
	f := fake.New(clock.System{})
	// Connecting commits its intent on a pool of its own, as the gateway does; on the request pool a burst of
	// duplicates would hold every connection while the first one waits for another.
	intents, err := pgxpool.New(context.Background(), pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(intents.Close)
	l := links.New(pool, intents, clock.System{}, map[string]issuer.Issuer{drizzle.Name: f}, issuerSecrets, cardKeys)
	balances := budget.NewReader(pool, fixedBalance(12_500_000), l)
	taskSvc := tasks.New(clock.System{}, tasks.Limits{Steps: 30, Duration: 300 * time.Second, CostMicro: 500_000})
	var webhooks wallet.Keystore
	if !hosted {
		if webhooks, err = wallet.NewKeystore(testKey, "webhook secrets"); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{}
	deps := api.Deps{
		Webhooks: webhooks,
		Ready:    pool, Pool: pool, Tokens: tokens, FingerprintKey: api.DeriveFingerprintKey(testKey), Replies: replies, Wallets: wallets, Tasks: taskSvc, Balances: balances,
		Issuers: map[string]api.IssuerTarget{drizzle.Name: {Verifier: f, BaseURL: "http://drizzle.test"}}, KnownIssuers: map[string]bool{drizzle.Name: true}, IssuerSecrets: issuerSecrets, Links: l, Clock: clock.System{}, RealMoney: len(realMoney) > 0,
		ResumePayment: func(uuid.UUID) bool { r.started.Add(1); return true },
	}
	for _, o := range options {
		o(&deps)
	}
	router := api.NewRouter(deps)
	count := func(table string) int {
		var n int
		if err := pool.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil { //nolint:gosec // a fixed table name from this test
			t.Fatal(err)
		}
		return n
	}
	pages := web.Deps{API: router, Tokens: tokens, Hosted: hosted, RealMoney: realMoney}
	if withIssuer {
		pages.Issuer, pages.IssuerLabel = "drizzle", "Drizzle"
	}
	r.site, r.api, r.count, r.pool, r.issuer, r.links = web.New(pages), router, count, pool, f, l
	return r
}

func post(h http.Handler, path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func signUp(t *testing.T, h http.Handler, email string) *http.Cookie {
	t.Helper()
	rec := post(h, "/signup", url.Values{"email": {email}, "password": {fakePassword}, "idem": {"signup-" + email}}, nil)
	for _, c := range rec.Result().Cookies() {
		if rec.Code == http.StatusSeeOther && c.Name == "allowance_session" {
			return c
		}
	}
	t.Fatalf("sign-up = %d %s", rec.Code, rec.Body)
	return nil
}

var agentKeyPattern = regexp.MustCompile(`alw_[0-9A-Za-z]{43}`)

func TestWeb_SignUpThenCreateAnAgentShowsItsKeyOnce(t *testing.T) {
	h, count := newSite(t, 4)
	cookie := signUp(t, h, "pages@example.com")
	form := url.Values{"name": {"page agent"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.example"}, "idem": {"page-create-1"}}
	rec := post(h, "/agents", form, cookie)
	key := agentKeyPattern.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || key == "" || !regexp.MustCompile(`0x[0-9a-fA-F]{40}`).MatchString(rec.Body.String()) {
		t.Fatalf("create = %d, want a page with the key and the wallet address: %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest(http.MethodGet, "/agents", nil)
	req.AddCookie(cookie)
	list := httptest.NewRecorder()
	h.ServeHTTP(list, req)
	if !strings.Contains(list.Body.String(), "page agent") || strings.Contains(list.Body.String(), key) || count("agents") != 1 {
		t.Errorf("the list should show the agent and not its key (agents: %d)", count("agents"))
	}

	bad := post(h, "/login", url.Values{"email": {"pages@example.com"}, "password": {"not the password"}}, nil)
	if !strings.Contains(bad.Body.String(), "email or password is wrong") {
		t.Errorf("a wrong password: %d %s", bad.Code, bad.Body)
	}
}

func TestWeb_ASubmittedTwiceFormCreatesOneAgent(t *testing.T) {
	h, count := newSite(t, 4)
	cookie := signUp(t, h, "twice@example.com")
	form := url.Values{"name": {"twice"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"same-form"}}
	first, second := post(h, "/agents", form, cookie), post(h, "/agents", form, cookie)
	if agentKeyPattern.FindString(first.Body.String()) == "" || agentKeyPattern.FindString(first.Body.String()) != agentKeyPattern.FindString(second.Body.String()) || count("agents") != 1 {
		t.Errorf("a repeated form should replay the first create: %d agents", count("agents"))
	}
}

func TestWeb_TwentyConcurrentSubmitsOfOneFormCreateOneAgent(t *testing.T) {
	h, count := newSite(t, 2)
	cookie := signUp(t, h, "burst@example.com")
	form := url.Values{"name": {"burst"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"burst-form"}}
	keys := make([]string, 20)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i] = agentKeyPattern.FindString(post(h, "/agents", form, cookie).Body.String())
		}()
	}
	wg.Wait()
	for i, k := range keys {
		if k == "" || k != keys[0] {
			t.Fatalf("submit %d showed key %q, want every one to show the first agent's key %q", i, k, keys[0])
		}
	}
	if n := count("agents"); n != 1 {
		t.Errorf("%d agents, want 1", n)
	}
}

func profileSubmit(idem string) url.Values {
	return url.Values{
		"idem": {idem}, "name": {"Ada Lovelace"}, "email": {"ada@example.com"}, "line_one": {"1 Test Street"}, "city": {"Springfield"},
		"region": {"OR"}, "postal_code": {"97477"}, "country": {"US"},
	}
}

func TestWeb_ProfileFormSubmittedTwiceSavesOnce(t *testing.T) {
	h, count := newSite(t, 4)
	cookie := signUp(t, h, "profile-twice@example.com")
	before := count("idempotency")
	first, second := post(h, "/profile", profileSubmit("profile-form"), cookie), post(h, "/profile", profileSubmit("profile-form"), cookie)
	for i, rec := range []*httptest.ResponseRecorder{first, second} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Profile saved.") || !strings.Contains(rec.Body.String(), `value="Springfield"`) {
			t.Errorf("submit %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	if n := count("idempotency") - before; n != 1 {
		t.Errorf("%d stored replies, want 1: the second submit should replay the first", n)
	}
	if n := count("owner_profiles"); n != 1 {
		t.Errorf("%d profiles, want 1", n)
	}
}

func TestWeb_TwentyConcurrentProfileSubmitsSaveOnce(t *testing.T) {
	h, count := newSite(t, 2)
	cookie := signUp(t, h, "profile-burst@example.com")
	before := count("idempotency")
	recs := make([]*httptest.ResponseRecorder, 20)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Go(func() { recs[i] = post(h, "/profile", profileSubmit("profile-burst"), cookie) })
	}
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Profile saved.") {
			t.Errorf("submit %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	if n := count("idempotency") - before; n != 1 {
		t.Errorf("%d stored replies, want 1", n)
	}
	if n := count("owner_profiles"); n != 1 {
		t.Errorf("%d profiles, want 1", n)
	}
}

func signupForm(email string) url.Values {
	return url.Values{"email": {email}, "password": {fakePassword}, "idem": {"signup-form-" + email}}
}

func signedIn(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == "allowance_session" && c.Value != "" {
			return rec.Code == http.StatusSeeOther && rec.Header().Get("Location") == "/agents"
		}
	}
	return false
}

func TestWeb_ASignupFormSubmittedTwiceCreatesOneOwnerAndSignsInBothTimes(t *testing.T) {
	h, count := newSite(t, 4)
	form := signupForm("twice-owner@example.com")
	for i, rec := range []*httptest.ResponseRecorder{post(h, "/signup", form, nil), post(h, "/signup", form, nil)} {
		if !signedIn(rec) {
			t.Errorf("submit %d = %d %q, want 303 to /agents with a session cookie: %s", i+1, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
	}
	if n := count("owners"); n != 1 {
		t.Errorf("%d owners, want 1", n)
	}
}

func TestWeb_TwentyConcurrentSignupSubmitsCreateOneOwner(t *testing.T) {
	h, count := newSite(t, 2)
	form := signupForm("burst-owner@example.com")
	recs := make([]*httptest.ResponseRecorder, 20)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Add(1)
		go func() { defer wg.Done(); recs[i] = post(h, "/signup", form, nil) }()
	}
	wg.Wait()
	for i, rec := range recs {
		if !signedIn(rec) {
			t.Errorf("submit %d = %d %q, want 303 to /agents with a session cookie: %s", i+1, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
	}
	if n := count("owners"); n != 1 {
		t.Errorf("%d owners, want 1", n)
	}
}
