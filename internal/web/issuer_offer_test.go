package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// offerAPI is the stub behind one handler for the agents list (fakeAPI), one agent (agentAPI) and an issuer named
// acme, whose connection route records what reached it.
type offerAPI struct {
	list  *fakeAPI
	agent *agentAPI
	mu    sync.Mutex
	acme  []string // "METHOD path" of each call to an acme connection route
}

func (o *offerAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v1/agents":
		o.list.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/issuer-connections/"):
		o.mu.Lock()
		o.acme = append(o.acme, r.Method+" "+r.URL.Path)
		o.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	default:
		o.agent.ServeHTTP(w, r)
	}
}

// leftover is what the API reports for an agent whose card link is closing after the issuer was turned off, with
// some of today's spend on the card.
const leftover = `{"wallet":{"address":"0xabc","available":"12.50","reserved":"0.50","currency":"USDC"},"card":{"connected":false,"status":"closing","last4":"4242"},"spent_today":"3.50","today":{"card_micro":2000000,"wallet_micro":1500000,"declined":0}}`

// offerRig is the pages of a gateway that offers issuer (named label), or none when issuer is "". The agent keeps the
// leftover card link, as the API reports it when no issuer is offered.
func offerRig(t *testing.T, issuer, label string) (*offerAPI, *agentRig) {
	t.Helper()
	g := newAgentRig(t)
	g.api.balances = leftover
	row := agentRow("1", "one", `{"wallet":`+walletOf10+`,"card":{"connected":false,"status":"closing","last4":"4242"},"today":{"card_micro":2000000,"wallet_micro":1500000,"declined":0}}`)
	o := &offerAPI{list: &fakeAPI{tokens: g.api.tokens, agents: "[" + row + "]"}, agent: g.api}
	g.h = New(Deps{API: o, Tokens: g.api.tokens, Issuer: issuer, IssuerLabel: label})
	return o, g
}

// B22: with no issuer offered, no owner page shows a card, an issuer or the issuer link, not even a card link left from
// before. The Connections page stays, for the webhook alone (ADR 0105), except on a hosted gateway. The check runs on the
// whole page, attributes and class names included, so a hidden element would be caught too.
func TestPages_B22_WalletOnly(t *testing.T) {
	_, g := offerRig(t, "", "")
	// A task waits for an outside client, so the run panel shows its prompt.
	g.api.tasks = "[" + strings.Replace(runningJSON, `"running"`, `"queued"`, 1) + "]"
	hosted := New(Deps{API: g.api, Tokens: g.api.tokens, Hosted: true})
	for _, c := range []struct {
		h    http.Handler
		path string
		want string
	}{
		{g.h, "/agents", "Testnet only. No real money."},
		{g.h, "/wallets", "Each agent pays from its own USDC wallet. Send USDC"},
		{g.h, "/agents/" + agentID, "Up to $10.00</dd>"},
		{g.h, "/agents/" + agentID, "Call start_task, do the task it returns with pay_x402, then call finish_task with a summary."},
		{g.h, "/connections", "Say where the gateway sends purchase events."},
		{hosted, "/signup", "This is a demo: wallets hold testnet USDC.</p>"},
	} {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		req.AddCookie(g.cookie)
		rec := httptest.NewRecorder()
		c.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s lacks the wallet-only wording %q", c.path, c.want)
		}
		body := strings.ToLower(rec.Body.String())
		for _, word := range []string{"card", "drizzle", "issuer", "checkout", "••••", "4242"} {
			if i := strings.Index(body, word); i >= 0 {
				t.Errorf("%s mentions %q with no issuer offered: ...%s...", c.path, word, body[max(i-60, 0):min(i+60, len(body))])
			}
		}
		for _, link := range []string{`href="/profile"`, `action="/connections"`, `action="/connections/delete"`} {
			if strings.Contains(body, link) {
				t.Errorf("%s links to %s with no issuer offered", c.path, link)
			}
		}
		if c.path != "/signup" && strings.Contains(body, `class="bar"`) && !strings.Contains(body, `class="bar-wallet" x="0"`) {
			t.Errorf("%s draws the wallet bar after a card part that is not shown", c.path)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/connections"}, {http.MethodPost, "/connections/delete"},
		{http.MethodGet, "/profile"}, {http.MethodPost, "/profile"},
		{http.MethodPost, "/agents/" + agentID + "/card/allocate"}, {http.MethodPost, "/agents/" + agentID + "/card/return"},
		{http.MethodPost, "/agents/" + agentID + "/card/connect"},
	} {
		var form url.Values
		if c.method == http.MethodPost {
			form = url.Values{"amount": {"5.00"}}
		}
		rec := g.do(c.method, c.path, form, g.cookie)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 with no issuer offered", c.method, c.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `class="rail"`) {
			t.Errorf("%s %s answers 404 outside the page layout", c.method, c.path)
		}
		if body := rec.Body.String(); !strings.Contains(body, "This page is not available on this gateway.") || strings.Contains(body, "no such agent") {
			t.Errorf("%s %s does not say the page is unavailable: %s", c.method, c.path, body)
		}
		// A visitor with no session gets what every owner page gives: the log-in page, not the owner's menu.
		out := g.do(c.method, c.path, form, nil)
		if out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/login" || strings.Contains(out.Body.String(), `class="rail"`) {
			t.Errorf("%s %s signed out = %d to %q, want a redirect to /login", c.method, c.path, out.Code, out.Header().Get("Location"))
		}
	}
	// A hosted gateway has webhooks off, so with no issuer it has nothing to show on Connections.
	g.h = hosted
	if rec := g.do(http.MethodGet, "/connections", nil, g.cookie); rec.Code != http.StatusNotFound {
		t.Errorf("GET /connections on a hosted wallet-only gateway = %d, want 404", rec.Code)
	}
	if body := g.do(http.MethodGet, "/agents", nil, g.cookie).Body.String(); strings.Contains(body, `href="/connections"`) {
		t.Error("a hosted wallet-only gateway links to a Connections page that answers 404")
	}
}

