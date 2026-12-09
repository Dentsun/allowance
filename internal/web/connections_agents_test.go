package web

import (
	"net/http"
	"strings"
	"testing"
)

const cardOnBalances = `{"wallet":` + walletOf10 + `,"card":{"connected":true,"status":"active","available":"5.00","held":"0.00","currency":"USD"}}`

func connectionsWith(t *testing.T, list ...string) (*rig, string) {
	t.Helper()
	g := newRig(t)
	g.api.linked = "active"
	g.api.agents = "[" + strings.Join(list, ",") + "]"
	rec := g.do(http.MethodGet, "/connections", nil, g.login(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("connections page: %d %s", rec.Code, rec.Body)
	}
	return g, rec.Body.String()
}

// An agent holds the link while its card is active or closing; one with no card, or a closed one, does not. An
// agent that did not answer is not guessed at: the page says it may be missing from the list.
func TestConnections_AgentsUsingTheLinkAreCountedAndNamed(t *testing.T) {
	g, body := connectionsWith(t,
		agentRow("1", "Alice", cardOnBalances),
		agentRow("2", "Bob", `{"wallet":`+walletOf2+`,"card":{"connected":false,"status":"closing","currency":"USD"}}`),
		agentRow("3", "Carol", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
		agentRow("4", "Dave", `{"wallet":`+walletOf2+`,"card":{"connected":false,"status":"closed"}}`),
		agentRow("5", "Erin", ""),
	)
	if g.api.query != "include=balances" {
		t.Errorf("the page asked for %q, want the batched read include=balances", g.api.query)
	}
	for _, want := range []string{
		"<dt>Agents using it</dt>", "2 agents: ",
		`<a class="name" href="/agents/0190a000-0000-7000-8000-000000000001" hx-boost="false">Alice</a>`,
		`<a class="name" href="/agents/0190a000-0000-7000-8000-000000000002" hx-boost="false">Bob</a>`,
		"1 agent did not answer in time, so this list may be missing agents.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Drizzle panel lacks %q", want)
		}
	}
	for _, not := range []string{"Carol", "Dave", "Erin"} {
		if strings.Contains(body, not) {
			t.Errorf("%s has no card through the link and is not listed", not)
		}
	}
}

func TestConnections_NoAgentUsesTheLink(t *testing.T) {
	_, body := connectionsWith(t, agentRow("1", "Carol", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`))
	if !strings.Contains(body, "<dt>Agents using it</dt><dd>None</dd>") || strings.Contains(body, "did not answer") {
		t.Errorf("want None and no warning: %s", body)
	}
}

func TestConnections_WalletsPanelTotalsTheAnsweredWallets(t *testing.T) {
	_, body := connectionsWith(t,
		agentRow("1", "Alice", cardOnBalances),
		agentRow("2", "Bob", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
		agentRow("3", "Erin", ""),
	)
	for _, want := range []string{
		"<dt>Wallets</dt><dd>3 agents</dd>", `<dt>Available</dt><dd class="tabular">12.50 USDC</dd>`, // 10.00 + 2.50; Erin adds nothing
		"1 agent did not answer in time, so the total leaves out what could not be read.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the USDC wallets panel lacks %q", want)
		}
	}
}

// A card that did not answer is no reason to doubt the wallet total, so the wallets panel does not warn about it.
func TestConnections_WalletsPanelIgnoresAnUnreadCard(t *testing.T) {
	_, body := connectionsWith(t, agentRow("1", "Alice", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"unavailable","currency":"USD"}}`))
	if !strings.Contains(body, `<dd class="tabular">10.00 USDC</dd>`) || strings.Contains(body, "the total leaves out") {
		t.Errorf("the wallet was read, so the total stands without a warning: %s", body)
	}
}

func TestConnections_AgentListUnread_PageStillRendersAndSaysNotRead(t *testing.T) {
	g := newRig(t)
	g.api.linked, g.api.agentsBad = "active", true
	rec := g.do(http.MethodGet, "/connections", nil, g.login(t))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Count(body, `<dd><span class="meta">Not read</span></dd>`) != 2 || !strings.Contains(body, "<dt>Agents using it</dt>") {
		t.Errorf("a failed agent read = %d, want the page with Not read in both panels: %s", rec.Code, body)
	}
	if strings.Contains(body, `class="error"`) {
		t.Error("the connection list was read, so the page shows no error")
	}
}

func TestConnections_NoAgents_WalletsPanelSaysSo(t *testing.T) {
	_, body := connectionsWith(t)
	if !strings.Contains(body, "<dt>Wallets</dt><dd>No agents yet</dd>") || strings.Contains(body, "<dt>Available</dt>") {
		t.Errorf("an owner with no agents has no wallet total: %s", body)
	}
}

// The owner's email sits above Log out. It is read once per page render, only for a signed-in page, and a failed read
// leaves it out without failing the page.
func TestRail_ShowsTheOwnersEmailAboveLogOut(t *testing.T) {
	g := newRig(t)
	g.api.email = "o&x@example.com"
	body := g.do(http.MethodGet, "/connections", nil, g.login(t)).Body.String()
	at, out := strings.Index(body, `<span class="account-email" title="o&amp;x@example.com">o&amp;x@example.com</span>`), strings.Index(body, ">Log out<")
	if at < 0 || out < at {
		t.Errorf("want the escaped email in the rail above Log out: %s", body)
	}
	if g.api.meReads != 1 {
		t.Errorf("the owner was read %d times for one page, want once", g.api.meReads)
	}
}

func TestRail_AFailedOwnerReadOmitsTheEmailAndKeepsThePage(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodGet, "/agents", nil, g.login(t))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, ">Log out<") || strings.Contains(body, "account-email") {
		t.Errorf("a failed owner read = %d, want the page with Log out and no email: %s", rec.Code, body)
	}
}

func TestRail_SignedOutPagesNeverReadTheOwner(t *testing.T) {
	g := newRig(t)
	g.api.email = "o@example.com"
	for _, path := range []string{"/login", "/signup"} {
		if body := g.do(http.MethodGet, path, nil, nil).Body.String(); strings.Contains(body, "account-email") {
			t.Errorf("%s shows an email", path)
		}
	}
	if g.api.meReads != 0 {
		t.Errorf("signed-out pages read the owner %d times", g.api.meReads)
	}
}

// Disconnect is refused while any link is not closed, so a broken or unreadable one still counts as using the link:
// "None" beside a refused Disconnect is the worst answer on a broken connection.
func TestConnections_BrokenAndUnreadableCardsStillCountAsUsingTheLink(t *testing.T) {
	g := newRig(t)
	g.api.linked = "broken"
	g.api.agents = "[" + strings.Join([]string{
		agentRow("1", "Alice", `{"wallet":`+walletOf10+`,"card":{"connected":false,"status":"broken","currency":"USD"}}`),
		agentRow("2", "Bob", `{"wallet":`+walletOf2+`,"card":{"connected":true,"status":"unavailable","currency":"USD"}}`),
		agentRow("3", "Carol", `{"wallet":`+walletOf2+`,"card":{"connected":false,"status":"closed"}}`),
		agentRow("4", "Dave", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
	}, ",") + "]"
	body := g.do(http.MethodGet, "/connections", nil, g.login(t)).Body.String()
	if !strings.Contains(body, "2 agents: ") || !strings.Contains(body, ">Alice</a>") || !strings.Contains(body, ">Bob</a>") {
		t.Errorf("a broken and an unreadable card hold the link and should be listed: %s", body)
	}
	if strings.Contains(body, "Carol") || strings.Contains(body, "Dave") {
		t.Error("a closed link and no link do not hold the connection")
	}
}
