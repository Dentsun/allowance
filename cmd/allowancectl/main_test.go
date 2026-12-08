package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type gateway struct {
	*httptest.Server
	patch map[string]any
	// withdrawalKeys is the Idempotency-Key of every withdrawal request, in order.
	withdrawalKeys []string
	withdrawal     map[string]any
}

func newGateway(t *testing.T) *gateway {
	t.Helper()
	g := &gateway{}
	const agent = `{"id":"0190a000-0000-7000-8000-000000000001","name":"buyer","status":"active","wallet_address":"0xabc","key_prefix":"alw_AAAA","rules":{"per_purchase":"1.50","daily":"10.00","allowed_sellers":["a.example"],"version":1}`
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/owners", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"t","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["name"] != "buyer" {
			t.Errorf("create body %v", in)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(agent + `,"key":"alw_SECRET"}`))
	})
	mux.HandleFunc("GET /v1/agents", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[" + agent + "}]")) })
	mux.HandleFunc("GET /v1/agents/{id}", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(agent + "}")) })
	mux.HandleFunc("PATCH /v1/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&g.patch)
		_, _ = w.Write([]byte(agent + "}"))
	})
	const withdrawal = `{"id":"0190a000-0000-7000-8000-0000000000a1","agent_id":"0190a000-0000-7000-8000-000000000001","to_address":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8","amount":"1.25","status":"STATUS","tx_hash":"TX","created_at":"2030-01-01T00:00:00Z","updated_at":"2030-01-01T00:00:00Z"}`
	withdrawalJSON := func(status, tx string) string {
		return strings.NewReplacer("STATUS", status, "TX", tx).Replace(withdrawal)
	}
	mux.HandleFunc("POST /v1/agents/{id}/wallet/withdrawals", func(w http.ResponseWriter, r *http.Request) {
		g.withdrawalKeys = append(g.withdrawalKeys, r.Header.Get("Idempotency-Key"))
		_ = json.NewDecoder(r.Body).Decode(&g.withdrawal)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(withdrawalJSON("pending", "")))
	})
	mux.HandleFunc("GET /v1/agents/{id}/wallet/withdrawals", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[" + withdrawalJSON("confirmed", "0xfeed") + "]"))
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *gateway) env(key string) string {
	return map[string]string{"ALLOWANCE_GATEWAY_URL": g.URL, "ALLOWANCE_OWNER_EMAIL": "o@example.com", "ALLOWANCE_OWNER_PASSWORD": "a long enough password"}[key] //nolint:gosec // test value
}

func do(g *gateway, args ...string) (string, error) {
	var out bytes.Buffer
	err := run(context.Background(), args, g.env, &out)
	return out.String(), err
}

func TestCreate_PrintsTheKeyOnce(t *testing.T) {
	g := newGateway(t)
	out, err := do(g, "agent", "create", "--name", "buyer", "--per-purchase", "1.50", "--daily", "10.00", "--seller", "a.example,b.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "alw_SECRET") || !strings.Contains(out, "0xabc") || !strings.Contains(out, "not shown again") {
		t.Errorf("output %q should show the key, the address and a warning", out)
	}
	list, err := do(g, "agent", "list")
	if err != nil || strings.Contains(list, "SECRET") || !strings.Contains(list, "buyer") || !strings.Contains(list, "alw_AAAA") {
		t.Errorf("list %q, %v: want the name and key prefix, never a key", list, err)
	}
}

func TestAgentCommands_FreezeUnfreezeAndAllowSeller(t *testing.T) {
	g := newGateway(t)
	id := "0190a000-0000-7000-8000-000000000001"
	if _, err := do(g, "agent", "freeze", id); err != nil || g.patch["frozen"] != true {
		t.Fatalf("freeze: patch %v, %v", g.patch, err)
	}
	if _, err := do(g, "agent", "unfreeze", id); err != nil || g.patch["frozen"] != false {
		t.Fatalf("unfreeze: patch %v, %v", g.patch, err)
	}
	if _, err := do(g, "agent", "allow-seller", id, "Seller.Example"); err != nil {
		t.Fatal(err)
	}
	rules, _ := g.patch["rules"].(map[string]any)
	sellers, _ := rules["allowed_sellers"].([]any)
	if len(sellers) != 2 || sellers[0] != "a.example" || sellers[1] != "Seller.Example" {
		t.Fatalf("allowed_sellers = %v, want the old list plus the new host (the gateway normalises the case)", sellers)
	}
}

