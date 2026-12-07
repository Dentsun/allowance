package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/owners"
)

const (
	password = "correct horse battery" //nolint:gosec // test value
	agentKey = "alw_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"
)

var owner = uuid.MustParse("0190a000-0000-7000-8000-000000000009")

// fakeAPI answers the /v1 routes the pages use and records what reached it.
type fakeAPI struct {
	tokens *owners.Tokens
	mu     sync.Mutex
	keys   []string // Idempotency-Key of each mutating call
	bearer string   // Authorization of the last agents read
	origin string   // RemoteAddr and Host of the last agents read
	linked string   // status of the one connection the fake holds, "" for none
	status string   // status of the one agent the fake holds, "" for active
	paths  []string // method and URI of each call on that agent
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"reason":"` + reason + `","message":"fixed"}`))
	}
	if r.Method != http.MethodGet {
		f.mu.Lock()
		f.keys = append(f.keys, r.Header.Get("Idempotency-Key"))
		f.mu.Unlock()
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/owners":
		if in["email"] == "taken@example.com" {
			fail(http.StatusConflict, "email_taken")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case "POST /v1/sessions":
		if in["password"] != password {
			fail(http.StatusUnauthorized, "invalid_credentials")
			return
		}
		tok, exp, _ := f.tokens.Issue(owner)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_at": exp})
	case "GET /v1/agents":
		f.mu.Lock()
		f.bearer, f.origin = r.Header.Get("Authorization"), r.RemoteAddr+" "+r.Host
		f.mu.Unlock()
		if _, err := f.tokens.Verify(strings.TrimPrefix(f.bearer, "Bearer ")); err != nil {
			fail(http.StatusUnauthorized, "unauthorized")
			return
		}
		_, _ = w.Write([]byte(`[{"id":"0190a000-0000-7000-8000-000000000001","name":"<script>alert(1)</script>","status":"active","wallet_address":"0xabc","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":["seller"],"blocked_categories":[],"version":1},"created_at":"2026-12-05T00:00:00Z"}]`))
	case "POST /v1/agents":
		if in["name"] == "" {
			fail(http.StatusBadRequest, "invalid_request")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"0190a000-0000-7000-8000-000000000002","name":"new one","status":"active","wallet_address":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8","key":"` + agentKey + `","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":[],"blocked_categories":[],"version":1},"created_at":"2026-12-05T00:00:00Z"}`))
	case "GET /v1/issuer-connections":
		if _, err := f.tokens.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
			fail(http.StatusUnauthorized, "unauthorized")
			return
		}
		f.mu.Lock()
		status := f.linked
		f.mu.Unlock()
		if status == "" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"issuer":"drizzle","base_url":"http://drizzle.test","client_id":"client-<b>1","account_id":"acct-1","status":"` + status + `","checked_at":null,"created_at":"2026-12-05T00:00:00Z"}]`))
	case "PUT /v1/issuer-connections/drizzle":
		switch in["client_secret"] {
		case "wrong-secret":
			fail(http.StatusUnprocessableEntity, "connection_rejected")
		case "scopeless-secret":
			fail(http.StatusUnprocessableEntity, "missing_scope")
		case "outage-secret":
			fail(http.StatusBadGateway, "issuer_unavailable")
		case "reused-key-secret":
			fail(http.StatusConflict, "idempotency_conflict")
		case "":
			fail(http.StatusBadRequest, "invalid_request")
		default:
			f.mu.Lock()
			f.linked = "active"
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		}
	case "DELETE /v1/issuer-connections/drizzle":
		if r.Header.Get("Idempotency-Key") == "reused-key" {
			fail(http.StatusConflict, "idempotency_conflict")
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.linked == "" {
			fail(http.StatusNotFound, "not_found")
			return
		}
		f.linked = ""
		_, _ = w.Write([]byte(`{}`))
	default:
		f.agentRoute(w, r, in, fail)
	}
}

const agentID = "0190a000-0000-7000-8000-000000000001"

// agentRoute answers the one agent the fake holds, at /v1/agents/{agentID} and below it.
func (f *fakeAPI) agentRoute(w http.ResponseWriter, r *http.Request, in map[string]any, fail func(int, string)) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/agents/"+agentID)
	if !ok {
		fail(http.StatusNotFound, "not_found")
		return
	}
	if _, err := f.tokens.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
		fail(http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.Header.Get("Idempotency-Key") == "reused-key" {
		fail(http.StatusConflict, "idempotency_conflict")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
	switch r.Method + " " + rest {
	case "PATCH ":
		f.status = "active"
		if in["frozen"] == true {
			f.status = "frozen"
		}
	case "DELETE ":
		f.status = "closed"
	case "POST /key":
		_, _ = w.Write([]byte(`{"id":"` + agentID + `","name":"detail <i>agent</i>","status":"active","wallet_address":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8","key":"` + agentKey + `","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":[],"blocked_categories":[],"version":1},"created_at":"2026-12-05T00:00:00Z"}`))
		return
	case "GET /purchases":
		_, _ = w.Write([]byte(`[{"id":"0190a000-0000-7000-8000-0000000000a1","agent_id":"` + agentID + `","seller_host":"shop3.local","rail":"checkout","source":"checkout","amount":"180.00","currency":"USD","status":"declined","reason":"over_limit","rule":"per_purchase_cap","subject":"","payment_ref":"","values":{},"detail":{},"created_at":"2026-12-05T10:00:00Z","updated_at":"2026-12-05T10:00:00Z"},` +
			`{"id":"0190a000-0000-7000-8000-0000000000a2","agent_id":"` + agentID + `","seller_host":"nft.example","rail":"x402","source":"x402","amount":"1.50","currency":"USDC","status":"approved","reason":"","rule":"","subject":"","payment_ref":"0xabc","values":{},"detail":{},"created_at":"2026-12-05T11:00:00Z","updated_at":"2026-12-05T11:00:00Z"}]`))
		return
	case "GET ":
	default:
		fail(http.StatusNotFound, "not_found")
		return
	}
	status := f.status
	if status == "" {
		status = "active"
	}
	_, _ = w.Write([]byte(`{"id":"` + agentID + `","name":"detail <i>agent</i>","status":"` + status + `","wallet_address":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":["seller.example"],"blocked_categories":["gambling"],"version":1},"created_at":"2026-12-05T00:00:00Z"}`))
}

