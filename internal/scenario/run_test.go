package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/api"
)

type payIn struct {
	URL       string `json:"url"`
	RequestID string `json:"request_id"`
}

type payOut struct {
	Status     string `json:"status"`
	PaymentRef string `json:"payment_ref,omitempty"`
	OrderID    string `json:"order_id,omitempty"`
}

type checkoutIn struct {
	ShopURL           string `json:"shop_url"`
	CheckoutSessionID string `json:"checkout_session_id"`
}

// fakeGateway serves the few owner routes, one MCP tool and a JSON-RPC node, and records what the runner did.
type fakeGateway struct {
	*httptest.Server
	mu       sync.Mutex
	created  []string // agent names
	patched  int
	minted   int
	payAuth  []string
	payCalls atomic.Int32
	// failCreateAt makes the nth agent creation answer 500; 0 means never.
	failCreateAt int
	// stateful makes /mcp hand out sessions, so closing one shows up as a DELETE.
	stateful bool
	deletes  atomic.Int32
	// issuerCalls records the issuer routes: method, path and, for a connect or a link, the body.
	issuerCalls []string
	// traceparents is the traceparent header of every request to /mcp that carried one.
	traceparents []string
	// profiles records each PUT /v1/profile body.
	profiles []api.ProfileInput
}

func (g *fakeGateway) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.issuerCalls = append(g.issuerCalls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
}

func newFakeGateway(t *testing.T, opts ...func(*fakeGateway)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{}
	for _, o := range opts {
		o(g)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/owners", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"email_taken"}`))
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"t","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("PUT /v1/profile", func(w http.ResponseWriter, r *http.Request) {
		var in api.ProfileInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		g.profiles = append(g.profiles, in)
		g.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.mu.Lock()
		g.created = append(g.created, in.Name)
		n := len(g.created)
		g.mu.Unlock()
		if n == g.failCreateAt {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"0190a000-0000-7000-8000-00000000000%d","key":"alw_key%d","wallet_address":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}`, n, n)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		g.patched++
		g.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	link := `{"issuer":"drizzle","status":"closed","synced":true,"card":{"last4":"0002","expiry":"3012"}}`
	for _, route := range []string{"POST /v1/agents/{id}/issuer", "DELETE /v1/agents/{id}/issuer", "POST /v1/agents/{id}/issuer/card"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			g.record(r)
			_, _ = w.Write([]byte(link))
		})
	}
	mux.HandleFunc("PUT /v1/issuer-connections/drizzle", func(w http.ResponseWriter, r *http.Request) {
		g.record(r)
		_, _ = w.Write([]byte(`{"issuer":"drizzle","status":"active"}`))
	})
	mux.HandleFunc("GET /v1/issuer-connections/drizzle", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"drizzle","status":"active"}`))
	})
	mux.HandleFunc("POST /rpc", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.Unmarshal(body, &req)
		result := any("0x" + strings.Repeat("ab", 32))
		switch req.Method {
		case "eth_accounts":
			result = []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"}
		case "eth_sendTransaction":
			g.mu.Lock()
			g.minted++
			g.mu.Unlock()
		case "eth_getTransactionReceipt":
			result = map[string]any{"status": "0x1"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	})
	server := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "v0"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "pay_x402"}, func(_ context.Context, _ *sdk.CallToolRequest, in payIn) (*sdk.CallToolResult, payOut, error) {
		g.payCalls.Add(1)
		if in.RequestID == "declined" {
			return nil, payOut{Status: "declined"}, nil
		}
		return nil, payOut{Status: "approved", PaymentRef: "0xabc"}, nil
	})
	sdk.AddTool(server, &sdk.Tool{Name: "pay_checkout"}, func(_ context.Context, _ *sdk.CallToolRequest, in checkoutIn) (*sdk.CallToolResult, payOut, error) {
		if in.CheckoutSessionID == "cs_declined" {
			return nil, payOut{Status: "declined"}, nil
		}
		return nil, payOut{Status: "approved", OrderID: "ord_" + in.CheckoutSessionID}, nil
	})
	mcpHandler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: !g.stateful, JSONResponse: true})
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			g.deletes.Add(1)
		}
		g.mu.Lock()
		g.payAuth = append(g.payAuth, r.Header.Get("Authorization"))
		if tp := r.Header.Get("traceparent"); tp != "" {
			g.traceparents = append(g.traceparents, tp)
		}
		g.mu.Unlock()
		mcpHandler.ServeHTTP(w, r)
	}))
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

