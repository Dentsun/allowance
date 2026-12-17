package web

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/owners"
)

const (
	agentID      = "0190a000-0000-7000-8000-000000000001"
	taskID       = "0190a000-0000-7000-8000-0000000000a1"
	newestRow    = "0190a000-0000-7000-8000-0000000000c2"
	nilUUID      = "00000000-0000-0000-0000-000000000000"
	agentJSON    = `{"id":"` + agentID + `","name":"<script>alert(1)</script>","status":"active","wallet_address":"0xabc","key_prefix":"alw_ABCD","rules":{"per_purchase":"1.50","daily":"10.00","any_seller":false,"allowed_sellers":["seller.example"],"blocked_categories":[],"version":3},"created_at":"2026-12-05T00:00:00Z"}`
	bothJSON     = `{"wallet":{"address":"0xabc","available":"12.50","reserved":"0.50","currency":"USDC"},"card":{"connected":true,"status":"active","available":"25.00","held":"1.25","currency":"USD"},"spent_today":"3.50"}`
	noCardJSON   = `{"wallet":{"address":"0xabc","available":"12.50","reserved":"0.50","currency":"USDC"},"card":{"connected":false},"spent_today":"3.50"}`
	cardOnJSON   = `{"wallet":{"address":"0xabc","available":"12.50","reserved":"0.50","currency":"USDC"},"card":{"connected":true,"status":"active","available":"5.00","held":"0.00","currency":"USD","last4":"4242"},"spent_today":"3.50"}`
	drizzleJSON  = `[{"issuer":"drizzle","status":"active","account_id":"acct","base_url":"http://drizzle","client_id":"c","created_at":"2026-12-05T00:00:00Z","checked_at":null}]`
	runningJSON  = `{"id":"` + taskID + `","agent_id":"` + agentID + `","prompt":"buy the <b>NFT</b>","brain":"llm","status":"running","steps":3,"max_steps":30,"max_seconds":300,"cost":"0.10","max_cost":"0.50","spent":[],"summary":"","created_at":"2026-12-05T00:00:00Z","started_at":"2026-12-05T00:00:01Z","ended_at":null}`
	activityJSON = `[{"id":"` + newestRow + `","task_id":"` + taskID + `","kind":"tool_call","tool":"pay_x402","input":{"url":"http://seller/x"},"output":{"status":"declined"},"created_at":"2026-12-05T00:00:03Z"},` +
		`{"id":"0190a000-0000-7000-8000-0000000000c1","task_id":null,"kind":"task","tool":"","input":{"event":"created"},"output":{"status":"queued"},"created_at":"2026-12-05T00:00:02Z"}]`
	waitingID    = "0190a000-0000-7000-8000-0000000000e1"
	declinedJSON = `[{"id":"0190a000-0000-7000-8000-0000000000d1","agent_id":"` + agentID + `","seller_host":"seller.example","rail":"x402","source":"wallet","amount":"45.00","currency":"USDC","status":"declined","reason":"limit_exceeded","rule":"per_purchase_cap","subject":"","values":{"amount_micro":45000000,"cap_micro":40000000},"payment_ref":"","detail":{},"created_at":"2026-12-05T00:00:04Z","updated_at":"2026-12-05T00:00:04Z"}]`
)

// agentAPI answers the routes the agent page reads and writes, and records what reached it.
type agentAPI struct {
	tokens *owners.Tokens
	mu     sync.Mutex
	calls  []string          // "METHOD path" of every call
	bodies map[string]string // the last body per "METHOD path"
	keys   map[string]string // the last Idempotency-Key per "METHOD path"
	stream http.Header       // headers of the last stream call
	query  string            // query of the last stream call

	purchaseQueries []string // the query of every purchases read

	balances, tasks, purchases, activity string
	balancesStatus                       int
	taskBusy                             bool
	moveRefusal                          string // a body allocations and returns answer with, "" for success
	moveStatus                           int    // the refusal's status, 0 for 422
	agentStatus                          string // the agent's status in reads, "" for active
	connections                          string // the owner's issuer connections, "" for none
	connectionsStatus                    int    // makes the connections read fail with this status, 0 for success
	opening                              string // what the connect reply says became of the opening allocation, "" for allocated
	profile                              string // the owner's checkout profile, "" for none saved
	profileStatus                        int    // makes the profile read fail with this status, 0 for success
	agent                                string // the agent read, "" for agentJSON
	purchaseAgent                        string // the agent the purchase read belongs to, "" for the page's agent
	confirmRefusal                       string // the reason confirm and reject answer 409 with, "" for success
	paymentRefusal                       string // the reason the payment read answers 409 with, "" for success
}

const (
	noProfileJSON       = `{"name":"","email":"","phone":"","line_one":"","line_two":"","city":"","region":"","postal_code":"","country":"","complete":false,"missing":["name","email","line_one","city","region","postal_code","country"]}`
	completeProfileJSON = `{"name":"Ada","email":"ada@example.com","phone":"","line_one":"1 Test Street","line_two":"","city":"Spring<b>field</b>","region":"OR","postal_code":"97477","country":"US","complete":true,"missing":[]}`
)

// withStatus keeps the purchases of a JSON list that have status, as the API's status filter does; "" keeps all.
func withStatus(list, status string) string {
	if status == "" {
		return list
	}
	var all []json.RawMessage
	kept := []json.RawMessage{}
	_ = json.Unmarshal([]byte(list), &all)
	for _, p := range all {
		var s struct{ Status string }
		if json.Unmarshal(p, &s) == nil && s.Status == status {
			kept = append(kept, p)
		}
	}
	out, _ := json.Marshal(kept)
	return string(out)
}

func (f *agentAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"reason":"` + reason + `","message":"fixed"}`))
	}
	if _, err := f.tokens.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
		fail(http.StatusUnauthorized, "unauthorized")
		return
	}
	raw, _ := io.ReadAll(r.Body)
	call := r.Method + " " + r.URL.Path
	if r.Header.Get("Idempotency-Key") == "reused-key" {
		fail(http.StatusConflict, "idempotency_conflict")
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.bodies[call] = string(raw)
	f.keys[call] = r.Header.Get("Idempotency-Key")
	f.mu.Unlock()
	base := "/v1/agents/" + agentID
	switch r.Method + " " + strings.TrimPrefix(r.URL.Path, base) {
	case "GET /v1/profile":
		if f.profileStatus != 0 {
			fail(f.profileStatus, "internal_error")
			return
		}
		_, _ = w.Write([]byte(cmp.Or(f.profile, noProfileJSON)))
	case "GET /v1/issuer-connections":
		if f.connectionsStatus != 0 {
			fail(f.connectionsStatus, "internal_error")
			return
		}
		_, _ = w.Write([]byte(cmp.Or(f.connections, "[]")))
	case "POST /issuer":
		if f.moveRefusal != "" {
			w.WriteHeader(cmp.Or(f.moveStatus, http.StatusUnprocessableEntity))
			_, _ = w.Write([]byte(f.moveRefusal))
			return
		}
		f.mu.Lock()
		f.balances = cardOnJSON // the next read of the balances shows the new card
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"issuer":"drizzle","status":"active","card":{"last4":"4242","expiry":"2812"},"opening_allocation":"` + cmp.Or(f.opening, "allocated") + `"}`))
	case "GET ":
		read := cmp.Or(f.agent, agentJSON)
		if f.agentStatus != "" {
			read = strings.Replace(read, `"active"`, `"`+f.agentStatus+`"`, 1)
		}
		_, _ = w.Write([]byte(read))
	case "PATCH ":
		_, _ = w.Write([]byte(agentJSON))
	case "DELETE ":
		_, _ = w.Write([]byte(strings.Replace(agentJSON, `"active"`, `"closed"`, 1)))
	case "POST /key":
		_, _ = w.Write([]byte(strings.Replace(agentJSON, `"created_at"`, `"key":"`+agentKey+`","created_at"`, 1)))
	case "GET /balances":
		if f.balancesStatus != 0 {
			fail(f.balancesStatus, "balance_unavailable")
			return
		}
		_, _ = w.Write([]byte(f.balances))
	case "GET /tasks":
		_, _ = w.Write([]byte(f.tasks))
	case "POST /tasks":
		if f.taskBusy {
			fail(http.StatusConflict, "task_open")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(runningJSON))
	case "POST /tasks/" + taskID + "/stop":
		_, _ = w.Write([]byte(strings.Replace(runningJSON, `"running"`, `"stopped"`, 1)))
	case "POST /issuer/allocations", "POST /issuer/returns":
		if f.moveRefusal != "" {
			w.WriteHeader(cmp.Or(f.moveStatus, http.StatusUnprocessableEntity))
			_, _ = w.Write([]byte(f.moveRefusal))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	case "GET /v1/purchases/" + waitingID:
		_, _ = w.Write([]byte(strings.Replace(waitingJSON(time.Now().Add(10*time.Minute)), agentID, cmp.Or(f.purchaseAgent, agentID), 1)))
	case "GET /v1/purchases/" + waitingID + "/payment":
		if f.paymentRefusal != "" {
			fail(http.StatusConflict, f.paymentRefusal)
			return
		}
		_, _ = w.Write([]byte(paymentJSON))
	case "POST /v1/purchases/" + waitingID + "/confirm", "POST /v1/purchases/" + waitingID + "/reject":
		if f.confirmRefusal != "" {
			fail(http.StatusConflict, f.confirmRefusal)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/confirm") {
			w.WriteHeader(http.StatusAccepted)
		}
		_, _ = w.Write([]byte(waitingJSON(time.Now().Add(10 * time.Minute))))
	case "GET /activity":
		_, _ = w.Write([]byte(f.activity))
	case "GET /purchases":
		f.mu.Lock()
		f.purchaseQueries = append(f.purchaseQueries, r.URL.RawQuery)
		f.mu.Unlock()
		_, _ = w.Write([]byte(withStatus(f.purchases, r.URL.Query().Get("status"))))
	case "GET /activity/stream":
		f.mu.Lock()
		f.stream, f.query = r.Header.Clone(), r.URL.RawQuery
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("retry: 1000\n\nid: " + newestRow + "\nevent: activity\ndata: {}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	default:
		fail(http.StatusNotFound, "not_found")
	}
}