type rig struct {
	h    http.Handler
	api  *fakeAPI
	clk  *clock.Fake
	toks *owners.Tokens
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	tokens, err := owners.NewTokens([]byte(strings.Repeat("k", 32)), clk)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeAPI{tokens: tokens}
	return &rig{h: New(Deps{API: f, Tokens: tokens}), api: f, clk: clk, toks: tokens}
}

func (g *rig) do(method, path string, form url.Values, cookie *http.Cookie, hdr ...string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	return rec
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	return nil
}

func (g *rig) login(t *testing.T) *http.Cookie {
	t.Helper()
	rec := g.do(http.MethodPost, "/login", url.Values{"email": {"o@example.com"}, "password": {password}}, nil)
	c := sessionCookie(t, rec)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/agents" || c == nil {
		t.Fatalf("login = %d %q, cookie %v", rec.Code, rec.Header().Get("Location"), c)
	}
	return c
}

func TestAgents_NeedsASession(t *testing.T) {
	g := newRig(t)
	expired, _, _ := g.toks.Issue(owner)
	g.clk.Advance(owners.TokenLifetime + time.Second)
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
	}{
		{"no cookie", nil},
		{"a made-up one", &http.Cookie{Name: cookieName, Value: "not-a-token"}}, //nolint:gosec // a request cookie in a test
		{"an expired one", &http.Cookie{Name: cookieName, Value: expired}},      //nolint:gosec // a request cookie in a test
	} {
		rec := g.do(http.MethodGet, "/agents", nil, tc.cookie)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s: %d %q, want a redirect to /login", tc.name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := g.do(http.MethodGet, "/", nil, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/agents" {
		t.Errorf("/ = %d %q, want a redirect to /agents", rec.Code, rec.Header().Get("Location"))
	}
}

