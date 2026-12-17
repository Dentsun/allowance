package scenario

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/devchain/devchaintest"
	"github.com/Dentsun/allowance/internal/wallet"
)

type payIn struct {
	URL       string `json:"url"`
	RequestID string `json:"request_id"`
}

type payOut struct {
	Status     string `json:"status"`
	PurchaseID string `json:"purchase_id,omitempty"`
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
	chain    *devchaintest.Node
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
	// agentBodies records each POST /v1/agents body; purchaseCalls each confirm or reject; webhooks each PUT /v1/webhook body.
	agentBodies, purchaseCalls, webhooks []string
	// ownerAddress is the wallet of the last owner-held agent created. While it is set a confirm must carry a signature
	// by it over the payment the fake served (confirmResults records each answer), and withdrawals are refused unless
	// withdrawalsAccepted.
	ownerAddress        string
	confirmResults      []string
	withdrawals         []string
	withdrawalsAccepted bool
}

// payee and price are the payment the fake gateway asks an owner-held wallet to sign.
var payee = common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")

const price = 1_500_000

func (g *fakeGateway) domain() wallet.Domain {
	return wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress(mockUSDC)}
}

// answerConfirm is the gateway's answer to a confirm: with no owner-held agent it accepts everything; with one it
// wants the owner's signature, as the real gateway does.
func (g *fakeGateway) answerConfirm(purchase uuid.UUID, body []byte) (status int, reason string) {
	if g.ownerAddress == "" {
		return http.StatusAccepted, ""
	}
	var in api.OwnerSignature
	if len(body) == 0 {
		return http.StatusUnprocessableEntity, "signature_required"
	}
	if json.Unmarshal(body, &in) != nil {
		return http.StatusBadRequest, "invalid_request"
	}
	sig, err := hexutil.Decode(in.Signature)
	if err != nil || len(sig) != 65 || sig[64] < 27 {
		return http.StatusUnprocessableEntity, "signature_invalid"
	}
	sig[64] -= 27
	a := wallet.NewAuthorization(common.HexToAddress(g.ownerAddress), payee, price, purchase)
	a.ValidBefore = uint64(in.ValidBefore) //nolint:gosec // a test time
	digest := g.domain().Digest(a)
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub) != common.HexToAddress(g.ownerAddress) || in.ValidBefore < time.Now().Unix()+30 || in.ValidBefore > time.Now().Unix()+300 {
		return http.StatusUnprocessableEntity, "signature_invalid"
	}
	return http.StatusAccepted, ""
}

// purchaseOf is the purchase ID the fake pay tool gives a request ID.
func purchaseOf(requestID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(requestID)).String()
}

func (g *fakeGateway) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.issuerCalls = append(g.issuerCalls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
}