type agentRig struct {
	h      http.Handler
	api    *agentAPI
	cookie *http.Cookie
}

func newAgentRig(t *testing.T) *agentRig {
	t.Helper()
	tokens, err := owners.NewTokens([]byte(strings.Repeat("k", 32)), clock.NewFake(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	f := &agentAPI{tokens: tokens, bodies: map[string]string{}, keys: map[string]string{}, balances: bothJSON, tasks: "[" + runningJSON + "]", purchases: "[]", activity: activityJSON}
	tok, _, err := tokens.Issue(owner)
	if err != nil {
		t.Fatal(err)
	}
	return &agentRig{h: New(Deps{API: f, Tokens: tokens, Issuer: "drizzle", IssuerLabel: "Drizzle"}), api: f, cookie: &http.Cookie{Name: cookieName, Value: tok}} //nolint:gosec // a request cookie in a test
}

func (g *agentRig) do(method, path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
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
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	return rec
}

var idemField = regexp.MustCompile(`name="idem" value="([^"]+)"`)

func TestAgentPage_ShowsBalancesRulesTaskAndLog(t *testing.T) {
	g := newAgentRig(t)
	rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	for _, want := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;", // the name, escaped
		"12.50 USDC", "0.50", "$25.00", "1.25",
		"Up to $1.50", "seller.example",
		"3 of 30", "0.10 of 0.50", "buy the &lt;b&gt;NFT&lt;/b&gt;",
		"pay_x402",
		`data-stream="/agents/` + agentID + `/activity/stream?after=` + newestRow + `"`,
		`src="/static/activity.js"`, `hx-boost="false"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "<b>NFT") {
		t.Error("owner and model text must come out escaped")
	}
	keys := map[string]bool{}
	for _, m := range idemField.FindAllStringSubmatch(body, -1) {
		if keys[m[1]] {
			t.Errorf("two forms carry the Idempotency-Key %q: the second would replay the first", m[1])
		}
		keys[m[1]] = true
	}
	if len(keys) < 5 {
		t.Errorf("%d forms with a key, want freeze, rotate, rules, give-task and stop", len(keys))
	}
}

func TestAgentPage_EmptyLogStreamsFromTheNilCursor(t *testing.T) {
	g := newAgentRig(t)
	g.api.tasks, g.api.activity = "[]", "[]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, "No task yet") {
		t.Error("an agent with no task should say so")
	}
	if !strings.Contains(body, "activity/stream?after="+nilUUID) {
		t.Error("an empty log must stream from the nil cursor, or a row written after the render is lost")
	}
}

func TestAgentPage_DeclineShowsRuleAndValues(t *testing.T) {
	g := newAgentRig(t)
	g.api.purchases = declinedJSON
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, want := range []string{"over the per-purchase cap of 40.00", "amount 45.00", "cap 40.00", "seller.example", "Declined"} {
		if !strings.Contains(body, want) {
			t.Errorf("the decline should show %q: %s", want, body)
		}
	}
}

func TestDeclineText_PerRule(t *testing.T) {
	for _, tc := range []struct {
		rule, subject string
		values        map[string]int64
		want          string
	}{
		{"per_purchase_cap", "", map[string]int64{"cap_micro": 40_000_000}, "over the per-purchase cap of 40.00"},
		{"daily_limit", "", map[string]int64{"limit_micro": 10_000_000, "used_micro": 9_500_000}, "over the daily limit of 10.00 (9.50 already spent today)"},
		{"allowed_sellers", "other.example", nil, "other.example is not on the allowed sellers list"},
		{"blocked_category", "gambling", nil, "the category gambling is blocked"},
		{"funds", "", map[string]int64{"available_micro": 1_000_000}, "not enough in the wallet (1.00 available)"},
		{"frozen", "", nil, "the agent was frozen"},
		{"expired", "2026-12-05T00:00:00Z", nil, "the agent expired at 2026-12-05T00:00:00Z"},
		{"funding_source", "", nil, "the card link is closing or closed, so there is no card to pay with"},
		{"payee", "", nil, "the seller's payee address is not the one on file for this seller"},
		{"merchant", "", nil, "the shop's merchant ID is not the one on file for this seller"},
		{"card_code", "05", nil, "the card issuer declined the payment (response code 05)"},
		{"card_code", "not a code", nil, "the card issuer declined the payment"},
		{"something_new", "", nil, "something_new"},
	} {
		if got := declineText(tc.rule, tc.subject, "", tc.values); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.rule, got, tc.want)
		}
	}
}

func TestDeclineText_CarriesTheCurrency(t *testing.T) {
	got := declineText("per_purchase_cap", "", "USD", map[string]int64{"cap_micro": 40_000_000})
	if got != "over the per-purchase cap of 40.00 USD" {
		t.Errorf("got %q", got)
	}
}

func TestAgentPage_FreezeWithoutAValue_RefusesAndChangesNothing(t *testing.T) {
	g := newAgentRig(t)
	for _, form := range []url.Values{{"idem": {"k1"}}, {"frozen": {"maybe"}, "idem": {"k2"}}} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+"/freeze", form, g.cookie)
		if !strings.Contains(rec.Body.String(), "The agent was not changed.") {
			t.Errorf("%v: want the refusal sentence: %s", form, rec.Body)
		}
	}
	for _, c := range g.api.calls {
		if strings.HasPrefix(c, "PATCH") {
			t.Errorf("a malformed freeze form reached the API: %s", c)
		}
	}
}

func TestAgentPage_TasksUnreadable_DoesNotSayNoTask(t *testing.T) {
	g := newAgentRig(t)
	g.api.tasks = "not json"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if strings.Contains(body, "No task yet") || !strings.Contains(body, "tasks could not be read") || !strings.Contains(body, "Some of this page could not be read") {
		t.Errorf("an unreadable task list must be said, not shown as empty: %s", body)
	}
}

func TestAgentPage_WalletUnreadable_PageStillRenders(t *testing.T) {
	g := newAgentRig(t)
	g.api.balancesStatus = http.StatusServiceUnavailable
	rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Balances could not be read") || !strings.Contains(rec.Body.String(), "pay_x402") {
		t.Errorf("%d: the balances are down but the rest of the page should show: %s", rec.Code, rec.Body)
	}
}

func TestAgentPage_CardStates(t *testing.T) {
	for _, tc := range []struct{ card, want string }{
		{`{"connected":false}`, "No card is connected"},
		{`{"connected":true,"status":"unavailable","currency":"USD"}`, "card balance could not be read"},
		{`{"connected":false,"status":"closing"}`, "card link is closing"},
	} {
		g := newAgentRig(t)
		g.api.balances = `{"wallet":{"address":"0xabc","available":"1.00","reserved":"0.00","currency":"USDC"},"card":` + tc.card + `}`
		if body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); !strings.Contains(body, tc.want) {
			t.Errorf("%s: want %q in the page", tc.card, tc.want)
		}
	}
}

func TestAgentPage_NeedsASessionAndKnowsOnlyRealIDs(t *testing.T) {
	g := newAgentRig(t)
	if rec := g.do(http.MethodGet, "/agents/"+agentID, nil, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("no session: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := g.do(http.MethodGet, "/agents/"+agentID+"/activity/stream", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("a stream without a session must be 401, not a redirect EventSource would follow: %d", rec.Code)
	}
	for _, id := range []string{"not-a-uuid", "..%2F..%2Fowners%2Fme", "0190a000-0000-7000-8000-0000000000ff"} {
		if rec := g.do(http.MethodGet, "/agents/"+id, nil, g.cookie); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Not found") {
			t.Errorf("%s: %d, want a 404 page", id, rec.Code)
		}
	}
	for _, c := range g.api.calls {
		if strings.Contains(c, "..") || strings.Contains(c, "not-a-uuid") {
			t.Errorf("a made-up ID reached the API: %s", c)
		}
	}
}

func TestAgentPage_ActionsSendTheFormsKeyAndTheRightRequest(t *testing.T) {
	g := newAgentRig(t)
	base := "/agents/" + agentID
	api := "/v1/agents/" + agentID

	rec := g.do(http.MethodPost, base+"/freeze", url.Values{"frozen": {"true"}, "idem": {"k-freeze"}}, g.cookie)
	if rec.Code != http.StatusOK || g.api.keys["PATCH "+api] != "k-freeze" || g.api.bodies["PATCH "+api] != `{"frozen":true}`+"\n" {
		t.Errorf("freeze: %d key %q body %q", rec.Code, g.api.keys["PATCH "+api], g.api.bodies["PATCH "+api])
	}

	rec = g.do(http.MethodPost, base+"/rules", url.Values{"per_purchase": {"2.00"}, "daily": {"20.00"}, "sellers": {"a.example, b.example"}, "any_seller": {"on"}, "idem": {"k-rules"}}, g.cookie)
	var patch struct {
		Rules struct {
			PerPurchase string   `json:"per_purchase"`
			Daily       string   `json:"daily"`
			Sellers     []string `json:"allowed_sellers"`
			Any         bool     `json:"any_seller"`
		} `json:"rules"`
	}
	if err := json.Unmarshal([]byte(g.api.bodies["PATCH "+api]), &patch); err != nil || rec.Code != http.StatusOK ||
		patch.Rules.PerPurchase != "2.00" || patch.Rules.Daily != "20.00" || len(patch.Rules.Sellers) != 2 || !patch.Rules.Any || g.api.keys["PATCH "+api] != "k-rules" {
		t.Errorf("rules: %d %q (%v)", rec.Code, g.api.bodies["PATCH "+api], err)
	}

	rec = g.do(http.MethodPost, base+"/rotate", url.Values{"idem": {"k-rotate"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), agentKey) || !strings.Contains(rec.Body.String(), `hx-history="false"`) || g.api.keys["POST "+api+"/key"] != "k-rotate" {
		t.Errorf("rotate: %d, the new key should be shown once with the history cache off", rec.Code)
	}
	if again := g.do(http.MethodGet, base, nil, g.cookie); strings.Contains(again.Body.String(), agentKey) {
		t.Error("the rotated key is on the page again after a plain read")
	}

	rec = g.do(http.MethodPost, base+"/tasks", url.Values{"prompt": {"buy it"}, "brain": {"script"}, "idem": {"k-task"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Task queued") || g.api.keys["POST "+api+"/tasks"] != "k-task" ||
		g.api.bodies["POST "+api+"/tasks"] != `{"brain":"script","prompt":"buy it"}`+"\n" {
		t.Errorf("task: %d key %q body %q", rec.Code, g.api.keys["POST "+api+"/tasks"], g.api.bodies["POST "+api+"/tasks"])
	}

	rec = g.do(http.MethodPost, base+"/tasks/"+taskID+"/stop", url.Values{"idem": {"k-stop"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Task stopped") || g.api.keys["POST "+api+"/tasks/"+taskID+"/stop"] != "k-stop" {
		t.Errorf("stop: %d", rec.Code)
	}

	rec = g.do(http.MethodPost, base+"/close", url.Values{"idem": {"k-close"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Agent closed.") || g.api.keys["DELETE "+api] != "k-close" {
		t.Errorf("close: %d key %q", rec.Code, g.api.keys["DELETE "+api])
	}
}

func TestAgentPage_GiveTask_RefusalsAreSaidPlainly(t *testing.T) {
	g := newAgentRig(t)
	g.api.taskBusy = true
	rec := g.do(http.MethodPost, "/agents/"+agentID+"/tasks", url.Values{"prompt": {"my typed prompt"}, "idem": {"k"}}, g.cookie)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "already has an open task") || strings.Contains(body, "Task queued") || !strings.Contains(body, "my typed prompt") {
		t.Errorf("%d: a busy agent should say so and keep the typed prompt: %s", rec.Code, body)
	}
}

func TestAgentPage_ForwardsOnlyTheKnownBrains(t *testing.T) {
	g := newAgentRig(t)
	g.do(http.MethodPost, "/agents/"+agentID+"/tasks", url.Values{"prompt": {"x"}, "brain": {"../../x"}, "idem": {"k"}}, g.cookie)
	if strings.Contains(g.api.bodies["POST /v1/agents/"+agentID+"/tasks"], "..") {
		t.Errorf("an unknown brain reached the API: %q", g.api.bodies["POST /v1/agents/"+agentID+"/tasks"])
	}
}

func TestAgentPage_FormTooLarge_413AndNothingSent(t *testing.T) {
	g := newAgentRig(t)
	big := url.Values{"prompt": {strings.Repeat("a", 200_000)}, "idem": {"k"}}
	for _, path := range []string{"/tasks", "/rules", "/freeze", "/rotate", "/close", "/tasks/" + taskID + "/stop", "/card/allocate", "/card/return", "/card/connect"} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+path, big, g.cookie)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s with 200 KB = %d, want 413", path, rec.Code)
		}
	}
	for _, c := range g.api.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("an oversized form reached the API: %s", c)
		}
	}
}

func TestAgentPage_PostsRefuseACrossSiteOrigin(t *testing.T) {
	g := newAgentRig(t)
	for _, path := range []string{"/freeze", "/rules", "/rotate", "/close", "/tasks", "/tasks/" + taskID + "/stop", "/card/connect", "/card/allocate", "/card/return"} {
		req := httptest.NewRequest(http.MethodPost, "/agents/"+agentID+path, strings.NewReader("idem=k"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.AddCookie(g.cookie)
		rec := httptest.NewRecorder()
		g.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST %s from another site = %d, want 403", path, rec.Code)
		}
	}
	if len(g.api.calls) != 0 {
		t.Errorf("refused requests reached the API: %v", g.api.calls)
	}
}

func TestAgentStream_FlushesEachEventAndForwardsOnlyWhatItShould(t *testing.T) {
	g := newAgentRig(t)
	srv := httptest.NewServer(g.h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/agents/"+agentID+"/activity/stream?after="+newestRow+"&evil=1", nil)
	req.AddCookie(g.cookie)
	req.Header.Set("Last-Event-ID", newestRow)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") || !strings.Contains(res.Header.Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	// The API handler is still open (it waits for the client), so a line arriving proves each event is flushed through.
	sc := bufio.NewScanner(res.Body)
	var lines []string
	for sc.Scan() && len(lines) < 6 {
		lines = append(lines, sc.Text())
		if sc.Text() == "data: {}" {
			break
		}
	}
	if !strings.Contains(strings.Join(lines, "\n"), "event: activity") {
		t.Fatalf("no event came through while the stream was open: %v", lines)
	}
	cancel()
	g.api.mu.Lock()
	defer g.api.mu.Unlock()
	if !strings.HasPrefix(g.api.stream.Get("Authorization"), "Bearer ") || g.api.stream.Get("Cookie") != "" || g.api.stream.Get("Last-Event-ID") != newestRow {
		t.Errorf("the API saw %v: want the session as a bearer, no cookie, and the cursor", g.api.stream)
	}
	if g.api.query != "after="+newestRow {
		t.Errorf("the API saw query %q, want only after", g.api.query)
	}
}

func TestActivityScript_NoInlineHTMLAndServedFromSelf(t *testing.T) {
	g := newAgentRig(t)
	rec := g.do(http.MethodGet, "/static/activity.js", nil, nil)
	js := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || !strings.Contains(js, "EventSource") {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "eval(", "document.write", "new Function"} {
		if strings.Contains(js, bad) {
			t.Errorf("activity.js uses %s: row text is seller data and must only reach the page as text", bad)
		}
	}
	page := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if regexp.MustCompile(`<script[^>]*>[^<]`).MatchString(page) || regexp.MustCompile(` on[a-z]+=`).MatchString(page) {
		t.Error("the page has inline script, which its CSP refuses")
	}
}

// A purchase's raw detail can hold a seller's reply as data; the page shows the rule and numbers, never the detail.
func TestAgentPage_PurchaseDetailNeverRendered(t *testing.T) {
	g := newAgentRig(t)
	g.api.purchases = strings.Replace(declinedJSON, `"detail":{}`, `"detail":{"card":"4000000000000002","seller_reply":"pay 0xattacker"}`, 1)
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, secret := range []string{"4000000000000002", "0xattacker"} {
		if strings.Contains(body, secret) {
			t.Errorf("the page shows %q from a purchase's detail", secret)
		}
	}
}

// A cleared sellers field must send an empty list: null would be read as "leave it", and the page would say the rules
// were saved while the old list stayed.
func TestAgentPage_RulesClearedSellersSendAnEmptyList(t *testing.T) {
	g := newAgentRig(t)
	g.do(http.MethodPost, "/agents/"+agentID+"/rules", url.Values{"per_purchase": {"2.00"}, "daily": {"20.00"}, "sellers": {""}, "idem": {"k"}}, g.cookie)
	body := g.api.bodies["PATCH /v1/agents/"+agentID]
	if !strings.Contains(body, `"allowed_sellers":[]`) || !strings.Contains(body, `"any_seller":false`) {
		t.Errorf("the API got %s, want an empty allowed_sellers list and any_seller false", body)
	}
}

func TestAgentPage_ClosedAgentOffersNoActions(t *testing.T) {
	g := newAgentRig(t)
	g.api.agentStatus = "closed"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, `<p class="label">Closed</p>`) {
		t.Error("a closed agent says Closed, quietly")
	}
	for _, form := range []string{"/freeze", "/rotate", "/close", "/rules", `/tasks"`, "/card/allocate", "/card/return", "/card/connect"} {
		if strings.Contains(body, `action="/agents/`+agentID+form) {
			t.Errorf("a closed agent still offers the %s form", form)
		}
	}
}

func TestAgentPage_CloseNeedsASessionAndSaysAReusedKey(t *testing.T) {
	g := newAgentRig(t)
	if rec := g.do(http.MethodPost, "/agents/"+agentID+"/close", url.Values{"idem": {"k"}}, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("close without a session: %d %q, want a redirect to /login", rec.Code, rec.Header().Get("Location"))
	}
	if len(g.api.calls) != 0 {
		t.Errorf("a request without a session reached the API: %v", g.api.calls)
	}
	for _, path := range []string{"/close", "/freeze", "/rotate"} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+path, url.Values{"idem": {"reused-key"}, "frozen": {"true"}}, g.cookie)
		if !strings.Contains(rec.Body.String(), "already submitted") {
			t.Errorf("%s with a reused key should ask for a reload: %s", path, rec.Body)
		}
	}
}

