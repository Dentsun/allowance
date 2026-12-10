package web

import (
	"net/http"
	"strings"
	"testing"
)

func TestWalletsPage_NeedsASession(t *testing.T) {
	rec := newRig(t).do(http.MethodGet, "/wallets", nil, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("no session: %d %q, want a redirect to /login", rec.Code, rec.Header().Get("Location"))
	}
}

func TestWalletsPage_ReadsWithTheSessionToken(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodGet, "/wallets", nil, g.login(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	renewed := sessionCookie(t, rec)
	if renewed == nil || g.api.bearer != "Bearer "+renewed.Value {
		t.Errorf("the API saw %q, want the owner's own session token as a bearer", g.api.bearer)
	}
	if g.api.query != "include=balances" {
		t.Errorf("the page asked for %q, want the batched read include=balances", g.api.query)
	}
}

func TestWalletsPage_ListsEachAgentsWalletCardAndTheTotal(t *testing.T) {
	_, body := pageWith(t, "/wallets",
		agentRow("1", "full", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"0.00","currency":"USD","last4":"4242"}}`),
		agentRow("2", "no card", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
	)
	for _, want := range []string{
		`hx-boost="false">full</a>`, `hx-boost="false">no card</a>`,
		"10.00 USDC", "2.50 USDC",
		`<span class="mono">0x5FbDB2315678afecb367f032d93F642f64180aa3</span>`,
		"$5.00", `<span class="code">•••• 4242</span>`, "No card",
		`<span class="meta">12.50 USDC held</span>`,
		`href="/wallets" aria-current="page"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the wallets page lacks %s", want)
		}
	}
	if strings.Contains(body, "did not answer") {
		t.Error("every agent answered, so the page names no one that did not")
	}
}

func TestWalletsPage_AnAgentNotReadSaysNotRead(t *testing.T) {
	_, body := pageWith(t, "/wallets",
		agentRow("1", "one", `{"wallet":`+walletOf10+`,"card":{"connected":false}}`),
		agentRow("3", "chain down", ""),
	)
	for _, want := range []string{
		`<span class="meta">Not read</span>`,
		`<span class="meta">10.00 USDC held</span>`, // the agent that was not read adds nothing
		"1 agent did not answer in time, so the total leaves out what could not be read. Reload to try again.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the wallets page lacks %s", want)
		}
	}
}

func TestWalletsPage_ListReadFails_SaysSoAndShowsNoTotal(t *testing.T) {
	g := newRig(t)
	g.api.agentsBad = true
	rec := g.do(http.MethodGet, "/wallets", nil, g.login(t))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, serverTrouble) {
		t.Fatalf("a failed list read should say so: %d %s", rec.Code, body)
	}
	if strings.Contains(body, "USDC held") || strings.Contains(body, "0.00 USDC") {
		t.Error("an unread list shows no total, never a zero")
	}
}

func TestWalletsPage_NoAgents(t *testing.T) {
	_, body := pageWith(t, "/wallets")
	if !strings.Contains(body, "No agents yet.") || strings.Contains(body, "USDC held") {
		t.Errorf("an owner with no agents has no wallets and no total: %s", body)
	}
}
