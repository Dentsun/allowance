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
	"testing"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/web"
)

var testKey = []byte(strings.Repeat("k", 32))

const fakePassword = "correct horse battery" //nolint:gosec // test value

func newSite(t *testing.T, maxConns int) (http.Handler, func(string) int) {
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
	router := api.NewRouter(api.Deps{Ready: pool, Pool: pool, Tokens: tokens, FingerprintKey: api.DeriveFingerprintKey(testKey), Replies: replies, Wallets: wallets})
	count := func(table string) int {
		var n int
		if err := pool.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil { //nolint:gosec // a fixed table name from this test
			t.Fatal(err)
		}
		return n
	}
	return web.New(web.Deps{API: router, Tokens: tokens}), count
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

var agentIDPattern = regexp.MustCompile(`action="/agents/([0-9a-f-]{36})"`)

// newAgent creates an agent through the page and returns its ID and first key.
func newAgent(t *testing.T, h http.Handler, cookie *http.Cookie, name string) (id, key string) {
	t.Helper()
	rec := post(h, "/agents", url.Values{"name": {name}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"create-" + name}}, cookie)
	m := agentIDPattern.FindStringSubmatch(rec.Body.String())
	key = agentKeyPattern.FindString(rec.Body.String())
	if m == nil || key == "" {
		t.Fatalf("create = %d, want the agent ID and key: %s", rec.Code, rec.Body)
	}
	return m[1], key
}

func TestWeb_ARotateFormSubmittedTwiceShowsOneNewKey(t *testing.T) {
	h, _ := newSite(t, 4)
	cookie := signUp(t, h, "rotate-twice@example.com")
	id, first := newAgent(t, h, cookie, "rotated")
	form := url.Values{"idem": {"same-rotate"}}
	a, b := post(h, "/agents/"+id+"/key", form, cookie), post(h, "/agents/"+id+"/key", form, cookie)
	ka, kb := agentKeyPattern.FindString(a.Body.String()), agentKeyPattern.FindString(b.Body.String())
	if ka == "" || ka == first || ka != kb {
		t.Errorf("a repeated rotate should replay the first: first %q, then %q and %q", first, ka, kb)
	}
}

func TestWeb_TwentyConcurrentRotateSubmitsShowOneNewKey(t *testing.T) {
	h, _ := newSite(t, 2)
	cookie := signUp(t, h, "rotate-burst@example.com")
	id, first := newAgent(t, h, cookie, "burst-rotated")
	form := url.Values{"idem": {"burst-rotate"}}
	keys := make([]string, 20)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i] = agentKeyPattern.FindString(post(h, "/agents/"+id+"/key", form, cookie).Body.String())
		}()
	}
	wg.Wait()
	for i, k := range keys {
		if k == "" || k == first || k != keys[0] {
			t.Fatalf("submit %d showed key %q, want every one to show the same new key %q", i, k, keys[0])
		}
	}
}

func TestWeb_FreezeAndCloseFormsSubmittedTwiceChangeTheAgentOnce(t *testing.T) {
	h, _ := newSite(t, 4)
	cookie := signUp(t, h, "freeze-twice@example.com")
	id, _ := newAgent(t, h, cookie, "frozen")
	freeze := url.Values{"idem": {"same-freeze"}, "frozen": {"true"}}
	for i, rec := range []*httptest.ResponseRecorder{post(h, "/agents/"+id+"/freeze", freeze, cookie), post(h, "/agents/"+id+"/freeze", freeze, cookie)} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Frozen.") || !strings.Contains(rec.Body.String(), "Unfreeze") {
			t.Errorf("freeze %d = %d: %s", i+1, rec.Code, rec.Body)
		}
	}
	closeForm := url.Values{"idem": {"same-close"}}
	for i, rec := range []*httptest.ResponseRecorder{post(h, "/agents/"+id+"/close", closeForm, cookie), post(h, "/agents/"+id+"/close", closeForm, cookie)} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Closed.") || strings.Contains(rec.Body.String(), "Rotate key") {
			t.Errorf("close %d = %d: %s", i+1, rec.Code, rec.Body)
		}
	}
}

func TestWeb_TwentyConcurrentFreezeAndCloseSubmitsEachApplyOnce(t *testing.T) {
	for _, tc := range []struct {
		action string
		form   url.Values
		want   string
	}{
		{"freeze", url.Values{"idem": {"burst-freeze"}, "frozen": {"true"}}, "Frozen."},
		{"close", url.Values{"idem": {"burst-close"}}, "Closed."},
	} {
		t.Run(tc.action, func(t *testing.T) {
			h, _ := newSite(t, 2)
			cookie := signUp(t, h, "burst-"+tc.action+"@example.com")
			id, _ := newAgent(t, h, cookie, "burst-"+tc.action)
			recs := make([]*httptest.ResponseRecorder, 20)
			var wg sync.WaitGroup
			for i := range recs {
				wg.Add(1)
				go func() { defer wg.Done(); recs[i] = post(h, "/agents/"+id+"/"+tc.action, tc.form, cookie) }()
			}
			wg.Wait()
			for i, rec := range recs {
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, tc.want) || strings.Contains(body, "already submitted") || strings.Contains(body, "went wrong") {
					t.Fatalf("submit %d = %d, want %q: %s", i, rec.Code, tc.want, body)
				}
			}
		})
	}
}