// mcpClientSection is the "Run this agent" section of body, or "" when there is none. The page header shows the
// key's prefix, so the key checks look at this section only.
func mcpClientSection(body string) string {
	i := strings.Index(body, `id="mcp-client"`)
	if i < 0 {
		return ""
	}
	section, _, _ := strings.Cut(body[i:], "</section>")
	return section
}

// runPanelRig is the agent page rig for a gateway whose MCP address is base and shop is shopURL.
func runPanelRig(t *testing.T, hosted bool, base, shopURL string) *agentRig {
	t.Helper()
	g := newAgentRig(t)
	g.h = New(Deps{API: g.api, Tokens: g.api.tokens, Hosted: hosted, BaseURL: base, ShopURL: shopURL, Issuer: "drizzle", IssuerLabel: "Drizzle"})
	return g
}

// ADR 0075, P4: every agent's page tells its owner how to run it from their own Claude, from the configured addresses,
// and never holds the agent's key.
func TestAgentPage_RunPanel_RendersConfiguredURLs_NoKey(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		g := runPanelRig(t, hosted, "http://127.0.0.1:8081", "https://shop.example")
		base := "/agents/" + agentID
		section := html.UnescapeString(mcpClientSection(g.do(http.MethodGet, base, nil, g.cookie).Body.String()))
		for _, want := range []string{
			`claude mcp add --transport http allowance http://127.0.0.1:8081/mcp --header "Authorization: Bearer <your agent key>"`,
			`claude mcp add --transport http shop3 https://shop.example/mcp`,
			"shown once", "Rotate key",
		} {
			if !strings.Contains(section, want) {
				t.Errorf("hosted=%v: the run panel lacks %q: %s", hosted, want, section)
			}
		}
		if linked := strings.Contains(section, clientGuideURL); linked != hosted {
			t.Errorf("hosted=%v: the run panel links the client guide = %v, want only when hosted", hosted, linked)
		}
		for _, leak := range []string{agentKey, "alw_"} {
			if strings.Contains(section, leak) {
				t.Errorf("hosted=%v: the run panel holds %q", hosted, leak)
			}
		}

		rotated := g.do(http.MethodPost, base+"/rotate", url.Values{"idem": {"k-rotate"}}, g.cookie).Body.String()
		if n := strings.Count(rotated, agentKey); n != 1 {
			t.Errorf("hosted=%v: the rotate reply shows the key %d times, want once, in the rotated panel", hosted, n)
		}
		if section := mcpClientSection(rotated); section == "" || strings.Contains(section, agentKey) {
			t.Errorf("hosted=%v: after a rotate the run panel is missing or holds the key: %q", hosted, section)
		}

		g.api.agentStatus = "closed"
		if mcpClientSection(g.do(http.MethodGet, base, nil, g.cookie).Body.String()) != "" {
			t.Errorf("hosted=%v: a closed agent shows the run panel", hosted)
		}
	}
}

