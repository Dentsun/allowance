package web

import (
	"fmt"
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

// B22: with no issuer offered, no owner page shows a card, a connection or the issuer, not even a card link left from
// before. The check runs on the whole page, attributes and class names included, so a hidden element would be caught too.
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
		for _, link := range []string{`href="/connections"`, `href="/profile"`} {
			if strings.Contains(body, link) {
				t.Errorf("%s links to %s with no issuer offered", c.path, link)
			}
		}
		if c.path != "/signup" && strings.Contains(body, `class="bar"`) && !strings.Contains(body, `class="bar-wallet" x="0"`) {
			t.Errorf("%s draws the wallet bar after a card part that is not shown", c.path)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/connections"}, {http.MethodPost, "/connections"}, {http.MethodPost, "/connections/delete"},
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
	}
}

// A label with no issuer name offers nothing: the routes and the pages agree.
func TestPages_B22_LabelWithoutAnIssuerOffersNothing(t *testing.T) {
	_, g := offerRig(t, "", "Acme")
	if body := g.do(http.MethodGet, "/agents", nil, g.cookie).Body.String(); strings.Contains(body, `href="/connections"`) {
		t.Error("the nav links to a connections page that answers 404")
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

// B23: with real money on, every owner page carries a "Real money" banner and none says "Testnet"; with it off the
// pages read as before. The sign-up and log-in pages, outside a session, carry the banner too.
func TestLayout_B23_RealMoneyBanner(t *testing.T) {
	for _, issuer := range []string{"drizzle", ""} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("issuer %q real money %v", issuer, live), func(t *testing.T) {
				o, g := offerRig(t, issuer, "Drizzle")
				g.h = New(Deps{API: o, Tokens: g.api.tokens, Issuer: issuer, IssuerLabel: "Drizzle", RealMoney: live})
				for _, p := range []struct {
					path       string
					signedOut  bool
					sayTestnet bool // the page says "Testnet" when real money is off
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
					if got := strings.Contains(body, "Real money"); got != live {
						t.Errorf("%s: banner shown = %v, want %v", p.path, got, live)
					}
					if got := strings.Contains(body, "Testnet"); got != (!live && p.sayTestnet) {
						t.Errorf("%s: says Testnet = %v, want %v", p.path, got, !live && p.sayTestnet)
					}
				}
			})
		}
	}
}