// B22: the wallet-only run prompt names the shop tools exactly when the panel offers the shop.
func TestAgentPage_B22_WalletOnlyRunPrompt(t *testing.T) {
	for shop, want := range map[string]string{
		"https://shop.example": "Call start_task, do the task it returns using the shop tools and pay_x402, then call finish_task with a summary.",
		"":                     "Call start_task, do the task it returns with pay_x402, then call finish_task with a summary.",
	} {
		_, g := offerRig(t, "", "")
		g.api.tasks = "[" + strings.Replace(runningJSON, `"running"`, `"queued"`, 1) + "]"
		g.h = New(Deps{API: g.api, Tokens: g.api.tokens, BaseURL: "http://127.0.0.1:8081", ShopURL: shop})
		section := mcpClientSection(g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String())
		if !strings.Contains(section, `id="run-prompt">`+want+`<`) {
			t.Errorf("shop %q: the run prompt is not %q: %s", shop, want, section)
		}
	}
}

// A label with no issuer name offers nothing: the routes and the pages agree.
func TestPages_B22_LabelWithoutAnIssuerOffersNothing(t *testing.T) {
	_, g := offerRig(t, "", "Acme")
	// The Connections page is there for the webhook, and it offers neither the label nor the form that links a key pair.
	body := g.do(http.MethodGet, "/connections", nil, g.cookie).Body.String()
	if strings.Contains(body, "Acme") || strings.Contains(body, `action="/connections"`) || strings.Contains(g.do(http.MethodGet, "/agents", nil, g.cookie).Body.String(), `href="/profile"`) {
		t.Error("a label with no issuer offers the issuer link or the profile")
	}
}