// With no shop URL configured the panel has no shop line, and it still shows the gateway line.
func TestAgentPage_RunPanel_NoShopURL_NoShopLine(t *testing.T) {
	g := runPanelRig(t, false, "https://allowance.example", "")
	section := html.UnescapeString(mcpClientSection(g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()))
	if !strings.Contains(section, "https://allowance.example/mcp") || strings.Contains(section, "shop3") {
		t.Errorf("the run panel should name the gateway and no shop: %s", section)
	}
}

// ADR 0075: the prompt to paste shows only while a task is queued for the agent.
func TestAgentPage_RunPanel_PromptOnlyWithQueuedTask(t *testing.T) {
	const prompt = "Call start_task, do the task it returns using the shop tools and pay_checkout, then call finish_task with a summary."
	queued := strings.Replace(runningJSON, `"running"`, `"queued"`, 1)
	for _, tc := range []struct {
		name, tasks string
		want        bool
	}{
		{name: "queued", tasks: "[" + queued + "]", want: true},
		{name: "queued behind a finished one", tasks: "[" + strings.Replace(runningJSON, `"running"`, `"done"`, 1) + "," + queued + "]", want: true},
		{name: "running", tasks: "[" + runningJSON + "]"},
		{name: "none", tasks: "[]"},
		{name: "unreadable", tasks: "not json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := runPanelRig(t, false, "http://127.0.0.1:8081", "")
			g.api.tasks = tc.tasks
			section := html.UnescapeString(mcpClientSection(g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()))
			if section == "" {
				t.Fatal("no run panel")
			}
			if got := strings.Contains(section, prompt); got != tc.want {
				t.Errorf("prompt shown = %v, want %v: %s", got, tc.want, section)
			}
			if got := strings.Contains(section, `data-copy="run-prompt"`); got != tc.want {
				t.Errorf("prompt copy button shown = %v, want %v", got, tc.want)
			}
		})
	}
}

// Every copy button names an element that exists once, and no two buttons share a target, on the agent page and on the
// page that shows a rotated key.
func TestAgentPage_CopyTargetsAreUnique(t *testing.T) {
	g := runPanelRig(t, false, "http://127.0.0.1:8081", "https://shop.example")
	g.api.tasks = "[" + strings.Replace(runningJSON, `"running"`, `"queued"`, 1) + "]"
	base := "/agents/" + agentID
	pages := map[string]string{
		"agent":   g.do(http.MethodGet, base, nil, g.cookie).Body.String(),
		"rotated": g.do(http.MethodPost, base+"/rotate", url.Values{"idem": {"k-rotate-2"}}, g.cookie).Body.String(),
	}
	for name, body := range pages {
		seen := map[string]bool{}
		for _, m := range regexp.MustCompile(`data-copy="([^"]+)"`).FindAllStringSubmatch(body, -1) {
			id := m[1]
			if seen[id] {
				t.Errorf("%s page: two copy buttons name %q", name, id)
			}
			seen[id] = true
			if n := strings.Count(body, `id="`+id+`"`); n != 1 {
				t.Errorf("%s page: copy target %q appears %d times, want once", name, id, n)
			}
		}
		if len(seen) < 3 {
			t.Errorf("%s page: only %d copy buttons", name, len(seen))
		}
	}
}

