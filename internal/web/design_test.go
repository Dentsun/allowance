package web

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

// These tests hold the pages to the design handoff (ADR 0052, amended by ADR 0076): the theme, the bundled tokens and
// fonts, nothing from another origin, flat panels with a titled head, plain-text status, and money out in red with a
// true minus sign.

const minus = "−"

var (
	offOrigin   = regexp.MustCompile(`(?i)(src|href|action)="(https?:)?//`)
	inlineStyle = regexp.MustCompile(`\sstyle="`)
)

func checkFrame(t *testing.T, page, body string) {
	t.Helper()
	for _, want := range []string{`<html lang="en" data-theme="allowance">`, `href="/static/tokens.css"`, `href="/static/style.css"`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks %s", page, want)
		}
	}
	if m := offOrigin.FindString(body); m != "" {
		t.Errorf("%s loads from another origin: %s", page, m)
	}
	if inlineStyle.MatchString(body) {
		t.Errorf("%s has an inline style, which its CSP refuses", page)
	}
	for _, bad := range []string{`class="pill`, `class="dot`, `class="badge`} {
		if strings.Contains(body, bad) {
			t.Errorf("%s draws a status as %s: status is plain text", page, bad)
		}
	}
	if strings.Contains(body, `class="chip`) {
		t.Errorf("%s puts an icon chip beside a panel title (ADR 0076)", page)
	}
}

func TestDesign_EveryPageHasTheThemeTokensAndNoOtherOrigin(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	for _, tc := range []struct {
		path   string
		cookie *http.Cookie
	}{{"/login", nil}, {"/signup", nil}, {"/agents", c}, {"/wallets", c}, {"/connections", c}, {"/profile", c}} {
		rec := g.do(http.MethodGet, tc.path, nil, tc.cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", tc.path, rec.Code)
		}
		checkFrame(t, tc.path, rec.Body.String())
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "font-src 'self'") || !strings.Contains(csp, "style-src 'self';") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s CSP = %q, want fonts and styles from self only", tc.path, csp)
		}
	}
	a := newAgentRig(t)
	checkFrame(t, "/agents/{id}", a.do(http.MethodGet, "/agents/"+agentID, nil, a.cookie).Body.String())
}

func TestDesign_TokensAndFontsAreServedFromSelfWithTheirLicences(t *testing.T) {
	g := newRig(t)
	tokens := g.do(http.MethodGet, "/static/tokens.css", nil, nil).Body.String()
	for _, want := range []string{`[data-theme="allowance"]`, `url("fonts/InterVariable.woff2")`, `url("fonts/JetBrainsMonoVariable.woff2")`} {
		if !strings.Contains(tokens, want) {
			t.Errorf("tokens.css lacks %s", want)
		}
	}
	for _, path := range []string{"/static/fonts/InterVariable.woff2", "/static/fonts/JetBrainsMonoVariable.woff2"} {
		if rec := g.do(http.MethodGet, path, nil, nil); rec.Code != http.StatusOK || rec.Body.Len() < 10_000 {
			t.Errorf("%s = %d, %d bytes", path, rec.Code, rec.Body.Len())
		}
	}
	for _, path := range []string{"/static/fonts/OFL-Inter.txt", "/static/fonts/OFL-JetBrainsMono.txt"} {
		if body := g.do(http.MethodGet, path, nil, nil).Body.String(); !strings.Contains(body, "SIL Open Font License, Version 1.1") {
			t.Errorf("%s is not the OFL 1.1 text", path)
		}
	}
	css := g.do(http.MethodGet, "/static/style.css", nil, nil).Body.String()
	if !strings.Contains(css, "prefers-reduced-motion") || strings.Contains(css, "backdrop-filter") {
		t.Error("style.css must honour reduced motion and use no blur (glass is Drizzle only)")
	}
}

// A field label sits in a column flex container on the log-in, sign-up, rules and task forms. A flex-basis on the bare
// .input there is a height, so each field took 220px of vertical space; the basis belongs to the row only.
func TestDesign_InputBasisAppliesOnlyInAFormRow(t *testing.T) {
	css := newRig(t).do(http.MethodGet, "/static/style.css", nil, nil).Body.String()
	for _, rule := range regexp.MustCompile(`(?m)^([^{\n]+)\{([^}]*)\}`).FindAllStringSubmatch(css, -1) {
		sel, decl := strings.TrimSpace(rule[1]), rule[2]
		if sel == ".input" && regexp.MustCompile(`flex(-basis)?:[^;]*\d+px`).MatchString(decl) {
			t.Errorf(".input sets a flex-basis in px, which becomes its height in a column: %s", rule[0])
		}
	}
	if !strings.Contains(css, ".form-row > .input { flex: 1 1 220px; }") {
		t.Error("a field in a form row should still grow from 220px wide")
	}
}