func newFakeGateway(t *testing.T, opts ...func(*fakeGateway)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{chain: devchaintest.New(t)}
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
		var in struct {
			Name   string
			Wallet struct{ Address string }
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &in)
		address := "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
		g.mu.Lock()
		g.agentBodies = append(g.agentBodies, string(raw))
		g.created = append(g.created, in.Name)
		n := len(g.created)
		if in.Wallet.Address != "" {
			address, g.ownerAddress = in.Wallet.Address, in.Wallet.Address
		}
		g.mu.Unlock()
		if n == g.failCreateAt {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":"0190a000-0000-7000-8000-00000000000%d","key":"alw_key%d","wallet_address":%q}`, n, n, address)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		g.patched++
		g.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})
	for _, verb := range []string{"confirm", "reject"} {
		mux.HandleFunc("POST /v1/purchases/{id}/"+verb, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			id, _ := uuid.Parse(r.PathValue("id"))
			status, reason := http.StatusAccepted, ""
			if verb == "confirm" {
				status, reason = g.answerConfirm(id, raw)
			}
			g.mu.Lock()
			call := verb + " " + r.PathValue("id")
			if len(raw) > 0 {
				call += " " + string(raw)
			}
			g.purchaseCalls = append(g.purchaseCalls, call)
			if verb == "confirm" {
				g.confirmResults = append(g.confirmResults, strings.TrimSpace(fmt.Sprint(status, " ", reason)))
			}
			g.mu.Unlock()
			w.WriteHeader(status)
			if reason != "" {
				_, _ = fmt.Fprintf(w, `{"reason":%q}`, reason)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
	}
	mux.HandleFunc("GET /v1/purchases/{id}/payment", func(w http.ResponseWriter, r *http.Request) {
		id, _ := uuid.Parse(r.PathValue("id"))
		a := wallet.NewAuthorization(common.HexToAddress(g.ownerAddress), payee, price, id)
		a.ValidBefore = uint64(time.Now().Unix() + 300) //nolint:gosec // a test time
		_ = json.NewEncoder(w).Encode(g.domain().TypedData(a))
	})
	mux.HandleFunc("POST /v1/agents/{id}/wallet/withdrawals", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.withdrawals = append(g.withdrawals, string(raw))
		g.mu.Unlock()
		if !g.withdrawalsAccepted {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"reason":"wallet_not_gateway_held"}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("PUT /v1/webhook", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.webhooks = append(g.webhooks, string(raw))
		g.mu.Unlock()
		_, _ = w.Write([]byte(`{"url":"http://seller:8080/hooks/x","secret":"whsec_testsecret","created_at":"2030-01-01T00:00:00Z"}`))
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
	server := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "v0"}, nil)
	sdk.AddTool(server, &sdk.Tool{Name: "pay_x402"}, func(_ context.Context, _ *sdk.CallToolRequest, in payIn) (*sdk.CallToolResult, payOut, error) {
		g.payCalls.Add(1)
		if in.RequestID == "declined" {
			return nil, payOut{Status: "declined"}, nil
		}
		if strings.HasPrefix(in.RequestID, "wait") {
			return nil, payOut{Status: "awaiting_confirmation", PurchaseID: purchaseOf(in.RequestID)}, nil
		}
		return nil, payOut{Status: "approved", PurchaseID: purchaseOf(in.RequestID), PaymentRef: "0xabc"}, nil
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
	return Runner{Gateway: g.URL, OwnerEmail: "o@example.com", OwnerPassword: "a long enough password", RPCURL: g.chain.URL, Token: mockUSDC, Faults: f, Out: out} //nolint:gosec // test value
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
	if len(g.created) != 2 || len(g.chain.Sent()) != 1 || g.patched != 1 {
		t.Errorf("created %v, minted %d, patched %d; want 2 agents, 1 mint (only the funded one), 1 freeze", g.created, len(g.chain.Sent()), g.patched)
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
	if len(g.created) != 0 || len(g.chain.Sent()) != 0 {
		t.Errorf("created %v, minted %d: the refusal came after the runner had started", g.created, len(g.chain.Sent()))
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
	if len(g.chain.Sent()) != 0 || len(g.created) != 2 {
		t.Errorf("minted %d, created %v; want no mint and both agents made", len(g.chain.Sent()), g.created)
	}
}

// logSource is a LogReader that answers with fixed text and counts its reads.
type logSource struct {
	text  string
	reads int
}

func (l *logSource) Logs(_ context.Context, service string) (string, error) {
	l.reads++
	if service != "seller" {
		return "", fmt.Errorf("asked for the logs of %s", service)
	}
	return l.text, nil
}

// deliveryLine is a seller log line for a delivery of the event about the purchase of requestID, signed with secret.
func deliveryLine(secret, requestID, eventType string) string {
	body := fmt.Sprintf(`{"id":"evt_1","type":%q,"data":{"purchase":{"id":%q}}}`, eventType, purchaseOf(requestID))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("1700000000." + body))
	line, _ := json.Marshal(map[string]string{
		"msg": "webhook delivery", "hook": "x", "event_id": "evt_1", "event_type": eventType, "body": body,
		"signature": "t=1700000000,v1=" + hex.EncodeToString(mac.Sum(nil)),
	})
	return `{"time":"x","level":"INFO","msg":"seller listening"}` + "\n" + string(line) + "\n"
}

const purchaseDoc = `
name: confirm
agents:
  - id: buyer
    rules: {per_purchase: "1.50", daily: "10.00", confirm: above, confirm_above: "1.00"}
    fund: "5.00"
steps:
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: wait-1}, expect: {status: awaiting_confirmation}}
  - owner: {webhook: "http://seller:8080/hooks/x"}
  - owner: {confirm: wait-1}
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/2", request_id: wait-2}, expect: {status: awaiting_confirmation}}
  - owner: {reject: wait-2}
  - delivery: {hook: x, event: purchase.approved, request: ok-1, within: 1s}
`

func TestRun_ConfirmRejectAndWebhookSteps(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(purchaseDoc,
		"  - delivery: {hook: x, event: purchase.approved, request: ok-1, within: 1s}\n",
		"  - {tool: pay_x402, args: {url: \"http://seller:8080/nft/3\", request_id: ok-1}, expect: {status: approved}}\n  - delivery: {hook: x, event: purchase.approved, request: ok-1, within: 1s}\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	logs := &logSource{text: deliveryLine("whsec_testsecret", "ok-1", "purchase.approved")}
	r := runner(g, io.Discard, nil)
	r.Logs, r.Evidence = logs, &Evidence{}
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.purchaseCalls, ","); got != "confirm "+purchaseOf("wait-1")+",reject "+purchaseOf("wait-2") {
		t.Errorf("owner calls = %s, want a confirm and a reject by the purchase IDs the pay results named", got)
	}
	if len(g.webhooks) != 1 || g.webhooks[0] != `{"url":"http://seller:8080/hooks/x"}` {
		t.Errorf("webhook calls = %v", g.webhooks)
	}
	if !strings.Contains(g.agentBodies[0], `"confirm":"above"`) || !strings.Contains(g.agentBodies[0], `"confirm_above":"1.00"`) {
		t.Errorf("agent body %s does not carry the confirm rule", g.agentBodies[0])
	}
	var known []string
	for _, k := range r.Evidence.Known() {
		known = append(known, k.Label+"="+k.Value)
	}
	if got := strings.Join(known, " "); !strings.Contains(got, "webhook secret=whsec_testsecret") || !strings.Contains(got, "webhook url=http://seller:8080/hooks/x") {
		t.Errorf("known = %s, want the webhook's secret and URL for the secret scan", got)
	}
	if logs.reads != 1 {
		t.Errorf("%d log reads, want the first to find the delivery", logs.reads)
	}
}

func TestRun_DeliveryStepFails(t *testing.T) {
	setup := "  - {tool: pay_x402, args: {url: \"http://seller:8080/nft/3\", request_id: ok-1}, expect: {status: approved}}\n"
	deliver := "  - delivery: {hook: x, event: purchase.approved, request: ok-1, within: 1s}\n"
	head := strings.Split(purchaseDoc, "steps:")[0] + "steps:\n"
	hook := "  - owner: {webhook: \"http://seller:8080/hooks/x\"}\n"
	for name, c := range map[string]struct{ doc, logs, want string }{
		"the secret is not the one given":  {head + hook + setup + deliver, deliveryLine("whsec_other", "ok-1", "purchase.approved"), "signature"},
		"no delivery in the log":           {head + hook + setup + deliver, `{"msg":"seller listening"}` + "\n", "no purchase.approved delivery"},
		"the delivery is of another event": {head + hook + setup + deliver, deliveryLine("whsec_testsecret", "ok-1", "purchase.declined"), "no purchase.approved delivery"},
		"no webhook was set":               {head + setup + deliver, "", "owner webhook step"},
		"an unknown request ID":            {head + hook + strings.Replace(deliver, "ok-1", "nobody", 1), "", "nobody"},
	} {
		g := newFakeGateway(t)
		sc, err := Parse([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		r := runner(g, io.Discard, nil)
		r.Logs = &logSource{text: c.logs}
		err = r.Run(context.Background(), sc)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one naming %q", name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "whsec_") {
			t.Errorf("%s: the error repeats a secret: %v", name, err)
		}
	}
}

func TestRun_OwnerAnswerNeedsAPurchaseTheAgentAskedFor(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(purchaseDoc, "  - owner: {confirm: wait-1}\n", "  - owner: {confirm: never-asked}\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	err = runner(g, io.Discard, nil).Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "never-asked") || len(g.purchaseCalls) != 0 {
		t.Fatalf("error = %v, calls %v; want a refusal naming the request ID and no owner call", err, g.purchaseCalls)
	}
}

// A request ID is an agent's own: another agent's owner step cannot answer it.
func TestRun_OwnerAnswersOnlyThePurchaseOfTheStepsAgent(t *testing.T) {
	doc := `
name: shared
agents:
  - {id: a, rules: {per_purchase: "1.50", daily: "10.00", confirm: always}}
  - {id: b, rules: {per_purchase: "1.50", daily: "10.00", confirm: always}}
steps:
  - {agent: a, tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: wait-1}}
  - {agent: a, owner: {confirm: wait-1}}
  - {agent: b, owner: {reject: wait-1}}
`
	sc, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	g := newFakeGateway(t)
	err = runner(g, io.Discard, nil).Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "agent b has no purchase") {
		t.Fatalf("error = %v, want a refusal naming agent b", err)
	}
	if len(g.purchaseCalls) != 1 || !strings.HasPrefix(g.purchaseCalls[0], "confirm ") {
		t.Errorf("owner calls %v, want only agent a's confirm", g.purchaseCalls)
	}
}