type recordedFaults struct {
	calls       []string
	failUnpause int // how many Unpause calls fail before one succeeds
}

func (f *recordedFaults) Pause(_ context.Context, s string) error {
	f.calls = append(f.calls, "pause "+s)
	return nil
}
func (f *recordedFaults) Unpause(_ context.Context, s string) error {
	f.calls = append(f.calls, "unpause "+s)
	if f.failUnpause > 0 {
		f.failUnpause--
		return errors.New("docker hiccup")
	}
	return nil
}

const mockUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"

const runDoc = `
name: fake
agents:
  - id: buyer
    rules: {per_purchase: "1.50", daily: "10.00", allowed_sellers: [seller]}
    fund: "5.00"
  - id: idle
    rules: {per_purchase: "1.50", daily: "10.00"}
    frozen: true
steps:
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: r1}, expect: {status: approved, payment_ref: "<nonempty>"}}
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: r2}, times: 5, parallel: true, expect: {status: approved}}
  - {fault: {pause: anvil}}
  - {tool: pay_x402, agent: idle, args: {url: "http://seller:8080/nft/1", request_id: declined}, expect: {status: declined}}
`

func runner(g *fakeGateway, out io.Writer, f Faults) Runner {
	return Runner{Gateway: g.URL, OwnerEmail: "o@example.com", OwnerPassword: "a long enough password", RPCURL: g.URL + "/rpc", Token: mockUSDC, Faults: f, Out: out} //nolint:gosec // test value
}

func TestRun_ProvisionsAgentsThenRunsEveryStep(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(runDoc))
	if err != nil {
		t.Fatal(err)
	}
	faults := &recordedFaults{}
	var out bytes.Buffer
	if err := runner(g, &out, faults).Run(context.Background(), sc); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(g.created) != 2 || g.minted != 1 || g.patched != 1 {
		t.Errorf("created %v, minted %d, patched %d; want 2 agents, 1 mint (only the funded one), 1 freeze", g.created, g.minted, g.patched)
	}
	if got := g.payCalls.Load(); got != 7 {
		t.Errorf("%d pay calls, want 7 (1 + 5 parallel + 1)", got)
	}
	if !strings.Contains(strings.Join(g.payAuth, " "), "Bearer alw_key1") || !strings.Contains(strings.Join(g.payAuth, " "), "Bearer alw_key2") {
		t.Errorf("each agent should call with its own key, saw %v", g.payAuth)
	}
	// The scenario ends with anvil paused: the runner must not leave the stack that way.
	if strings.Join(faults.calls, ",") != "pause anvil,unpause anvil" {
		t.Errorf("faults = %v, want a pause then an unpause at the end", faults.calls)
	}
}

// ADR 0074: every scenario owner gets a complete checkout profile, so the card scenarios can buy goods.
func TestRun_ProvisionSetsTheOwnerProfile(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(runDoc))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runner(g, &out, &recordedFaults{}).Run(context.Background(), sc); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	want := api.ProfileInput{Name: "Scenario Owner", Email: "o@example.com", LineOne: "1 Test Street", City: "Springfield", Region: "OR", PostalCode: "97477", Country: "US"}
	if len(g.profiles) != 1 || g.profiles[0] != want {
		t.Fatalf("profiles %+v, want one %+v", g.profiles, want)
	}
}

