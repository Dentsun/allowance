package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type gateway struct {
	*httptest.Server
	patch map[string]any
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

func TestRun_RefusesBadUse(t *testing.T) {
	g := newGateway(t)
	for name, args := range map[string][]string{
		"no command":            {},
		"an unknown command":    {"wat"},
		"create without a name": {"agent", "create", "--per-purchase", "1", "--daily", "1"},
		"an unknown agent verb": {"agent", "wat"},
		"freeze without an id":  {"agent", "freeze"},
		"a bad fund address":    {"fund", "nope", "1.00"},
		"a bad fund amount":     {"fund", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", "1.5.5"},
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