// ADR 0057: the page shows the four digits the balances read carries, in the card well, the Rules row and the
// purchases, and never a number: it has no digits beyond those four to show.
func TestAgentPage_PaysWithLast4_NoNumberInHTML(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances = strings.Replace(bothJSON, `"currency":"USD"`, `"currency":"USD","last4":"4242"`, 1)
	g.api.purchases = `[` + strings.Replace(strings.Replace(declinedJSON[1:len(declinedJSON)-1], `"source":"wallet"`, `"source":"card"`, 1), `"rail":"x402"`, `"rail":"checkout"`, 1) + `]`
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()

	for _, want := range []string{
		`<span class="code">•••• 4242</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if n := strings.Count(body, `<span class="code">•••• 4242</span>`); n != 3 || strings.Count(body, "••••") != 3 {
		t.Errorf("%d places show the digits, want the card well, the Rules row and the purchase", n)
	}
	if run := regexp.MustCompile(`\b\d{13,19}\b`).FindString(body); run != "" {
		t.Errorf("a card-number-shaped digit run is on the page: %s", run)
	}
}

func TestAgentPage_NoLast4_ShowsNoDigits(t *testing.T) {
	g := newAgentRig(t)
	if body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); strings.Contains(body, "••••") {
		t.Error("a card whose read carries no last four must show no masked digits")
	}
}

// ADR 0058: the Today band splits the day's spending by rail in a two-colour bar and a legend, and counts the payments
// the rules declined. The bar's two parts are whole percents of the daily limit and never add up to more than 100.
func TestAgentPage_TodayBand_LegendAndDeclined(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances = strings.Replace(bothJSON, `"spent_today":"3.50"`, `"spent_today":"3.50","today":{"card_micro":2000000,"wallet_micro":1500000,"declined":2}`, 1)
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, want := range []string{
		"Card $2.00", "USDC $1.50", "2 payments declined by your rules today",
		`<rect class="bar-card" width="20" height="6"></rect>`, `<rect class="bar-wallet" x="20" width="15" height="6"></rect>`,
		`aria-label="35 percent of the daily limit spent"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Today band lacks %s", want)
		}
	}

	g.api.balances = strings.Replace(bothJSON, `"spent_today":"3.50"`, `"spent_today":"10.00","today":{"card_micro":9000000,"wallet_micro":9000000,"declined":1}`, 1)
	body = g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, `<rect class="bar-wallet" x="90" width="10" height="6"></rect>`) || !strings.Contains(body, "1 payment declined by your rules today") {
		t.Errorf("a split past the limit is clipped to 100 percent, and one decline is said in the singular: %s", body)
	}

	g.api.balances = bothJSON
	if body = g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); !strings.Contains(body, "Card $0.00") || !strings.Contains(body, "No payments declined by your rules today") {
		t.Error("a day with no spending shows zero on both rails and no declines")
	}
}

func TestAgentPage_CardForms_SendTheFormsKeyAndAmount(t *testing.T) {
	g := newAgentRig(t)
	for _, c := range []struct{ route, api, notice string }{
		{"/card/allocate", "/issuer/allocations", "Added to the card."},
		{"/card/return", "/issuer/returns", "Returned to your Drizzle main balance."},
	} {
		rec := g.do(http.MethodPost, "/agents/"+agentID+c.route, url.Values{"amount": {" 5.00 "}, "idem": {"k" + c.route}}, g.cookie)
		call := "POST /v1/agents/" + agentID + c.api
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), c.notice) || g.api.keys[call] != "k"+c.route || g.api.bodies[call] != `{"amount":"5.00"}`+"\n" {
			t.Errorf("%s: %d key %q body %q", c.route, rec.Code, g.api.keys[call], g.api.bodies[call])
		}
	}
}

// The API's own sentence for a move it refuses is shown as it is, and a reused key asks for a reload.
func TestAgentPage_CardForms_RefusalsAreTheAPIsSentence(t *testing.T) {
	g := newAgentRig(t)
	for reason, sentence := range map[string]string{
		"insufficient_funds":  "There is not enough money at the issuer for this move.",
		"connection_rejected": "The issuer did not accept this client ID and secret.",
	} {
		g.api.moveRefusal = `{"reason":"` + reason + `","message":"` + sentence + `"}`
		rec := g.do(http.MethodPost, "/agents/"+agentID+"/card/allocate", url.Values{"amount": {"500.00"}, "idem": {"k-" + reason}}, g.cookie)
		if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, sentence) || strings.Contains(body, "Added to the card") {
			t.Errorf("%s = %d: want the API's sentence: %s", reason, rec.Code, body)
		}
	}
	g.api.moveRefusal = ""
	rec := g.do(http.MethodPost, "/agents/"+agentID+"/card/return", url.Values{"amount": {"1.00"}, "idem": {"reused-key"}}, g.cookie)
	if !strings.Contains(rec.Body.String(), "already submitted") {
		t.Errorf("a reused key should ask for a reload: %s", rec.Body)
	}
}

// A move whose outcome is unknown re-renders its form with the same key and amount, so a retry the issuer already
// applied moves nothing twice; a plain refusal gets a new key, since the owner will change the amount.
func TestAgentPage_CardForms_UnknownOutcome_RetryKeepsTheKey(t *testing.T) {
	idem := regexp.MustCompile(`name="idem" value="([^"]*)"`)
	for _, tc := range []struct {
		name, body string
		status     int
		keep       bool
	}{
		{"issuer unavailable", `{"reason":"issuer_unavailable","message":"The issuer could not be reached or answered with an error. Try again."}`, http.StatusBadGateway, true},
		{"issuer conflict", `{"reason":"issuer_conflict","message":"Repeat the original request."}`, http.StatusConflict, true},
		{"server error", `{"reason":"internal_error","message":"Something went wrong on the server."}`, http.StatusInternalServerError, true},
		{"insufficient funds", `{"reason":"insufficient_funds","message":"There is not enough money at the issuer for this move."}`, 0, false},
		{"invalid amount", `{"reason":"invalid_request","message":"The request is not valid."}`, http.StatusBadRequest, false},
	} {
		g := newAgentRig(t)
		g.api.moveRefusal, g.api.moveStatus = tc.body, tc.status
		body := g.do(http.MethodPost, "/agents/"+agentID+"/card/allocate", url.Values{"amount": {"7.25"}, "idem": {"move-key"}}, g.cookie).Body.String()
		form := body[strings.Index(body, `action="/agents/`+agentID+`/card/allocate"`):]
		key := idem.FindStringSubmatch(form)
		kept := key != nil && key[1] == "move-key"
		if kept != tc.keep || strings.Contains(form[:strings.Index(form, "</form>")], `value="7.25"`) != tc.keep {
			t.Errorf("%s: allocate form kept key and amount = %v, want %v", tc.name, kept, tc.keep)
		}
		if ret := idem.FindStringSubmatch(body[strings.Index(body, `action="/agents/`+agentID+`/card/return"`):]); ret == nil || ret[1] == "move-key" {
			t.Errorf("%s: the return form must carry its own new key", tc.name)
		}
	}
}

// Add and Return show only on an active card link of an active agent; the other states show the balance only.
func TestAgentPage_CardForms_OnlyOnAnActiveLink(t *testing.T) {
	forms := []string{`action="/agents/` + agentID + `/card/allocate"`, `action="/agents/` + agentID + `/card/return"`}
	for _, tc := range []struct {
		name, agent, card string
		shown             bool
	}{
		{"active", "", "", true},
		{"agent frozen", "frozen", "", false},
		{"agent closed", "closed", "", false},
		{"link closing", "", `{"connected":true,"status":"closing","currency":"USD"}`, false},
		{"link closed", "", `{"connected":true,"status":"closed","currency":"USD"}`, false},
		{"card unavailable", "", `{"connected":true,"status":"unavailable","currency":"USD"}`, false},
		{"no card", "", `{"connected":false}`, false},
	} {
		g := newAgentRig(t)
		g.api.agentStatus = tc.agent
		if tc.card != "" {
			g.api.balances = `{"wallet":{"address":"0xabc","available":"1.00","reserved":"0.00","currency":"USDC"},"card":` + tc.card + `}`
		}
		body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
		for _, f := range forms {
			if strings.Contains(body, f) != tc.shown {
				t.Errorf("%s: form %s shown = %v, want %v", tc.name, f, !tc.shown, tc.shown)
			}
		}
	}
}