func TestRun_AMismatchNamesTheStepAndStops(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(runDoc, "request_id: r1}, expect: {status: approved", "request_id: declined}, expect: {status: approved", 1)))
	if err != nil {
		t.Fatal(err)
	}
	err = runner(g, io.Discard, &recordedFaults{}).Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "step 1") {
		t.Fatalf("error = %v, want one naming step 1", err)
	}
	if got := g.payCalls.Load(); got != 1 {
		t.Errorf("%d pay calls, want the run to stop after the first", got)
	}
}

func TestRun_AFailedStepStillResumesThePausedService(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(runDoc, "request_id: declined}, expect: {status: declined", "request_id: declined}, expect: {status: approved", 1)))
	if err != nil {
		t.Fatal(err)
	}
	faults := &recordedFaults{}
	err = runner(g, io.Discard, faults).Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "step 4") {
		t.Fatalf("error = %v, want one naming step 4", err)
	}
	if strings.Join(faults.calls, ",") != "pause anvil,unpause anvil" {
		t.Errorf("faults = %v, want the pause followed by an unpause even though the step failed", faults.calls)
	}
}

func TestRun_AnUnpauseThatFailsIsRetriedAtExit(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(runDoc + "  - {fault: {unpause: anvil}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	faults := &recordedFaults{failUnpause: 1}
	if err := runner(g, io.Discard, faults).Run(context.Background(), sc); err == nil {
		t.Fatal("run succeeded although the unpause step failed")
	}
	if strings.Join(faults.calls, ",") != "pause anvil,unpause anvil,unpause anvil" {
		t.Errorf("faults = %v, want a second unpause at exit because the first failed", faults.calls)
	}
}

func TestStepDescribe_OmitsAMissingRequestID(t *testing.T) {
	if got := (Step{Tool: "get_budget"}).describe(); got != "get_budget" {
		t.Errorf("describe = %q, want just the tool", got)
	}
	if got := (Step{Tool: "pay", Args: map[string]any{"request_id": "r1"}}).describe(); got != "pay r1" {
		t.Errorf("describe = %q, want the tool and the request ID", got)
	}
}

func TestRun_ProvisioningThatFailsPartwayClosesTheSessionsAlreadyOpen(t *testing.T) {
	g := newFakeGateway(t, func(g *fakeGateway) { g.failCreateAt, g.stateful = 2, true })
	sc, err := Parse([]byte(runDoc))
	if err != nil {
		t.Fatal(err)
	}
	if err := runner(g, io.Discard, &recordedFaults{}).Run(context.Background(), sc); err == nil {
		t.Fatal("run succeeded although the second agent could not be created")
	}
	if got := g.deletes.Load(); got != 1 {
		t.Errorf("%d MCP sessions closed, want the first agent's 1", got)
	}
}

// stubIssuer is an IssuerDriver in memory that records what the runner asked of it.
type stubIssuer struct {
	smoke bool
	calls []string
	main  int64
	// dayStatus is the batch status CloseDay reports, and services what TraceServices finds in a trace.
	dayStatus string
	services  []string
}

func (s *stubIssuer) Smoke() bool { return s.smoke }
func (s *stubIssuer) NewOwner(_ context.Context, micros int64) (IssuerOwner, error) {
	s.calls = append(s.calls, fmt.Sprintf("new owner %d", micros))
	s.main = micros
	return s, nil
}
func (s *stubIssuer) TrialBalance(context.Context) error {
	s.calls = append(s.calls, "trial balance")
	return nil
}
func (s *stubIssuer) Pair() (string, string) { return "client-1", "stub-secret" }
func (s *stubIssuer) NewPair(context.Context) error {
	s.calls = append(s.calls, "new pair")
	return nil
}
func (s *stubIssuer) Revoke(context.Context) error {
	s.calls = append(s.calls, "revoke")
	return nil
}
func (s *stubIssuer) SetRule(_ context.Context, agent, rule string) (bool, error) {
	s.calls = append(s.calls, "rule "+rule+" "+agent)
	return true, nil
}
func (s *stubIssuer) SetCard(_ context.Context, agent, outcome string) (bool, error) {
	s.calls = append(s.calls, "card "+outcome+" "+agent)
	return !s.smoke, nil
}
func (s *stubIssuer) MainBalance(context.Context) (int64, error) { return s.main, nil }
func (s *stubIssuer) Agent(_ context.Context, agent string) (AgentFunds, error) {
	s.calls = append(s.calls, "read agent "+agent)
	return AgentFunds{AvailableMicros: 50_000_000, PostedMicros: 15_000_000}, nil
}
func (s *stubIssuer) CloseDay(context.Context) (string, error) {
	s.calls = append(s.calls, "close day")
	return s.dayStatus, nil
}
func (s *stubIssuer) TraceServices(_ context.Context, traceID string) ([]string, error) {
	s.calls = append(s.calls, "trace "+traceID)
	return s.services, nil
}

const issuerRunDoc = `
name: issuer
issuer: {fund: "100.00"}
agents:
  - id: a
    rules: {per_purchase: "50.00", daily: "100.00"}
    card: {fake_outcome: insufficient_funds}
steps:
  - owner: {connect: a, allocation: "50.00"}
  - check: {main_balance: "100.00", connection: active}
  - {agent: a, check: {available: "50.00", held: "0.00", mode: smoke}}
  - {agent: a, check: {link: closed}}
`

func TestRun_ConnectStepCallsTheOwnerRoute(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(issuerRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	iss := &stubIssuer{}
	r := runner(g, io.Discard, nil)
	r.Issuer = iss
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	agent := "0190a000-0000-7000-8000-000000000001"
	want := []string{
		`PUT /v1/issuer-connections/drizzle {"client_id":"client-1","client_secret":"stub-secret"}`,
		`POST /v1/agents/` + agent + `/issuer {"opening_allocation":"50.00"}`,
		`POST /v1/agents/` + agent + `/issuer/card`,
		`DELETE /v1/agents/` + agent + `/issuer`,
	}
	if strings.Join(g.issuerCalls, "\n") != strings.Join(want, "\n") {
		t.Errorf("gateway calls:\n%s\nwant:\n%s", strings.Join(g.issuerCalls, "\n"), strings.Join(want, "\n"))
	}
	if got := strings.Join(iss.calls, ","); got != "new owner 100000000,card insufficient_funds "+agent {
		t.Errorf("issuer calls = %s, want the owner made, then the fake card set on the gateway's agent ID", got)
	}
}

func TestRun_SmokeOnlyCheckIsNotRunInFakeMode(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(issuerRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	iss := &stubIssuer{}
	var out bytes.Buffer
	r := runner(g, &out, nil)
	r.Issuer = iss
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(iss.calls, ","), "read agent") {
		t.Errorf("issuer calls = %v: a smoke-only check read the fake", iss.calls)
	}
	if !strings.Contains(out.String(), "smoke only") {
		t.Errorf("output does not say the check is smoke only:\n%s", out.String())
	}

	iss = &stubIssuer{smoke: true}
	r.Issuer, r.Out = iss, io.Discard
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(iss.calls, ","), "read agent") {
		t.Errorf("issuer calls = %v: against the real issuer the smoke-only check must run", iss.calls)
	}
}

func TestRun_EvidenceHoldsEveryReplyAndTheKeysMade(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(runDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, &recordedFaults{})
	r.Evidence = &Evidence{}
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if got := len(r.Evidence.Replies()); got != 7 {
		t.Errorf("%d replies, want 7 (1 + 5 parallel + 1)", got)
	}
	for _, s := range r.Evidence.Replies() {
		if !strings.Contains(s.Text, `"status"`) || !strings.Contains(s.Name, "pay_x402") {
			t.Errorf("reply %+v does not read as a pay reply", s)
		}
	}
	var keys []string
	for _, k := range r.Evidence.Known() {
		keys = append(keys, k.Label+"="+k.Value)
	}
	if strings.Join(keys, " ") != "agent key=alw_key1 agent key=alw_key2" || len(r.Evidence.AgentIDs()) != 2 {
		t.Errorf("known %v, agents %v; want both agents' keys and IDs", keys, r.Evidence.AgentIDs())
	}
}

func TestRun_EvidenceHoldsTheIssuerSecret(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(issuerRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, nil)
	r.Issuer, r.Evidence = &stubIssuer{}, &Evidence{}
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range r.Evidence.Known() {
		found = found || (k.Label == "issuer secret" && k.Value == "stub-secret")
	}
	if !found {
		t.Errorf("known = %v, want the issuer's pair secret", r.Evidence.Known())
	}
}

const smokeRunDoc = `
name: smoke
issuer: {fund: "100.00"}
agents:
  - id: a
    rules: {per_purchase: "50.00", daily: "100.00"}
steps:
  - owner: {connect: a, allocation: "50.00"}
  - {agent: a, tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: r1}, expect: {status: approved}}
  - issuer: {close_day: true, mode: smoke}
  - {agent: a, check: {cleared: "35.00", mode: smoke}}
  - {check: {settled: ok, mode: smoke}}
  - {agent: a, check: {trace: [allowance-gateway, shop3], mode: smoke, within: 1s}}
`

func TestRun_SmokeKindsAreSkippedAgainstTheFake(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(smokeRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	iss := &stubIssuer{}
	var out bytes.Buffer
	r := runner(g, &out, nil)
	r.Issuer = iss
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if got := strings.Join(iss.calls, ","); strings.Contains(got, "close day") || strings.Contains(got, "read agent") || strings.Contains(got, "trace ") {
		t.Errorf("issuer calls = %s: a smoke-only step reached the fake", got)
	}
	if n := strings.Count(out.String(), "smoke only"); n != 4 {
		t.Errorf("%d steps skipped as smoke only, want 4:\n%s", n, out.String())
	}
}

// The runner sends a traceparent on a tool call and, in a trace check, asks the issuer's trace store for that call's
// trace ID: one trace crosses the gateway, the shop and the issuer (ADR 0043).
func TestRun_SmokeKindsRunAgainstTheRealIssuer(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(smokeRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	iss := &stubIssuer{smoke: true, dayStatus: "settled", services: []string{"allowance-gateway", "shop3", "card-auth"}}
	r := runner(g, io.Discard, nil)
	r.Issuer = iss
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if len(g.traceparents) == 0 {
		t.Fatal("no tool call carried a traceparent")
	}
	m := regexp.MustCompile(`^00-([0-9a-f]{32})-[0-9a-f]{16}-01$`).FindStringSubmatch(g.traceparents[len(g.traceparents)-1])
	if m == nil {
		t.Fatalf("traceparent %q is not a sampled W3C one", g.traceparents[len(g.traceparents)-1])
	}
	if got := strings.Join(iss.calls, ","); !strings.Contains(got, "close day") || !strings.HasSuffix(got, "trace "+m[1]) {
		t.Errorf("issuer calls = %s, want the close and then the trace of the tool call's ID %s", got, m[1])
	}
}

func TestRun_TheCheckNamesWhatIsNotYetTrue(t *testing.T) {
	for name, tc := range map[string]struct {
		iss  *stubIssuer
		want string
	}{
		"a service missing from the trace": {&stubIssuer{smoke: true, dayStatus: "settled", services: []string{"allowance-gateway"}}, "shop3"},
		"a day that is not settled":        {&stubIssuer{smoke: true, dayStatus: "computed", services: []string{"allowance-gateway", "shop3"}}, "computed"},
	} {
		g := newFakeGateway(t)
		sc, err := Parse([]byte(strings.Replace(smokeRunDoc, "{check: {settled: ok, mode: smoke}}", "{check: {settled: ok, mode: smoke, within: 1s}}", 1)))
		if err != nil {
			t.Fatal(err)
		}
		r := runner(g, io.Discard, nil)
		r.Issuer = tc.iss
		if err := r.Run(context.Background(), sc); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one that names %q", name, err, tc.want)
		}
	}
}

// recordingShop serves the checkout-session create route and the admin routes, and records each admin call.
type recordingShop struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
	keys  []string
}

func newRecordingShop(t *testing.T) *recordingShop {
	t.Helper()
	s := &recordingShop{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /checkout_sessions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"s1"}`))
	})
	mux.HandleFunc("POST /v1/orders/{id}/{verb}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.URL.Path+" "+r.Header.Get("Authorization"))
		s.keys = append(s.keys, r.Header.Get("Idempotency-Key"))
		if r.Header.Get("Authorization") != "Bearer shop-admin" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

const shopRunDoc = `
name: shop
agents:
  - id: a
    rules: {per_purchase: "50.00", daily: "100.00"}
steps:
  - {tool: pay_checkout, session: tee, args: {shop_url: "http://shop:8082"}, expect: {status: approved, order_id: "<nonempty>"}}
  - {shop: {ship: tee}}
  - {shop: {refund: tee}}
`

func TestRun_ShopStepsShipThenRefundTheOrderOfTheSession(t *testing.T) {
	g, shop := newFakeGateway(t), newRecordingShop(t)
	sc, err := Parse([]byte(shopRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, nil)
	r.Shop, r.ShopAdminKey = shop.URL, "shop-admin"
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	want := []string{"/v1/orders/ord_s1/ship Bearer shop-admin", "/v1/orders/ord_s1/refund Bearer shop-admin"}
	if strings.Join(shop.calls, ",") != strings.Join(want, ",") {
		t.Errorf("shop calls %v, want %v", shop.calls, want)
	}
	if len(shop.keys) != 2 || shop.keys[0] == "" || shop.keys[0] == shop.keys[1] {
		t.Errorf("idempotency keys %v: want one fresh key per call", shop.keys)
	}
}

func TestRun_ShopStepNeedsAnApprovedOrderAndTheAdminKey(t *testing.T) {
	g, shop := newFakeGateway(t), newRecordingShop(t)
	plain := strings.Replace(shopRunDoc, `expect: {status: approved, order_id: "<nonempty>"}`, `expect: {status: approved}`, 1)
	cases := map[string]struct {
		doc, key string
	}{
		"no order":     {strings.Replace(shopRunDoc, "{shop: {ship: tee}}", "{shop: {ship: other}}", 1), "shop-admin"},
		"no admin key": {plain, ""},
	}
	for name, c := range cases {
		sc, err := Parse([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		r := runner(g, io.Discard, nil)
		r.Shop, r.ShopAdminKey = shop.URL, c.key
		if err := r.Run(context.Background(), sc); err == nil || !strings.Contains(err.Error(), "step 2") {
			t.Errorf("%s: error = %v, want one naming step 2", name, err)
		}
	}
	if len(shop.calls) != 0 {
		t.Errorf("shop calls %v, want none", shop.calls)
	}
}

func TestRun_ShopStepShowsTheShopsStatusNotItsBody(t *testing.T) {
	g, shop := newFakeGateway(t), newRecordingShop(t)
	sc, err := Parse([]byte(shopRunDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, nil)
	r.Shop, r.ShopAdminKey = shop.URL, "wrong-key"
	err = r.Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "answered 401") || strings.Contains(err.Error(), "wrong-key") {
		t.Fatalf("error = %v, want the status and no key", err)
	}
}

// A hosted gateway has no operator money: the runner refuses a fund line before it signs anyone up or creates an agent.
func TestRun_FundRefusedWhenHosted_BeforeAnyCall(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(runDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, &recordedFaults{})
	r.Hosted = true
	err = r.Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_HOSTED") || !strings.Contains(err.Error(), "buyer") {
		t.Fatalf("error = %v, want a refusal that names ALLOWANCE_HOSTED and the agent", err)
	}
	if len(g.created) != 0 || g.minted != 0 {
		t.Errorf("created %v, minted %d: the refusal came after the runner had started", g.created, g.minted)
	}
}

func TestRun_HostedRunsAScenarioWithNoFund(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(runDoc, "    fund: \"5.00\"\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, &recordedFaults{})
	r.Hosted = true
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if g.minted != 0 || len(g.created) != 2 {
		t.Errorf("minted %d, created %v; want no mint and both agents made", g.minted, g.created)
	}
}