// TestAllowSeller_ConcurrentEditKeepsBoth holds both runs' first reads until each has read the same list, so both
// writes start from one ETag: the gateway refuses the second, which re-reads and adds its seller to the first's.
func TestAllowSeller_ConcurrentEditKeepsBoth(t *testing.T) {
	var (
		mu         sync.Mutex
		sellers    = []string{"a.example"}
		patches    int
		reads      atomic.Int32
		firstReads sync.WaitGroup
	)
	firstReads.Add(2)
	etag := func() string { return `"` + strings.Join(sellers, ",") + `"` }
	agent := func() []byte {
		list, _ := json.Marshal(sellers)
		return []byte(`{"id":"` + agentID + `","name":"buyer","status":"active","wallet_address":"0xabc","key_prefix":"alw_AAAA","rules":{"per_purchase":"1.50","daily":"10.00","allowed_sellers":` + string(list) + `,"version":1}}`)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"t","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("GET /v1/agents/{id}", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		w.Header().Set("ETag", etag())
		body := agent()
		mu.Unlock()
		if reads.Add(1) <= 2 {
			firstReads.Done()
			firstReads.Wait()
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("PATCH /v1/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Rules struct {
				AllowedSellers []string `json:"allowed_sellers"`
			} `json:"rules"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		defer mu.Unlock()
		patches++
		if m := r.Header.Get("If-Match"); m != "" && m != etag() {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`{"reason":"precondition_failed"}`))
			return
		}
		sellers = in.Rules.AllowedSellers
		_, _ = w.Write(agent())
	})
	g := &gateway{Server: httptest.NewServer(mux)}
	t.Cleanup(g.Close)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, host := range []string{"b.example", "c.example"} {
		wg.Go(func() { _, errs[i] = do(g, "agent", "allow-seller", agentID, host) })
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("runs: %v", errs)
	}
	got := slices.Sorted(slices.Values(sellers))
	if !slices.Equal(got, []string{"a.example", "b.example", "c.example"}) || patches != 3 {
		t.Fatalf("sellers %v after %d writes, want all three after 3 (two first tries, one retry)", got, patches)
	}
}

func TestRun_RefusesBadUse(t *testing.T) {
	g := newGateway(t)
	for name, args := range map[string][]string{
		"no command":                   {},
		"an unknown command":           {"wat"},
		"create without a name":        {"agent", "create", "--per-purchase", "1", "--daily", "1"},
		"an unknown agent verb":        {"agent", "wat"},
		"freeze without an id":         {"agent", "freeze"},
		"a bad fund address":           {"fund", "nope", "1.00"},
		"withdraw without an amount":   {"agent", "withdraw", "0190a000-0000-7000-8000-000000000001", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"},
		"withdraw with a bad agent ID": {"agent", "withdraw", "nope", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", "1.00"},
		"withdrawals without an ID":    {"agent", "withdrawals"},
		"a bad fund amount":            {"fund", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", "1.5.5"},
	} {
		if _, err := do(g, args...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	var out bytes.Buffer
	noCreds := func(k string) string { return map[string]string{"ALLOWANCE_GATEWAY_URL": g.URL}[k] }
	if err := run(context.Background(), []string{"agent", "list"}, noCreds, &out); err == nil || !strings.Contains(err.Error(), "ALLOWANCE_OWNER_EMAIL") {
		t.Errorf("without credentials: %v", err)
	}
}

const (
	agentID = "0190a000-0000-7000-8000-000000000001"
	toAddr  = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
)

func TestWithdraw_SendsTheGivenKey(t *testing.T) {
	g := newGateway(t)
	for range 2 {
		out, err := do(g, "agent", "withdraw", agentID, toAddr, "1.25", "--key", "k1")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"0190a000-0000-7000-8000-0000000000a1", "pending", "1.25", toAddr} {
			if !strings.Contains(out, want) {
				t.Errorf("output %q lacks %q", out, want)
			}
		}
		if strings.Contains(out, "repeat with --key") {
			t.Errorf("output %q offers a key although one was given", out)
		}
	}
	if _, err := do(g, "agent", "withdraw", "--key", "k2", agentID, toAddr, "1.25"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.withdrawalKeys, ","); got != "k1,k1,k2" {
		t.Fatalf("keys sent %q, want k1,k1,k2", got)
	}
	if g.withdrawal["to_address"] != toAddr || g.withdrawal["amount"] != "1.25" {
		t.Fatalf("body %v", g.withdrawal)
	}
}

func TestWithdraw_PrintsAFreshKey(t *testing.T) {
	g := newGateway(t)
	out, err := do(g, "agent", "withdraw", agentID, toAddr, "1.25")
	if err != nil {
		t.Fatal(err)
	}
	if len(g.withdrawalKeys) != 1 || g.withdrawalKeys[0] == "" {
		t.Fatalf("keys sent %q", g.withdrawalKeys)
	}
	if !strings.Contains(out, "repeat with --key "+g.withdrawalKeys[0]+" to retry safely") {
		t.Fatalf("output %q does not show the key that was sent", out)
	}
}

func TestWithdrawals_ListsThem(t *testing.T) {
	g := newGateway(t)
	out, err := do(g, "agent", "withdrawals", agentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ID", "STATUS", "AMOUNT", "TO", "TX", "confirmed", "1.25", toAddr, "0xfeed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
}