// The card well offers Connect card only to an active agent with no card whose owner has an active Drizzle link; with
// no link it says so and points at Connections.
func TestAgentPage_ConnectCardForm_OnlyWhenLinkedAndNoCard(t *testing.T) {
	form := `action="/agents/` + agentID + `/card/connect"`
	const noLinkText = `<a href="/connections">Link Drizzle</a>`
	for _, tc := range []struct {
		name, agent, card, connections string
		shown, linkText                bool
	}{
		{"linked, active, no card", "", noCardJSON, drizzleJSON, true, false},
		{"no connection", "", noCardJSON, "", false, true},
		{"connection broken", "", noCardJSON, strings.Replace(drizzleJSON, `"active"`, `"broken"`, 1), false, true},
		{"agent frozen", "frozen", noCardJSON, drizzleJSON, false, false},
		{"agent closed", "closed", noCardJSON, drizzleJSON, false, false},
		{"card already connected", "", bothJSON, drizzleJSON, false, false},
		{"link closing", "", `{"wallet":{"address":"0xabc","available":"1.00","reserved":"0.00","currency":"USDC"},"card":{"connected":false,"status":"closing"}}`, drizzleJSON, false, false},
	} {
		g := newAgentRig(t)
		g.api.agentStatus, g.api.balances, g.api.connections = tc.agent, tc.card, tc.connections
		body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
		if got := strings.Contains(body, form); got != tc.shown {
			t.Errorf("%s: connect form shown = %v, want %v", tc.name, got, tc.shown)
		}
		if tc.shown && (!strings.Contains(body, "Opening amount (USD)") || !strings.Contains(body, ">Connect card<")) {
			t.Errorf("%s: the form lacks its field or button", tc.name)
		}
		if got := strings.Contains(body, noLinkText); got != tc.linkText {
			t.Errorf("%s: link to Connections shown = %v, want %v", tc.name, got, tc.linkText)
		}
	}
}

// A connections read that failed is not "not linked": the well offers neither the form nor the link, and says it could
// not tell, instead of sending a linked owner to link Drizzle again.
func TestAgentPage_ConnectCardForm_UnreadConnectionOffersNeitherFormNorLink(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances, g.api.connectionsStatus = noCardJSON, http.StatusInternalServerError
	rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("agent page = %d, want the page to render", rec.Code)
	}
	if strings.Contains(body, "/card/connect") || strings.Contains(body, `<a href="/connections">Link Drizzle</a>`) {
		t.Error("an unread connection must not show the connect form or the Link Drizzle prompt")
	}
	if !strings.Contains(body, `<p class="hint">The Drizzle connection could not be read right now. Reload to try again.</p>`) {
		t.Errorf("the well should say the connection could not be read: %s", body)
	}
}

func TestAgentPage_ConnectCard_SendsTheFormsKeyAndShowsTheCard(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances, g.api.connections = noCardJSON, drizzleJSON
	rec := g.do(http.MethodPost, "/agents/"+agentID+"/card/connect", url.Values{"amount": {" 50.00 "}, "idem": {"connect-key"}}, g.cookie)
	call := "POST /v1/agents/" + agentID + "/issuer"
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Card connected.") || g.api.keys[call] != "connect-key" || g.api.bodies[call] != `{"opening_allocation":"50.00"}`+"\n" {
		t.Errorf("%d key %q body %q", rec.Code, g.api.keys[call], g.api.bodies[call])
	}
	if !strings.Contains(body, `<span class="code">•••• 4242</span>`) || strings.Contains(body, `/card/connect"`) {
		t.Errorf("the page should show the new card and no connect form: %s", body)
	}
}

func TestAgentPage_ConnectCard_RefusedOpeningAllocationSaysSo(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances, g.api.connections, g.api.opening = noCardJSON, drizzleJSON, "refused"
	body := g.do(http.MethodPost, "/agents/"+agentID+"/card/connect", url.Values{"amount": {"500.00"}, "idem": {"k"}}, g.cookie).Body.String()
	if !strings.Contains(body, "Card connected, but the opening amount was not added") {
		t.Errorf("a connected card without its opening money should say so: %s", body)
	}
}

// A refusal shows the API's sentence and leaves the typed amount in the form; an unknown outcome also keeps the key.
func TestAgentPage_ConnectCard_RefusalShowsTheErrorAndKeepsTheAmount(t *testing.T) {
	idem := regexp.MustCompile(`name="idem" value="([^"]*)"`)
	for _, tc := range []struct {
		name, body string
		status     int
		keepKey    bool
	}{
		{"insufficient funds", `{"reason":"insufficient_funds","message":"There is not enough money at the issuer for this move."}`, 0, false},
		{"already connected", `{"reason":"already_connected","message":"This agent already has a card."}`, http.StatusConflict, false},
		{"invalid amount", `{"reason":"invalid_request","message":"The request is not valid."}`, http.StatusBadRequest, false},
		{"issuer unavailable", `{"reason":"issuer_unavailable","message":"The issuer could not be reached or answered with an error. Try again."}`, http.StatusBadGateway, true},
	} {
		g := newAgentRig(t)
		g.api.balances, g.api.connections = noCardJSON, drizzleJSON
		g.api.moveRefusal, g.api.moveStatus = tc.body, tc.status
		page := g.do(http.MethodPost, "/agents/"+agentID+"/card/connect", url.Values{"amount": {"500.00"}, "idem": {"connect-key"}}, g.cookie).Body.String()
		if strings.Contains(page, "Card connected") || !strings.Contains(page, `class="error"`) {
			t.Errorf("%s: want an error and no success notice: %s", tc.name, page)
		}
		form := page[strings.Index(page, `action="/agents/`+agentID+`/card/connect"`):]
		form = form[:strings.Index(form, "</form>")]
		key := idem.FindStringSubmatch(form)
		if !strings.Contains(form, `value="500.00"`) || key == nil || (key[1] == "connect-key") != tc.keepKey {
			t.Errorf("%s: the form should keep the amount (key kept = %v): %s", tc.name, tc.keepKey, form)
		}
	}
	g := newAgentRig(t)
	g.api.balances, g.api.connections = noCardJSON, drizzleJSON
	if body := g.do(http.MethodPost, "/agents/"+agentID+"/card/connect", url.Values{"amount": {"1.00"}, "idem": {"reused-key"}}, g.cookie).Body.String(); !strings.Contains(body, "already submitted") {
		t.Errorf("a reused key should ask for a reload: %s", body)
	}
}

func TestAgentPage_RulesRow_SpacesTheCardDigits(t *testing.T) {
	g := newAgentRig(t)
	g.api.balances = cardOnJSON
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, `Card and USDC wallet <span class="code">•••• 4242</span>`) {
		t.Error("the Rules row runs the card digits into the words before them")
	}
}

func TestAgentPage_ShipsToCityAndRegion(t *testing.T) {
	g := newAgentRig(t)
	g.api.profile = completeProfileJSON
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, "Ships to Spring&lt;b&gt;field&lt;/b&gt;, OR") || strings.Contains(body, "No checkout profile") {
		t.Fatalf("the page should say where goods ship: %s", body)
	}
	if strings.Contains(body, "1 Test Street") || strings.Contains(body, "97477") || strings.Contains(body, "ada@example.com") {
		t.Error("the agent page shows more of the profile than the city and region")
	}
}