func TestLogin_SetsAHardenedCookieOrShowsAnError(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != int(owners.TokenLifetime.Seconds()) || c.Secure {
		t.Errorf("cookie %+v: want HttpOnly, SameSite=Strict, path /, a 15-minute life, and not Secure over plain http", c)
	}
	if _, err := g.toks.Verify(c.Value); err != nil {
		t.Errorf("the cookie holds the gateway's own token: %v", err)
	}
	rec := g.do(http.MethodPost, "/login", url.Values{"email": {"o@example.com"}, "password": {"wrong password"}}, nil)
	if rec.Code != http.StatusOK || sessionCookie(t, rec) != nil || !strings.Contains(rec.Body.String(), "email or password is wrong") {
		t.Errorf("wrong password: %d, cookie %v, body %s", rec.Code, sessionCookie(t, rec), rec.Body)
	}
	if strings.Contains(rec.Body.String(), "wrong password") {
		t.Error("the password came back in the page")
	}
	tls := httptest.NewRequest(http.MethodPost, "https://example.com/login", strings.NewReader(url.Values{"email": {"o@example.com"}, "password": {password}}.Encode()))
	tls.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	g.h.ServeHTTP(rec, tls)
	if c := sessionCookie(t, rec); c == nil || !c.Secure {
		t.Errorf("over TLS the cookie must be Secure: %v", c)
	}
}

func TestSignup_CreatesTheOwnerAndSignsIn(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodPost, "/signup", url.Values{"email": {"new@example.com"}, "password": {password}, "idem": {"form-key-1"}}, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/agents" || sessionCookie(t, rec) == nil {
		t.Fatalf("signup = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(g.api.keys) < 1 || g.api.keys[0] != "form-key-1" {
		t.Errorf("idempotency keys %v: sign-up should carry the form's key", g.api.keys)
	}
	rec = g.do(http.MethodPost, "/signup", url.Values{"email": {"taken@example.com"}, "password": {password}, "idem": {"form-key-2"}}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "already registered") || sessionCookie(t, rec) != nil {
		t.Errorf("taken email: %d %s", rec.Code, rec.Body)
	}
}

func TestAgents_ListEscapesNamesCarriesTheTokenAndRenewsTheCookie(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.clk.Advance(10 * time.Minute)
	rec := g.do(http.MethodGet, "/agents", nil, c)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "<script>alert") || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("%d: the agent's name must come out escaped: %s", rec.Code, body)
	}
	renewed := sessionCookie(t, rec)
	if renewed == nil || renewed.Value == c.Value {
		t.Fatalf("an active owner's cookie should be renewed with a newer token: %v", renewed)
	}
	if g.api.bearer != "Bearer "+renewed.Value {
		t.Errorf("the API saw %q, want the renewed token as a bearer", g.api.bearer)
	}
	g.clk.Advance(10 * time.Minute) // the first token is past its 15 minutes, the renewed one is not
	if rec := g.do(http.MethodGet, "/agents", nil, renewed); rec.Code != http.StatusOK {
		t.Errorf("the renewed cookie: %d", rec.Code)
	}
	for _, h := range []string{"Cache-Control", "Content-Security-Policy", "X-Content-Type-Options"} {
		if rec.Header().Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("headers: %v", rec.Header())
	}
}

func TestCreateAgent_ShowsTheKeyOnceAndATwiceSubmittedFormUsesOneKey(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	form := url.Values{"name": {"new one"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller, other.example\nthird.example"}, "idem": {"create-key"}}
	rec := g.do(http.MethodPost, "/agents", form, c)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), agentKey) || !strings.Contains(rec.Body.String(), "0x70997970C51812dc3A010C7d01b50e0d17dc79C8") {
		t.Fatalf("create = %d: the page should show the key and the address\n%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `hx-history="false"`) || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Error("the page with the key must stay out of the history cache and every cache")
	}
	if got := g.api.keys[len(g.api.keys)-1]; got != "create-key" {
		t.Errorf("the API got Idempotency-Key %q, want the form's hidden key", got)
	}
	again := g.do(http.MethodGet, "/agents", nil, c)
	if strings.Contains(again.Body.String(), agentKey) {
		t.Error("the key is on the page again after a plain read")
	}
	if !strings.Contains(again.Body.String(), `value="`) || strings.Contains(again.Body.String(), `value="create-key"`) {
		t.Error("a fresh form must carry a fresh key, or a second agent would replay the first")
	}
}

func TestCreateAgent_AnErrorKeepsTheFormAndShowsNoKey(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	rec := g.do(http.MethodPost, "/agents", url.Values{"name": {""}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"k"}}, c)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "was not created") || strings.Contains(rec.Body.String(), agentKey) {
		t.Errorf("%d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `value="1.50"`) {
		t.Error("the amounts the owner typed should still be in the form")
	}
}