var cssRule = regexp.MustCompile(`(?m)^([^{\n]+)\{([^}]*)\}`)

// allowanceTokens is the hex colour tokens of the Allowance block of tokens.css, and the block itself.
func allowanceTokens(t *testing.T, tokens string) (map[string]string, string) {
	t.Helper()
	const open = `:root[data-theme="allowance"] {`
	start := strings.Index(tokens, open)
	if start < 0 {
		t.Fatal("tokens.css has no Allowance block")
	}
	block := tokens[start+len(open):]
	block = block[:strings.Index(block, "}")]
	hex := map[string]string{}
	for _, m := range regexp.MustCompile(`--([a-z0-9-]+):\s*(#[0-9a-fA-F]{6});`).FindAllStringSubmatch(block, -1) {
		hex[m[1]] = m[2]
	}
	return hex, block
}

// luminance is the WCAG 2 relative luminance of a #rrggbb colour.
func luminance(t *testing.T, hex string) float64 {
	t.Helper()
	v, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil || len(hex) != 7 {
		t.Fatalf("%q is not a #rrggbb colour", hex)
	}
	linear := func(c uint64) float64 {
		s := float64(c) / 255
		if s <= 0.03928 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*linear(v>>16&0xff) + 0.7152*linear(v>>8&0xff) + 0.0722*linear(v&0xff)
}

func contrast(t *testing.T, fg, bg string) float64 {
	t.Helper()
	a, b := luminance(t, fg), luminance(t, bg)
	return (max(a, b) + 0.05) / (min(a, b) + 0.05)
}

func TestDesign_AllowanceTokensMeetContrast(t *testing.T) {
	tok, _ := allowanceTokens(t, newRig(t).do(http.MethodGet, "/static/tokens.css", nil, nil).Body.String())
	for _, c := range []struct {
		fg, bg string
		want   float64
	}{
		{"ink-muted", "bg", 9.0}, {"ink-muted", "surface", 8.5}, {"ink-muted", "surface-raised", 8.0},
		{"ink", "bg", 15}, {"accent-ink", "accent", 15},
		{"highlight", "surface", 4.5}, {"negative", "surface", 4.5}, {"warning", "surface", 4.5}, {"positive", "surface", 4.5},
	} {
		if tok[c.fg] == "" || tok[c.bg] == "" {
			t.Errorf("the Allowance block lacks --%s or --%s as a hex colour", c.fg, c.bg)
			continue
		}
		if got := contrast(t, tok[c.fg], tok[c.bg]); got < c.want {
			t.Errorf("--%s on --%s is %.2f:1, want at least %.1f:1", c.fg, c.bg, got, c.want)
		}
	}
}

func TestDesign_PanelsAreFlat(t *testing.T) {
	g := newRig(t)
	tok, block := allowanceTokens(t, g.do(http.MethodGet, "/static/tokens.css", nil, nil).Body.String())
	if tok["surface"] != "#0e1015" || tok["line"] != "#1d212b" {
		t.Errorf("surface %s and line %s, want one flat panel style: #0e1015 with a #1d212b edge", tok["surface"], tok["line"])
	}
	for _, line := range strings.Split(block, "\n") {
		if strings.Contains(line, "rgba(") && !strings.HasPrefix(strings.TrimSpace(line), "--shadow-") {
			t.Errorf("a translucent token is back in the Allowance block: %s", strings.TrimSpace(line))
		}
	}
	css := g.do(http.MethodGet, "/static/style.css", nil, nil).Body.String()
	for _, bad := range []string{"var(--veil", "var(--well", "var(--glass", "var(--accent-soft", "rgba(", "color-mix("} {
		if strings.Contains(css, bad) {
			t.Errorf("style.css still uses %s: every layer is solid", bad)
		}
	}
	found := false
	for _, rule := range cssRule.FindAllStringSubmatch(css, -1) {
		if strings.TrimSpace(rule[1]) == ".panel" {
			found = true
			if !strings.Contains(rule[2], "background: var(--surface)") || !strings.Contains(rule[2], "border: 1px solid var(--line)") {
				t.Errorf(".panel is not a solid surface with a 1px line edge: %s", rule[0])
			}
		}
	}
	if !found {
		t.Error("style.css has no .panel rule")
	}
}

func TestDesign_OneControlHeight(t *testing.T) {
	g := newRig(t)
	css := g.do(http.MethodGet, "/static/style.css", nil, nil).Body.String()
	height := regexp.MustCompile(`(?:^|[;{\s])height:\s*([^;]+)`)
	radius := regexp.MustCompile(`border-radius:\s*([^;]+)`)
	for _, rule := range cssRule.FindAllStringSubmatch(css, -1) {
		sel, decl := rule[1], rule[2]
		if !strings.Contains(sel, ".btn") && !strings.Contains(sel, ".input input") && !strings.Contains(sel, ".input select") {
			continue
		}
		if m := height.FindStringSubmatch(decl); m != nil && strings.TrimSpace(m[1]) != "var(--control-height)" {
			t.Errorf("%s sets its own height %q, want var(--control-height)", strings.TrimSpace(sel), m[1])
		}
		if m := radius.FindStringSubmatch(decl); m != nil && strings.TrimSpace(m[1]) != "var(--radius-sm)" {
			t.Errorf("%s sets its own radius %q, want var(--radius-sm)", strings.TrimSpace(sel), m[1])
		}
	}
	for _, bad := range []string{".btn.small", ".btn.tall"} {
		if strings.Contains(css, bad) {
			t.Errorf("style.css still has a %s size", bad)
		}
	}
	c := g.login(t)
	pages := map[string]string{}
	for _, path := range []string{"/agents", "/wallets", "/connections", "/profile"} {
		pages[path] = g.do(http.MethodGet, path, nil, c).Body.String()
	}
	a := newAgentRig(t)
	pages["/agents/{id}"] = a.do(http.MethodGet, "/agents/"+agentID, nil, a.cookie).Body.String()
	pages["connections with a link"] = renderString(t, connectionsView(connectionsPage{Idem: "k", Connections: []api.IssuerConnection{{Issuer: "drizzle", AccountId: "acct", ClientId: "drz_cl"}}}))
	for page, body := range pages {
		if strings.Contains(body, "btn small") || strings.Contains(body, "btn tall") {
			t.Errorf("%s draws a button in its own size", page)
		}
	}
}

func TestDesign_FontsAreSelfHosted(t *testing.T) {
	g := newRig(t)
	tokens := g.do(http.MethodGet, "/static/tokens.css", nil, nil).Body.String()
	css := g.do(http.MethodGet, "/static/style.css", nil, nil).Body.String()
	for name, sheet := range map[string]string{"tokens.css": tokens, "style.css": css} {
		for _, bad := range []string{"@import", "googleapis", "gstatic", "url(http", "url(//"} {
			if strings.Contains(sheet, bad) {
				t.Errorf("%s loads from elsewhere: %s", name, bad)
			}
		}
	}
	for _, rest := range strings.Split(tokens, "url(")[1:] {
		if !strings.HasPrefix(rest, `"fonts/`) {
			t.Errorf("tokens.css loads url(%s, want only the bundled fonts/", rest[:min(len(rest), 40)])
		}
	}
}

func renderString(t *testing.T, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	ctx := context.WithValue(context.Background(), viewerKey{}, &viewer{issuer: "Drizzle"}) // a gateway that offers Drizzle
	if err := c.Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func agentFixture(name string, status api.AgentStatus) api.Agent {
	return api.Agent{
		Id: uuid.New(), Name: name, Status: status, KeyPrefix: "alw_7Hk2", WalletAddress: "0x5FbDB2315678afecb367f032d93F642f64180aa3",
		Rules: api.Rules{PerPurchase: "40.00", Daily: "50.00", AllowedSellers: []string{"shop3.local"}}, CreatedAt: time.Now(),
	}
}

func TestDesign_AgentsList(t *testing.T) {
	body := renderString(t, agentsView(agentsPage{Idem: "k", Agents: []api.Agent{agentFixture("Shopping agent", api.AgentStatusActive), agentFixture("NFT collector", api.AgentStatusFrozen), agentFixture("Old agent", api.AgentStatusClosed)}}))
	checkFrame(t, "agents", body)
	for _, want := range []string{
		`<a class="btn primary" href="#create">Create agent</a>`,
		`<button class="btn" type="submit">Create agent</button>`, // one filled primary per screen
		`<div class="panel-head"><h2>Agents</h2>`,
		`<span class="status-warning">Frozen</span>`, // the exception is named, in words
		`<span class="label">Closed</span>`,          // a settled state is quiet grey
		`<tr class="quiet">`,                         // and drawn quieter
		`hx-boost="false">Shopping agent</a>`,        // the agent page runs its own script, so it is a full load
		`0x5FbD…0aa3`, `alw_7Hk2…`, `$40.00`, `$50.00`, `Only shop3.local`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the agents page lacks %s", want)
		}
	}
	if strings.Contains(body, ">Active<") || strings.Contains(body, ">active<") {
		t.Error("the normal state carries no label")
	}
}

func TestDesign_AgentCreatedShowsTheKeyOnceAndGatesContinue(t *testing.T) {
	a := agentFixture("Shopping agent", api.AgentStatusActive)
	body := renderString(t, keyView(keyPage{Title: "Agent created", Intro: "Save the key.", Agent: api.AgentWithKey{Id: a.Id, Name: a.Name, Key: agentKey, WalletAddress: a.WalletAddress}}))
	checkFrame(t, "agent created", body)
	for _, want := range []string{
		`<section class="panel once" hx-history="false"`, `<span class="status-warning">Shown once</span>`,
		`<span class="well" id="agent-key">` + agentKey + `</span>`, `data-copy="agent-key"`,
		`<input type="checkbox" required> I saved the agent key`, `hx-boost="false"`, `Continue to agent`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the created page lacks %s", want)
		}
	}
}