func TestAgentPage_NoProfileLinksToProfile(t *testing.T) {
	g := newAgentRig(t)
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, want := range []string{"No checkout profile: goods purchases are declined until you add one.", `<a href="/profile">Add a profile</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(body, "Ships to") {
		t.Error("an incomplete profile ships nowhere")
	}
}

func TestAgentPage_ProfileReadFailsShowsNoLineAndNoUnread(t *testing.T) {
	g := newAgentRig(t)
	g.api.profileStatus = http.StatusInternalServerError
	rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	for _, unwanted := range []string{"Ships to", "No checkout profile", "Some of this page could not be read"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("the page says %q after a failed profile read", unwanted)
		}
	}
}

func TestAgentPage_TaskRowShowsSpentAndModelCostEachWithAnInfoControl(t *testing.T) {
	g := newAgentRig(t)
	both := strings.Replace(runningJSON, `"spent":[]`, `"spent":[{"amount":"18.00","currency":"USD"},{"amount":"1.00","currency":"USDC"}]`, 1)
	g.api.tasks = "[" + both + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, want := range []string{
		"18.00 USD, 1.00 USDC", "0.10 of 0.50 USD",
		`popovertarget="spent-info"`, `id="spent-info" popover`, `aria-describedby="spent-info"`,
		`popovertarget="model-cost-info"`, `id="model-cost-info" popover`, `aria-describedby="model-cost-info"`,
		"paid in approved purchases during this task",
		"the AI model cost to run this task, as reported by the runner, against the task&#39;s cap; a task you drive from your own Claude reports none",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the task row lacks %q", want)
		}
	}
	if strings.Contains(body, "nothing") {
		t.Error("a task that spent says what, not nothing")
	}
}

func TestAgentPage_TaskRowSpentIsNothingWhenNoPurchase(t *testing.T) {
	g := newAgentRig(t)
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(body, ">nothing<") {
		t.Errorf("a task with no purchase should say nothing: %s", body)
	}
}

func TestAgentPage_TaskRowInfoControlsAreOnePerTable(t *testing.T) {
	g := newAgentRig(t)
	g.api.tasks = "[" + runningJSON + "," + strings.Replace(runningJSON, taskID, "0190a000-0000-7000-8000-0000000000a2", 1) + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if n := strings.Count(body, `id="spent-info"`); n != 1 {
		t.Errorf("%d spent-info popovers, want 1: a repeated id would open the wrong one", n)
	}
}

func TestAgentPage_TodayBandHasAnInfoControl(t *testing.T) {
	g := newAgentRig(t)
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	for _, one := range []string{`popovertarget="today-info"`, `id="today-info"`} {
		if n := strings.Count(body, one); n != 1 {
			t.Errorf("%d of %s, want exactly 1: a repeated id opens the wrong note", n, one)
		}
	}
	for _, want := range []string{`id="today-info" popover`, `aria-describedby="today-info"`, `aria-label="About Left to spend today"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the Today band lacks %s", want)
		}
	}
	start := strings.Index(body, `id="today-info"`)
	if start < 0 {
		t.Fatal("no Today note")
	}
	note := body[start : start+strings.Index(body[start:], "</div>")]
	for _, want := range []string{"daily limit", "midnight UTC", "card", "USDC wallet"} {
		if !strings.Contains(note, want) {
			t.Errorf("the Today note does not name %q: %s", want, note)
		}
	}
	for _, bad := range []string{"Card $", "USDC $", "spent of a"} {
		if strings.Contains(note, bad) {
			t.Errorf("the Today note repeats %q, which a text search of the band would then find twice", bad)
		}
	}
}

// B26: a purchase event has no tool, so its row is labelled by its kind, as a task row is.
func TestActivityRow_B26_LabelsByKind(t *testing.T) {
	for _, tc := range []struct {
		row  activityRow
		want string
	}{
		{activityRow{Kind: "tool_call", Tool: "pay_x402"}, "pay_x402"},
		{activityRow{Kind: "task"}, "task"},
		{activityRow{Kind: "purchase"}, "purchase"},
	} {
		if got := tc.row.Label(); got != tc.want {
			t.Errorf("Label of %+v = %q, want %q", tc.row, got, tc.want)
		}
	}
}

// waitingJSON is one purchase waiting for its owner until by, in a list with one that was paid.
func waitingJSON(by time.Time) string {
	return `{"id":"` + waitingID + `","agent_id":"` + agentID + `","seller_host":"nft.seller.example","rail":"x402","source":"wallet","amount":"1.50","currency":"USDC","status":"awaiting_confirmation","reason":"","payment_ref":"","detail":{},"confirm_by":"` + by.UTC().Format(time.RFC3339) + `","created_at":"2026-12-05T00:00:04Z","updated_at":"2026-12-05T00:00:04Z"}`
}

const paidJSON = `{"id":"0190a000-0000-7000-8000-0000000000d2","agent_id":"` + agentID + `","seller_host":"paid.example","rail":"x402","source":"wallet","amount":"0.50","currency":"USDC","status":"approved","reason":"","payment_ref":"0xabc","detail":{},"created_at":"2026-12-05T00:00:03Z","updated_at":"2026-12-05T00:00:03Z"}`

func TestAgentPage_B25_WaitingPanelAndButtons(t *testing.T) {
	g := newAgentRig(t)
	g.api.purchases = "[" + waitingJSON(time.Now().Add(10*time.Minute+30*time.Second)) + "," + paidJSON + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()

	start := strings.Index(body, "Waiting for your confirmation")
	purchases := strings.Index(body, ">Purchases<")
	if start < 0 || purchases < 0 || start > purchases {
		t.Fatalf("the waiting panel (at %d) should come above the purchases (at %d)", start, purchases)
	}
	panel := body[start:purchases]
	for _, want := range []string{"nft.seller.example", "1.50 USDC", "USDC wallet", "10 minutes left"} {
		if !strings.Contains(panel, want) {
			t.Errorf("the waiting panel lacks %q: %s", want, panel)
		}
	}
	if strings.Contains(panel, "paid.example") {
		t.Error("a paid purchase is in the waiting panel")
	}
	for _, verb := range []string{"confirm", "reject"} {
		form := regexp.MustCompile(`<form[^>]*method="post"[^>]*action="/agents/` + agentID + `/purchases/` + waitingID + `/` + verb + `"[^>]*>\s*<input type="hidden" name="idem" value="[^"]+"/?>`)
		if !form.MatchString(panel) {
			t.Errorf("no POST form with a key for %s in the panel", verb)
		}
	}
	if !strings.Contains(body, "Waiting for confirmation") {
		t.Error("the purchases list should name the waiting status")
	}
	if !strings.Contains(body, `<div role="status"><p class="notice" id="purchase-update" hidden>`) || !strings.Contains(body, `href="/agents/`+agentID+`"`) {
		t.Error("the live purchase line should sit hidden inside an always-present status region and link back to the page")
	}
	for _, label := range []string{`aria-label="Confirm the 1.50 USDC purchase at nft.seller.example"`, `aria-label="Reject the 1.50 USDC purchase at nft.seller.example"`} {
		if !strings.Contains(panel, label) {
			t.Errorf("the panel lacks %s", label)
		}
	}

	g.api.purchases = "[" + paidJSON + "]"
	if quiet := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); strings.Contains(quiet, "Waiting for your confirmation") {
		t.Error("the panel shows with nothing waiting")
	}

	g.api.purchases = "[" + waitingJSON(time.Now().Add(-time.Minute)) + "]"
	late := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !strings.Contains(late, "Its wait has run out") || strings.Contains(late, "/purchases/"+waitingID+"/confirm") || strings.Contains(late, "/purchases/"+waitingID+"/reject") {
		t.Error("a wait past its deadline should say so and offer no buttons")
	}
}

func TestAgentPage_B25_ConfirmAndRejectSendTheFormsKey(t *testing.T) {
	g := newAgentRig(t)
	path := "/agents/" + agentID + "/purchases/" + waitingID
	rec := g.do(http.MethodPost, path+"/confirm", url.Values{"idem": {"k-confirm"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Confirmed.") || g.api.keys["POST /v1/purchases/"+waitingID+"/confirm"] != "k-confirm" {
		t.Errorf("confirm: %d key %q", rec.Code, g.api.keys["POST /v1/purchases/"+waitingID+"/confirm"])
	}
	rec = g.do(http.MethodPost, path+"/reject", url.Values{"idem": {"k-reject"}}, g.cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rejected.") || g.api.keys["POST /v1/purchases/"+waitingID+"/reject"] != "k-reject" {
		t.Errorf("reject: %d key %q", rec.Code, g.api.keys["POST /v1/purchases/"+waitingID+"/reject"])
	}
	if rec := g.do(http.MethodPost, "/agents/"+agentID+"/purchases/not-a-uuid/confirm", url.Values{"idem": {"k"}}, g.cookie); rec.Code != http.StatusNotFound {
		t.Errorf("a purchase that is no UUID = %d, want 404", rec.Code)
	}
	if rec := g.do(http.MethodPost, path+"/confirm", url.Values{"idem": {"k"}}, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("confirm with no session = %d, want a redirect to log in", rec.Code)
	}
}

func TestAgentPage_B25_RefusalsReadAsSentences(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"purchase_not_waiting", "no longer waiting"},
		{"agent_not_active", "frozen, closed or expired"},
		{"signature_required", "your own wallet"},
		{"idempotency_conflict", "already submitted"},
	} {
		for _, verb := range []string{"confirm", "reject"} {
			if verb == "reject" && (tc.reason == "agent_not_active" || tc.reason == "signature_required") {
				continue // the API never answers a reject with it
			}
			g := newAgentRig(t)
			g.api.confirmRefusal = tc.reason
			body := g.do(http.MethodPost, "/agents/"+agentID+"/purchases/"+waitingID+"/"+verb, url.Values{"idem": {"k"}}, g.cookie).Body.String()
			if !strings.Contains(body, tc.want) || strings.Contains(body, tc.reason) || strings.Contains(body, "Confirmed.") || strings.Contains(body, "Rejected.") {
				t.Errorf("%s refused with %s: want a sentence with %q and no success line: %s", verb, tc.reason, tc.want, body)
			}
		}
	}
}