func TestPosts_RefuseACrossSiteOrigin(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	before := len(g.api.keys)
	for path, form := range map[string]url.Values{
		"/agents":                        {"name": {"x"}, "per_purchase": {"1"}, "daily": {"1"}},
		"/connections":                   {"client_id": {"c"}, "client_secret": {"s"}},
		"/connections/delete":            {"idem": {"k"}},
		"/logout":                        nil,
		"/login":                         {"email": {"o@example.com"}, "password": {password}},
		"/agents/" + agentID + "/freeze": {"frozen": {"true"}, "idem": {"k"}},
		"/agents/" + agentID + "/key":    {"idem": {"k"}},
		"/agents/" + agentID + "/close":  {"idem": {"k"}},
	} {
		rec := g.do(http.MethodPost, path, form, c, "Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site")
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from another site = %d, want 403", path, rec.Code)
		}
	}
	if len(g.api.keys) != before {
		t.Error("a refused request reached the API")
	}
}

func TestLogout_ClearsTheCookie(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodPost, "/logout", nil, g.login(t))
	c := sessionCookie(t, rec)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || c == nil || c.MaxAge >= 0 {
		t.Errorf("logout = %d, cookie %+v", rec.Code, c)
	}
}

func TestStaticAndFallthrough(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodGet, "/static/htmx.min.js", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || rec.Body.Len() < 10_000 {
		t.Errorf("htmx: %d %q %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if rec := g.do(http.MethodGet, "/v1/agents", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("/v1 should reach the API (the fake answers 401 without a token): %d", rec.Code)
	}
}

func TestAgents_ASessionKeptAliveStillEndsAtTheCap(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for elapsed := time.Duration(0); elapsed+10*time.Minute < owners.MaxSession; elapsed += 10 * time.Minute {
		g.clk.Advance(10 * time.Minute)
		rec := g.do(http.MethodGet, "/agents", nil, c)
		if c = sessionCookie(t, rec); rec.Code != http.StatusOK || c == nil {
			t.Fatalf("after %s: %d, cookie %v", elapsed+10*time.Minute, rec.Code, c)
		}
	}
	g.clk.Advance(owners.MaxSession - g.clk.Now().Sub(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)))
	if rec := g.do(http.MethodGet, "/agents", nil, c); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("at the cap: %d %q, want a redirect to /login", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAgents_TheAPISeesTheBrowsersAddressAndHost(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	req := httptest.NewRequest(http.MethodGet, "/agents", nil)
	req.RemoteAddr, req.Host = "203.0.113.7:5555", "gateway.test"
	req.AddCookie(c)
	g.h.ServeHTTP(httptest.NewRecorder(), req)
	if g.api.origin != "203.0.113.7:5555 gateway.test" {
		t.Errorf("the API saw %q", g.api.origin)
	}
}

func TestConnections_NeedAnOwnerSession(t *testing.T) {
	g := newRig(t)
	for method, path := range map[string]string{http.MethodGet: "/connections", http.MethodPost: "/connections"} {
		rec := g.do(method, path, url.Values{"client_id": {"c"}, "client_secret": {"s"}}, nil)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s %s: %d %q, want a redirect to /login", method, path, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := g.do(http.MethodPost, "/connections/delete", url.Values{}, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("delete without a session: %d", rec.Code)
	}
}

func TestConnections_LinkShowsTheRowAndNeverTheSecret(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	rec := g.do(http.MethodGet, "/connections", nil, c)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No issuer is linked yet") || !strings.Contains(rec.Body.String(), `type="password" name="client_secret"`) {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	rec = g.do(http.MethodPost, "/connections", url.Values{"client_id": {"client-<b>1"}, "client_secret": {"good-secret"}, "idem": {"link-key"}}, c)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Drizzle is linked.") || !strings.Contains(body, "acct-1") {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	if strings.Contains(body, "client-<b>1") || !strings.Contains(body, "client-&lt;b&gt;1") {
		t.Error("the client ID must come out escaped")
	}
	if strings.Contains(body, "good-secret") {
		t.Error("the secret came back in the page")
	}
	if got := g.api.keys[len(g.api.keys)-1]; got != "link-key" {
		t.Errorf("the API got Idempotency-Key %q, want the form's hidden key", got)
	}
}

// P4: a refused link keeps the client ID the owner typed and asks for the secret again.
func TestConnections_RefusedLinkKeepsTheClientIDNotTheSecret(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for secret, want := range map[string]string{
		"wrong-secret":     "did not accept",
		"scopeless-secret": "agents scope",
		"outage-secret":    "could not be reached",
	} {
		rec := g.do(http.MethodPost, "/connections", url.Values{"client_id": {"client-9"}, "client_secret": {secret}, "idem": {"k"}}, c)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: %d, want %q in the page: %s", secret, rec.Code, want, body)
		}
		if strings.Contains(body, secret) {
			t.Errorf("%s came back in the page", secret)
		}
		if !strings.Contains(body, `value="client-9"`) {
			t.Errorf("%s: the client ID should still be in the form", secret)
		}
		if strings.Contains(body, "Drizzle is linked.") {
			t.Errorf("%s: a refused link was announced as linked", secret)
		}
	}
	if rec := g.do(http.MethodPost, "/connections", url.Values{"client_id": {"c"}, "client_secret": {""}}, c); !strings.Contains(rec.Body.String(), "exactly as Drizzle showed") {
		t.Errorf("an empty secret: %s", rec.Body)
	}
}

func TestConnections_BrokenIsSaidPlainlyAndDisconnectWorks(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.api.linked = "broken"
	rec := g.do(http.MethodGet, "/connections", nil, c)
	if !strings.Contains(rec.Body.String(), "card payments are declined") {
		t.Errorf("a broken connection should say what it costs: %s", rec.Body)
	}
	rec = g.do(http.MethodPost, "/connections/delete", url.Values{"idem": {"del-key"}}, c)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Disconnected.") || !strings.Contains(rec.Body.String(), "No issuer is linked yet") {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	if got := g.api.keys[len(g.api.keys)-1]; got != "del-key" {
		t.Errorf("the API got Idempotency-Key %q, want the form's hidden key", got)
	}
	rec = g.do(http.MethodPost, "/connections/delete", url.Values{}, c)
	if !strings.Contains(rec.Body.String(), "was not found") {
		t.Errorf("a second disconnect: %s", rec.Body)
	}
}