func TestDesign_Connections(t *testing.T) {
	checked := time.Date(2026, 12, 6, 15, 4, 0, 0, time.UTC)
	body := renderString(t, connectionsView(connectionsPage{Idem: "k", Connections: []api.IssuerConnection{
		{Issuer: "drizzle", AccountId: "acct_7f2c", ClientId: "drz_cl_4be8", Status: "broken", CheckedAt: &checked},
	}}))
	checkFrame(t, "connections", body)
	for _, want := range []string{
		"Checked Dec 6, 15:04 UTC", `<dd class="status-warning">Broken</dd>`, "USDC wallets", "No connection needed",
		"sub-accounts scope", `type="password" name="client_secret"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the connections page lacks %s", want)
		}
	}
	if strings.Contains(body, `name="client_secret" value=`) {
		t.Error("the secret field is never filled back in")
	}
}

const (
	cardBuyJSON = `{"id":"0190a000-0000-7000-8000-0000000000d2","agent_id":"` + agentID + `","seller_host":"shop3.local","rail":"checkout","source":"card","amount":"35.00","currency":"USD","status":"approved","reason":"","rule":"","subject":"","values":{},"payment_ref":"","detail":{},"created_at":"2026-12-05T17:02:00Z","updated_at":"2026-12-05T17:02:00Z"}`
	nftBuyJSON  = `{"id":"0190a000-0000-7000-8000-0000000000d3","agent_id":"` + agentID + `","seller_host":"nft.example","rail":"x402","source":"wallet","amount":"1.50","currency":"USDC","status":"approved","reason":"","rule":"","subject":"","values":{},"payment_ref":"0x8c1e00000000000000000000000000000000000000000000000000000000b7f2","detail":{},"created_at":"2026-12-05T11:20:00Z","updated_at":"2026-12-05T11:20:00Z"}`
)

func TestDesign_Profile(t *testing.T) {
	body := renderString(t, profileView(profilePage{Idem: "k", Profile: api.Profile{City: "Springfield", Missing: []string{"name", "email"}}}))
	checkFrame(t, "profile", body)
	for _, want := range []string{`<h2>Checkout profile</h2>`, `<button class="btn primary" type="submit">Save profile</button>`, `aria-current="page">`} {
		if !strings.Contains(body, want) {
			t.Errorf("the profile page lacks %s", want)
		}
	}
}

func TestDesign_AgentPage(t *testing.T) {
	g := newAgentRig(t)
	g.api.purchases = "[" + cardBuyJSON + "," + nftBuyJSON + "," + strings.Trim(declinedJSON, "[]") + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, want := range []string{
		`<a class="back" href="/agents">Agents</a>`,
		// Today: one headline and one line under it, from the daily counter.
		"Left to spend today", `<span class="t-figure-xl">$6.50</span>`, "$3.50 spent of a $10.00 daily limit", "Resets at midnight UTC",
		// Funding: a well per rail; on hold is money out, so red with a true minus.
		"USDC wallet", `<span class="t-figure-lg">12.50 USDC</span>`, "13.00 USDC in the wallet " + `<span class="negative">` + minus + `0.50 USDC</span> reserved`,
		"Drizzle card", `<span class="t-figure-lg">$25.00</span>`, "$26.25 posted " + `<span class="negative">` + minus + `$1.25</span> on hold`,
		`data-copy="wallet-address"`,
		// Rules, with which rails it pays with.
		"Pays with", "Card and USDC wallet", "Up to $1.50", "Up to $10.00, card and USDC together", "Only seller.example",
		// Purchases: money out with a minus in red, the rail, the USDC transaction reference, the declining rule.
		`<span class="name tabular negative">` + minus + `$35.00</span>`, `<span class="name tabular negative">` + minus + `1.50 USDC</span>`,
		`<span class="name tabular">45.00 USDC</span>`, `<span class="label negative">Declined</span>`, `<span class="label">Approved</span>`,
		`title="0x8c1e00000000000000000000000000000000000000000000000000000000b7f2">0x8c1e…b7f2</span>`,
		"over the per-purchase cap of 40.00 USDC", "amount 45.00, cap 40.00",
		// Every section has a titled head with a hairline, and no chip.
		`<h2>Funding</h2>`, `class="panel kpis"`, "Freeze", "Rotate key", "Close agent",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the agent page lacks %s", want)
		}
	}
	if n := strings.Count(body, `class="panel-head"`); n < 6 {
		t.Errorf("%d section heads, want Run this agent, Funding, Rules, Edit rules, Task, Activity and Purchases (Today is a strip)", n)
	}
	if strings.Contains(body, minus+"45.00") || strings.Contains(body, ">Active<") {
		t.Error("a declined purchase moved no money, and the active state carries no label")
	}
}

func TestDesign_AgentPageNeverGuessesToday(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances = strings.Replace(bothJSON, `,"spent_today":"3.50"`, "", 1)
	noCounter := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if strings.Contains(noCounter, "Left to spend today") || strings.Contains(noCounter, "$10.00 daily limit") {
		t.Error("without the daily counter the page must not compute what is left")
	}
	g.api.balancesStatus = http.StatusServiceUnavailable
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, "could not be read") || strings.Contains(body, "$0.00") {
		t.Errorf("an unreadable balance is said, never shown as zero: %s", body)
	}
}

func TestDesign_FrozenAgentNamesTheException(t *testing.T) {
	p := agentPage{Agent: agentFixture("NFT collector", api.AgentStatusFrozen), After: nilCursor, Balances: &api.Balances{SpentToday: "0.00"}}
	body := renderString(t, agentView(p))
	if !strings.Contains(body, `<p class="status-warning">Frozen</p>`) || !strings.Contains(body, ">Unfreeze<") {
		t.Errorf("a frozen agent says Frozen in words and offers Unfreeze: %s", body)
	}
	if !strings.Contains(body, "Frozen, so nothing can be spent until you unfreeze it") {
		t.Error("what is left today must not read as spendable while the agent is frozen")
	}
}

func TestDesign_BeforeSetAside(t *testing.T) {
	for _, c := range []struct {
		available, setAside, want string
		ok                        bool
	}{
		{"25.00", "1.25", "26.25", true},
		{"0.00", "3.00", "3.00", true},
		{"25.00", "0.00", "", false}, // nothing set aside: no equation
		{"25.00", "x", "", false},    // unreadable: no guess
	} {
		if got, ok := before(c.available, c.setAside); got != c.want || ok != c.ok {
			t.Errorf("before(%q, %q) = %q, %v; want %q, %v", c.available, c.setAside, got, ok, c.want, c.ok)
		}
	}
}

func TestShare_WholePercentagesNeverOver100(t *testing.T) {
	for _, c := range []struct {
		card, wallet         int64
		wantCard, wantWallet []string // either is fine where rounding could go both ways
	}{
		{3_000_000, 1_500_000, []string{"66", "67"}, []string{"33", "34"}},
		{5, 0, []string{"100"}, []string{"0"}},
		{0, 0, []string{"0"}, []string{"0"}},
		{0, 1_000_000, []string{"0"}, []string{"100"}},
	} {
		cardPct, walletPct := splitOf(c.card, c.wallet)
		cp, errC := strconv.Atoi(cardPct)
		wp, errW := strconv.Atoi(walletPct)
		if errC != nil || errW != nil || cp+wp > 100 || cp < 0 || wp < 0 {
			t.Errorf("splitOf(%d, %d) = %q, %q: want whole numbers adding up to 100 or less", c.card, c.wallet, cardPct, walletPct)
			continue
		}
		if !slices.Contains(c.wantCard, cardPct) || !slices.Contains(c.wantWallet, walletPct) {
			t.Errorf("splitOf(%d, %d) = %q, %q; want %v, %v", c.card, c.wallet, cardPct, walletPct, c.wantCard, c.wantWallet)
		}
	}
}
