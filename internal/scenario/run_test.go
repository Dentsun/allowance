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
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type payIn struct {
	URL       string `json:"url"`
	RequestID string `json:"request_id"`
}

type payOut struct {
	Status     string `json:"status"`
	PaymentRef string `json:"payment_ref,omitempty"`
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
	mcpHandler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: !g.stateful, JSONResponse: true})
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			g.deletes.Add(1)
		}
		g.mu.Lock()
		g.payAuth = append(g.payAuth, r.Header.Get("Authorization"))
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