// B10: a key the API has already seen on another request is told to the owner as a stale form, not as a wrong secret
// or a missing connection.
func TestConnections_ReusedKeyAsksForAReload(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.api.linked = "active"
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"link":   g.do(http.MethodPost, "/connections", url.Values{"client_id": {"c"}, "client_secret": {"reused-key-secret"}, "idem": {"k"}}, c),
		"unlink": g.do(http.MethodPost, "/connections/delete", url.Values{"idem": {"reused-key"}}, c),
	} {
		if !strings.Contains(rec.Body.String(), "already submitted") {
			t.Errorf("%s: %s", name, rec.Body)
		}
	}
}

func TestAgent_ShowsRulesWalletAndPurchasesEscaped(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.login(t))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	for _, want := range []string{"detail &lt;i&gt;agent&lt;/i&gt;", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", "Only seller.example", "gambling",
		"At shop3.local", "Per purchase cap", "$180.00", "Declined", "USDC wallet", "1.50 USDC", "Freeze", "Rotate key", "Close agent"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page is missing %q", want)
		}
	}
	if !strings.Contains(body, `class="chip"><svg`) {
		t.Error("the panel headers should carry their icon chips")
	}
	if strings.Contains(body, "<i>agent") || strings.Contains(body, agentKey) {
		t.Error("the name must come out escaped and the key must not be on the page")
	}
	if got := g.api.paths[len(g.api.paths)-1]; got != "GET /v1/agents/"+agentID+"/purchases?limit=20" {
		t.Errorf("the purchases were read with %q", got)
	}
}