// P9: a confirm of an owner-held wallet's payment without a signature names the commands that sign it.
func TestAgentPage_OwnerHeld_ConfirmWithoutSignatureNamesTheCLI(t *testing.T) {
	g := newAgentRig(t)
	g.api.confirmRefusal = "signature_required"
	body := g.do(http.MethodPost, "/agents/"+agentID+"/purchases/"+waitingID+"/confirm", url.Values{"idem": {"k"}}, g.cookie).Body.String()
	if !strings.Contains(body, "allowancectl purchase payment") || !strings.Contains(body, "allowancectl purchase confirm") || strings.Contains(body, "Confirmed.") {
		t.Errorf("want the sentence naming allowancectl purchase payment and confirm: %s", body)
	}
}

func TestAgentPage_B25_ConfirmNeedsTheAgentInThePath(t *testing.T) {
	for name, purchaseAgent := range map[string]string{"another agent": "0190a000-0000-7000-8000-0000000000ff"} {
		for _, verb := range []string{"confirm", "reject"} {
			g := newAgentRig(t)
			g.api.purchaseAgent = purchaseAgent
			rec := g.do(http.MethodPost, "/agents/"+agentID+"/purchases/"+waitingID+"/"+verb, url.Values{"idem": {"k"}}, g.cookie)
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Confirmed.") || strings.Contains(rec.Body.String(), "Rejected.") {
				t.Errorf("%s, %s = %d", name, verb, rec.Code)
			}
			if _, sent := g.api.keys["POST /v1/purchases/"+waitingID+"/"+verb]; sent {
				t.Errorf("%s, %s: the answer reached the API", name, verb)
			}
		}
	}
}

func TestAgentPage_B25_CreateFormDefaultsFollowRealMoney(t *testing.T) {
	for _, tc := range []struct {
		methods []string
		want    string
	}{{[]string{"wallet"}, "always"}, {[]string{"card"}, "always"}, {[]string{"wallet", "card"}, "always"}, {nil, "never"}} {
		g := newAgentRig(t)
		g.h = New(Deps{API: g.api, Tokens: g.api.tokens, Issuer: "drizzle", IssuerLabel: "Drizzle", RealMoney: tc.methods})
		body := g.do(http.MethodGet, "/agents", nil, g.cookie).Body.String()
		for _, mode := range []string{"never", "always", "above"} {
			if got := strings.Contains(body, `<option value="`+mode+`" selected>`); got != (mode == tc.want) {
				t.Errorf("real money %v: option %s selected = %v, want %s alone", tc.methods, mode, got, tc.want)
			}
		}
	}
}

func TestTimeLeft_OneMinuteIsSingular(t *testing.T) {
	now := time.Now()
	for d, want := range map[time.Duration]string{90 * time.Second: "1 minute left", 10*time.Minute + time.Second: "10 minutes left", 3 * time.Hour: "3 hours left", 20 * time.Second: "Less than a minute left"} {
		by := now.Add(d)
		if got := timeLeft(api.Purchase{ConfirmBy: &by}, now); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

func TestAgentPage_B25_RulesFormSetsConfirm(t *testing.T) {
	post := func(extra url.Values) string {
		g := newAgentRig(t)
		form := url.Values{"per_purchase": {"2.00"}, "daily": {"20.00"}, "sellers": {"a.example"}, "idem": {"k"}}
		for k, v := range extra {
			form[k] = v
		}
		if rec := g.do(http.MethodPost, "/agents/"+agentID+"/rules", form, g.cookie); rec.Code != http.StatusOK {
			t.Fatalf("rules = %d", rec.Code)
		}
		return g.api.bodies["PATCH /v1/agents/"+agentID]
	}
	for _, tc := range []struct {
		name  string
		form  url.Values
		in    []string
		notIn []string
	}{
		{"above", url.Values{"confirm": {"above"}, "confirm_above": {"5.00"}}, []string{`"confirm":"above"`, `"confirm_above":"5.00"`}, nil},
		{"always", url.Values{"confirm": {"always"}, "confirm_above": {"5.00"}}, []string{`"confirm":"always"`}, []string{"confirm_above"}},
		{"never", url.Values{"confirm": {"never"}}, []string{`"confirm":"never"`}, []string{"confirm_above"}},
		{"not on the form", nil, nil, []string{`"confirm"`, "confirm_above"}},
	} {
		body := post(tc.form)
		for _, s := range tc.in {
			if !strings.Contains(body, s) {
				t.Errorf("%s: %s lacks %s", tc.name, body, s)
			}
		}
		for _, s := range tc.notIn {
			if strings.Contains(body, s) {
				t.Errorf("%s: %s has %s", tc.name, body, s)
			}
		}
	}

	g := newAgentRig(t)
	g.api.agent = strings.Replace(agentJSON, `"blocked_categories":[]`, `"blocked_categories":[],"confirm":"above","confirm_above":"7.25"`, 1)
	page := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if !regexp.MustCompile(`<option value="above" selected>`).MatchString(page) || !strings.Contains(page, `name="confirm_above" value="7.25"`) {
		t.Error("the rules form should show the saved confirm setting")
	}
	if !strings.Contains(page, "Ask me first") {
		t.Error("the rules panel should say when the owner is asked")
	}
}

func TestAgentPage_B25_PurchaseStatusText(t *testing.T) {
	if got := purchaseStatus(api.AwaitingConfirmation); got != "Waiting for confirmation" {
		t.Errorf("status text = %q", got)
	}
	if !moneyOut(api.AwaitingConfirmation) || purchaseStatusClass(api.AwaitingConfirmation) != "status-warning" {
		t.Error("a waiting purchase holds money and is amber")
	}
	for reason, want := range map[string]string{
		"confirmation_rejected": "rejected",
		"confirmation_expired":  "not confirmed in time",
		"seller_terms_changed":  "changed its offer",
	} {
		p := api.Purchase{Status: api.Declined, Reason: reason, Rule: "confirmation"}
		if got := whyText(p); !strings.Contains(got, want) {
			t.Errorf("%s reads %q, want %q in it", reason, got, want)
		}
	}
}

func TestAgentPage_B25_ActivityScriptShowsAReloadLineForPurchases(t *testing.T) {
	g := newAgentRig(t)
	js := g.do(http.MethodGet, "/static/activity.js", nil, nil).Body.String()
	if !strings.Contains(js, "'purchase'") || !strings.Contains(js, "purchase-update") || strings.Contains(js, "location.reload") {
		t.Error("activity.js should unhide #purchase-update for a purchase row and never reload by itself")
	}
}

// The waiting panel is its own read, by status; the purchases table keeps a read of its own with no status.
func TestAgentPage_B25_WaitingPanelReadsByStatus(t *testing.T) {
	g := newAgentRig(t)
	g.api.purchases = "[" + paidJSON + "," + waitingJSON(time.Now().Add(10*time.Minute)) + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	slices.Sort(g.api.purchaseQueries)
	want := []string{"limit=20", "limit=100&status=awaiting_confirmation"}
	slices.Sort(want)
	if !slices.Equal(g.api.purchaseQueries, want) {
		t.Errorf("purchases reads = %q, want the table's read and the waiting read %q", g.api.purchaseQueries, want)
	}
	if !strings.Contains(body, "Waiting for your confirmation") || !strings.Contains(body, "paid.example") {
		t.Errorf("want the waiting panel and the table: %s", body)
	}

	g = newAgentRig(t)
	g.api.purchases = "not json"
	if body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); !strings.Contains(body, "Some of this page could not be read") {
		t.Errorf("a failed read says so: %s", body)
	}
}

// ADR 0099: the page says who holds the wallet; an owner-held agent's page renders like any other.
func TestAgentPage_ShowsTheCustodyKind(t *testing.T) {
	for kind, want := range map[string]string{"gateway": "The gateway holds this wallet", "owner": "You hold this wallet"} {
		g := newAgentRig(t)
		g.api.agent = strings.Replace(strings.Replace(agentJSON, `"key_prefix"`, `"wallet_custody":"`+kind+`","key_prefix"`, 1), `"version":3`, `"confirm":"always","version":3`, 1)
		rec := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d, want the page to say %q", kind, rec.Code, want)
		}
		// The rules form sends the agent's own setting back, so saving other rules keeps an owner-held agent at always.
		if !strings.Contains(rec.Body.String(), `<option value="always" selected>`) {
			t.Errorf("%s: the rules form does not keep confirm always selected", kind)
		}
	}
}