// With an issuer offered, its label replaces the word Drizzle everywhere and its name is what the pages call on the API.
func TestPages_IssuerLabel(t *testing.T) {
	o, g := offerRig(t, "acme", "Acme")
	connections := g.do(http.MethodGet, "/connections", nil, g.cookie).Body.String()
	if !strings.Contains(connections, "Link Acme") {
		t.Errorf("the connections page lacks %q: %s", "Link Acme", connections)
	}
	linked := g.do(http.MethodPost, "/connections", url.Values{"client_id": {"c"}, "client_secret": {"s"}}, g.cookie).Body.String()
	if !strings.Contains(linked, "Acme is linked.") {
		t.Errorf("a linked page lacks %q: %s", "Acme is linked.", linked)
	}
	g.do(http.MethodPost, "/connections/delete", url.Values{}, g.cookie)
	if want := []string{"PUT /v1/issuer-connections/acme", "DELETE /v1/issuer-connections/acme"}; strings.Join(o.acme, ",") != strings.Join(want, ",") {
		t.Errorf("the API saw %v, want %v", o.acme, want)
	}
	for _, path := range []string{"/agents", "/wallets", "/agents/" + agentID, "/connections", "/profile"} {
		rec := g.do(http.MethodGet, path, nil, g.cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if strings.Contains(strings.ToLower(rec.Body.String()), "drizzle") {
			t.Errorf("%s says Drizzle although the issuer is Acme", path)
		}
		if !strings.Contains(rec.Body.String(), `href="/connections"`) || !strings.Contains(rec.Body.String(), `href="/profile"`) {
			t.Errorf("%s lacks the Connections or Profile link with an issuer offered", path)
		}
	}
	if agent := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); !strings.Contains(agent, "<span>Acme card</span>") {
		t.Errorf("the agent page lacks the card well titled %q: %s", "Acme card", agent)
	}
}

// B23: with real money on, every page carries a banner that names the methods; the wallet's "Testnet" wording goes only
// with wallet, and the note that card money is simulated stays until card is on. With none on the pages read as before.
// The sign-up and log-in pages, outside a session, carry the banner too.
func TestLayout_B23_RealMoneyBanner(t *testing.T) {
	for _, tc := range []struct {
		name, issuer string
		methods      []string
		banner       string
		testnet      bool   // the agent pages say "Testnet" beside the wallet
		hint         string // the note under the agents page's form, "" for none
	}{
		{name: "wallet, no issuer", methods: []string{"wallet"}, banner: "Real money is on for wallet payments."},
		{name: "wallet, test issuer", issuer: "drizzle", methods: []string{"wallet"}, banner: "Real money is on for wallet payments.", hint: "Card money is simulated. No real cards."},
		{name: "card", issuer: "drizzle", methods: []string{"card"}, banner: "Real money is on for card payments.", testnet: true, hint: "The wallet holds testnet USDC."},
		{name: "wallet and card", issuer: "drizzle", methods: []string{"card", "wallet"}, banner: "Real money is on for wallet and card payments."},
		{name: "none, issuer", issuer: "drizzle", testnet: true, hint: "Testnet only. No real cards or money."},
		{name: "none, no issuer", testnet: true, hint: "Testnet only. No real money."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, g := offerRig(t, tc.issuer, "Drizzle")
			g.h = New(Deps{API: o, Tokens: g.api.tokens, Issuer: tc.issuer, IssuerLabel: "Drizzle", RealMoney: tc.methods})
			for _, p := range []struct {
				path       string
				signedOut  bool
				sayTestnet bool // the page says "Testnet" when the wallet is test money
			}{
				{path: "/agents", sayTestnet: true},
				{path: "/agents/" + agentID, sayTestnet: true},
				{path: "/wallets"},
				{path: "/login", signedOut: true},
				{path: "/signup", signedOut: true},
			} {
				cookie := g.cookie
				if p.signedOut {
					cookie = nil
				}
				rec := g.do(http.MethodGet, p.path, nil, cookie)
				body := rec.Body.String()
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d", p.path, rec.Code)
				}
				if tc.banner == "" && strings.Contains(body, "Real money") {
					t.Errorf("%s: shows a real-money banner with none on", p.path)
				}
				if tc.banner != "" && !strings.Contains(body, tc.banner) {
					t.Errorf("%s: lacks the banner %q", p.path, tc.banner)
				}
				if strings.Contains(body, `class="status-warning" role=`) {
					t.Errorf("%s: the banner is fixed content, not a live region", p.path)
				}
				if got := strings.Contains(body, "Testnet"); got != (tc.testnet && p.sayTestnet) {
					t.Errorf("%s: says Testnet = %v, want %v", p.path, got, tc.testnet && p.sayTestnet)
				}
				if p.path == "/agents" {
					for _, h := range []string{"Card money is simulated. No real cards.", "The wallet holds testnet USDC.", "Testnet only. No real cards or money.", "Testnet only. No real money.", "Testnet only."} {
						if got := strings.Contains(body, `<p class="hint">`+h+`</p>`); got != (h == tc.hint) {
							t.Errorf("%s: hint %q shown = %v, want %v", p.path, h, got, h == tc.hint)
						}
					}
				}
			}
		})
	}
}