func TestAgent_AnUnknownOrMalformedIDIsNotFoundAndNeverReachesTheAPI(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for _, id := range []string{"0190a000-0000-7000-8000-0000000000ff", "not-an-id", "..%2Fowners%2Fme", "x%3Flimit=1"} {
		rec := g.do(http.MethodGet, "/agents/"+id, nil, c)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "was not found") {
			t.Errorf("%s: %d %s", id, rec.Code, rec.Body)
		}
	}
	if len(g.api.paths) != 0 {
		t.Errorf("only the known agent reaches the fake's agent routes, got %v", g.api.paths)
	}
}

func TestAgent_PagesAndActionsNeedASession(t *testing.T) {
	g := newRig(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/agents/" + agentID},
		{http.MethodPost, "/agents/" + agentID + "/freeze"},
		{http.MethodPost, "/agents/" + agentID + "/key"},
		{http.MethodPost, "/agents/" + agentID + "/close"},
	} {
		rec := g.do(tc.method, tc.path, url.Values{"idem": {"k"}}, nil)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s %s: %d %q, want a redirect to /login", tc.method, tc.path, rec.Code, rec.Header().Get("Location"))
		}
	}
	if len(g.api.keys) != 0 {
		t.Error("a request without a session reached the API")
	}
}

func TestAgent_FreezeUnfreezeAndCloseSendTheFormsKey(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for _, step := range []struct {
		path string
		form url.Values
		want []string
	}{
		{"/freeze", url.Values{"frozen": {"true"}, "idem": {"freeze-key"}}, []string{"Frozen.", "Unfreeze", `class="status-warning">Frozen`}},
		{"/freeze", url.Values{"frozen": {"false"}, "idem": {"unfreeze-key"}}, []string{"Unfrozen.", ">Freeze<"}},
		{"/close", url.Values{"idem": {"close-key"}}, []string{"Closed.", `class="status-warning">Closed`}},
	} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+step.path, step.form, c)
		for _, want := range step.want {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s %v: %d, want %q in the page", step.path, step.form, rec.Code, want)
			}
		}
		if got := g.api.keys[len(g.api.keys)-1]; got != step.form.Get("idem") {
			t.Errorf("%s: the API got Idempotency-Key %q, want the form's hidden key", step.path, got)
		}
	}
	if rec := g.do(http.MethodGet, "/agents/"+agentID, nil, c); strings.Contains(rec.Body.String(), "Rotate key") {
		t.Error("a closed agent should offer no actions")
	}
}

func TestAgent_RotateShowsTheNewKeyOnceAndATwiceSubmittedFormUsesOneKey(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	form := url.Values{"idem": {"rotate-key"}}
	for i := range 2 {
		rec := g.do(http.MethodPost, "/agents/"+agentID+"/key", form, c)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), agentKey) || !strings.Contains(rec.Body.String(), `hx-history="false"`) {
			t.Fatalf("rotate %d = %d: the page should show the new key once\n%s", i+1, rec.Code, rec.Body)
		}
		if got := g.api.keys[len(g.api.keys)-1]; got != "rotate-key" {
			t.Errorf("rotate %d: the API got Idempotency-Key %q, want the form's hidden key", i+1, got)
		}
	}
	if rec := g.do(http.MethodGet, "/agents/"+agentID, nil, c); strings.Contains(rec.Body.String(), agentKey) {
		t.Error("the key is on the agent page after a plain read")
	}
}

func TestAgent_AReusedKeyAsksForAReload(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for _, path := range []string{"/freeze", "/key", "/close"} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+path, url.Values{"idem": {"reused-key"}, "frozen": {"true"}}, c)
		if !strings.Contains(rec.Body.String(), "already submitted") {
			t.Errorf("%s: %s", path, rec.Body)
		}
	}
}

func TestCreateAgent_ContinueIsGatedOnTheSavedKeyBox(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodPost, "/agents", url.Values{"name": {"new one"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"k"}}, g.login(t))
	if !strings.Contains(rec.Body.String(), `<input type="checkbox" required>`) || !strings.Contains(rec.Body.String(), `action="/agents/0190a000-0000-7000-8000-000000000002"`) {
		t.Errorf("Continue should submit to the new agent only after the box is ticked: %s", rec.Body)
	}
}
