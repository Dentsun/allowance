package web

import (
	"net/http"
	"strings"
	"testing"
)

func agentRow(id, name, balances string) string {
	row := `{"id":"0190a000-0000-7000-8000-00000000000` + id + `","name":"` + name + `","status":"active","wallet_address":"0x5FbDB2315678afecb367f032d93F642f64180aa3","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":["seller"],"blocked_categories":[],"version":1},"created_at":"2026-12-05T00:00:00Z"`
	if balances != "" {
		row += `,"balances":` + balances
	}
	return row + `}`
}

const (
	walletOf10 = `{"address":"0x5FbDB2315678afecb367f032d93F642f64180aa3","available":"10.00","reserved":"0.00","currency":"USDC"}`
	walletOf2  = `{"address":"0x5FbDB2315678afecb367f032d93F642f64180aa3","available":"2.50","reserved":"0.00","currency":"USDC"}`
)

// pageWith logs in, serves the given agent rows as the owner's list and returns the page at path.
func pageWith(t *testing.T, path string, list ...string) (*rig, string) {
	t.Helper()
	g := newRig(t)
	g.api.agents = "[" + strings.Join(list, ",") + "]"
	rec := g.do(http.MethodGet, path, nil, g.login(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s page: %d %s", path, rec.Code, rec.Body)
	}
	return g, rec.Body.String()
}

func agentsPageWith(t *testing.T, list ...string) (*rig, string) {
	return pageWith(t, "/agents", list...)
}

// The band adds up what answered. An agent with no balances, and one whose card did not answer, are counted as not
// answering and add nothing for what they could not read; an agent with no card adds nothing and did answer.
func TestAgentsPage_OverviewBand_SumsAnsweredAgentsOnly(t *testing.T) {
	g, body := agentsPageWith(t,
		agentRow("1", "full", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"1.00","currency":"USD"}}`),
		agentRow("2", "card down", `{"wallet":`+walletOf2+`,"card":{"connected":true,"status":"unavailable","currency":"USD"}}`),
		agentRow("3", "chain down", ""),
		agentRow("4", "no card", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
	)
	if g.api.query != "include=balances" {
		t.Errorf("the page asked for %q, want the batched read include=balances", g.api.query)
	}
	for _, want := range []string{
		"Card balance", `<span class="t-figure-lg">$5.00</span>`,
		`<span class="t-figure-lg">15.00 USDC</span>`, // 10.00 + 2.50 + 2.50; the agent whose chain failed adds nothing
		"2 agents did not answer",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview lacks %s", want)
		}
	}
}

func TestAgentsPage_OverviewBand_NothingMissingSaysNothing(t *testing.T) {
	_, body := agentsPageWith(t,
		agentRow("1", "one", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"0.00","currency":"USD"}}`),
		agentRow("2", "two", `{"wallet":`+walletOf2+`,"card":{"connected":true,"status":"active","available":"1.25","held":"0.00","currency":"USD"}}`),
	)
	if !strings.Contains(body, `<span class="t-figure-lg">$6.25</span>`) || !strings.Contains(body, `<span class="t-figure-lg">12.50 USDC</span>`) {
		t.Errorf("the overview should total 6.25 on the cards and 12.50 USDC: %s", body)
	}
	if strings.Contains(body, "did not answer") {
		t.Error("every agent answered, so the overview names no one that did not")
	}
}

func TestAgentsPage_RowsShowTheirBalances(t *testing.T) {
	_, body := agentsPageWith(t,
		agentRow("1", "full", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"1.00","currency":"USD"}}`),
		agentRow("3", "chain down", ""),
	)
	for _, want := range []string{"10.00 USDC", "$5.00", "0x5FbD…0aa3", "Not read"} {
		if !strings.Contains(body, want) {
			t.Errorf("the agents rows lack %q", want)
		}
	}
}

func TestAgentsPage_NoAgents_NoOverview(t *testing.T) {
	g := newRig(t)
	g.api.agents = "[]"
	if body := g.do(http.MethodGet, "/agents", nil, g.login(t)).Body.String(); strings.Contains(body, "USDC balance") {
		t.Error("an owner with no agents has no overview band")
	}
}

func TestAgentsPage_RowsShowCardLast4UnderTheBalance(t *testing.T) {
	_, body := agentsPageWith(t,
		agentRow("1", "full", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"1.00","currency":"USD","last4":"4242"}}`),
		agentRow("2", "no card", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`),
	)
	if n := strings.Count(body, "•••• "); n != 1 || !strings.Contains(body, `<span class="code">•••• 4242</span>`) {
		t.Errorf("want the digits once, in mono, for the agent with a card (found %d)", n)
	}
}

func TestAgentsPage_RowsAndOverviewShowToday(t *testing.T) {
	_, body := agentsPageWith(t,
		agentRow("1", "one", `{"wallet":`+walletOf10+`,"card":{"connected":true,"status":"active","available":"5.00","held":"0.00","currency":"USD"},"today":{"card_micro":3000000,"wallet_micro":500000,"declined":2}}`),
		agentRow("2", "two", `{"wallet":`+walletOf2+`,"card":{"connected":false},"today":{"card_micro":0,"wallet_micro":1000000,"declined":1}}`),
		agentRow("3", "chain down", ""),
	)
	for _, want := range []string{
		`<span class="hint tabular">$3.50 spent today</span>`, `<span class="hint tabular">$1.00 spent today</span>`, // per row, beside the daily limit
		`<span class="t-figure-lg">$4.50</span>`, "Card $3.00", "USDC $1.50", // the day's spend, then its split by rail
		"3 payments declined by your rules today",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the agents page lacks %s", want)
		}
	}
	if strings.Contains(body, "$0.00 spent today") {
		t.Error("an agent that was not read shows no spent-today line")
	}
}

func TestAgentsPage_OverviewBand_NoAgentAnsweredShowsNoFigures(t *testing.T) {
	_, body := agentsPageWith(t, agentRow("3", "chain down", ""))
	if !strings.Contains(body, `id="overview"`) || !strings.Contains(body, "1 agent did not answer in time") {
		t.Errorf("the strip should name the agent that did not answer: %s", body)
	}
	for _, guess := range []string{"$0.00", "0.00 USDC", "No payments declined"} {
		if strings.Contains(body, guess) {
			t.Errorf("nothing was read, yet the strip shows %q", guess)
		}
	}
}
