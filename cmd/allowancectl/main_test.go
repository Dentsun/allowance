package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/devchain/devchaintest"
)

type gateway struct {
	*httptest.Server
	patch map[string]any
	// withdrawalKeys is the Idempotency-Key of every withdrawal request, in order.
	withdrawalKeys []string
	withdrawal     map[string]any
	// signup, login and create are the last bodies sent to those routes; failCreate makes agent creation answer 500.
	signup, login, create map[string]any
	failCreate            bool
	// webhook is the URL last set; webhookKeys is the Idempotency-Key of every webhook change; none makes a read answer 404.
	webhook     string
	webhookKeys []string
	// purchaseCalls is "verb key" for every confirm and reject request, in order; confirmBodies is each confirm's body.
	purchaseCalls []string
	confirmBodies []string
	// eventsAfter is the after of every events read, in order.
	eventsAfter []string
}

func newGateway(t *testing.T) *gateway {
	t.Helper()
	g := &gateway{}
	const agent = `{"id":"0190a000-0000-7000-8000-000000000001","name":"buyer","status":"active","wallet_address":"` + toAddr + `","key_prefix":"alw_AAAA","rules":{"per_purchase":"1.50","daily":"10.00","allowed_sellers":["a.example"],"version":1}`
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/owners", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&g.signup)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&g.login)
		_, _ = w.Write([]byte(`{"token":"t","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&g.create)
		if g.failCreate {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"reason":"internal"}`))
			return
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
	mux.HandleFunc("PUT /v1/webhook", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.webhook = in["url"]
		g.webhookKeys = append(g.webhookKeys, r.Header.Get("Idempotency-Key"))
		_, _ = w.Write([]byte(`{"url":"` + g.webhook + `","secret":"whsec_SECRET","created_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("GET /v1/webhook", func(w http.ResponseWriter, _ *http.Request) {
		if g.webhook == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"reason":"not_found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"url":"` + g.webhook + `","created_at":"2030-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("DELETE /v1/webhook", func(w http.ResponseWriter, r *http.Request) {
		g.webhook = ""
		g.webhookKeys = append(g.webhookKeys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusNoContent)
	})
	const purchase = `{"id":"0190a000-0000-7000-8000-0000000000b1","agent_id":"0190a000-0000-7000-8000-000000000001","status":"STATUS"}`
	mux.HandleFunc("POST /v1/purchases/{id}/{verb}", func(w http.ResponseWriter, r *http.Request) {
		g.purchaseCalls = append(g.purchaseCalls, r.PathValue("verb")+" "+r.Header.Get("Idempotency-Key"))
		if r.PathValue("verb") == "confirm" {
			body, _ := io.ReadAll(r.Body)
			g.confirmBodies = append(g.confirmBodies, string(body))
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(strings.Replace(purchase, "STATUS", "reserved", 1)))
			return
		}
		_, _ = w.Write([]byte(strings.Replace(purchase, "STATUS", "declined", 1)))
	})
	mux.HandleFunc("GET /v1/purchases/{id}/payment", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"types":{},"primaryType":"TransferWithAuthorization","domain":{"name":"USDC"},"message":{"validBefore":"1800000300"}}`))
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		g.eventsAfter = append(g.eventsAfter, r.URL.Query().Get("after"))
		_, _ = w.Write([]byte(`{"events":[{"seq":12,"id":"0190a000-0000-7000-8000-0000000000c1","type":"purchase.approved","created_at":"2030-01-01T00:00:00Z",
			"data":{"purchase":{"id":"0190a000-0000-7000-8000-0000000000b1","amount":"1.50","currency":"USDC"}}}],"next_after":12}`))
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
	if !strings.Contains(out, "alw_SECRET") || !strings.Contains(out, toAddr) || !strings.Contains(out, "not shown again") {
		t.Errorf("output %q should show the key, the address and a warning", out)
	}
	if g.create["name"] != "buyer" {
		t.Errorf("create body %v", g.create)
	}
	list, err := do(g, "agent", "list")
	if err != nil || strings.Contains(list, "SECRET") || !strings.Contains(list, "buyer") || !strings.Contains(list, "alw_AAAA") {
		t.Errorf("list %q, %v: want the name and key prefix, never a key", list, err)
	}
}

// B25: the confirm setting goes out as the API takes it, and a purchase that waits can be confirmed or rejected.
func TestCreate_B25_SendsTheConfirmSetting(t *testing.T) {
	g := newGateway(t)
	args := []string{"agent", "create", "--name", "b", "--per-purchase", "1", "--daily", "2"}
	if _, err := do(g, args...); err != nil {
		t.Fatal(err)
	}
	if rules, _ := g.create["rules"].(map[string]any); rules["confirm"] != nil || rules["confirm_above"] != nil {
		t.Fatalf("no flag, but the body asks for %v", rules)
	}
	if _, err := do(g, append(args, "--confirm", "above", "--confirm-above", "2.50")...); err != nil {
		t.Fatal(err)
	}
	if rules, _ := g.create["rules"].(map[string]any); rules["confirm"] != "above" || rules["confirm_above"] != "2.50" {
		t.Fatalf("body rules %v", rules)
	}
}

// ADR 0099: an owner-held agent is asked for with its custody kind and the owner's address; with neither flag the body
// has no wallet and the agent is gateway-held.
func TestCreate_SendsTheCustody(t *testing.T) {
	g := newGateway(t)
	args := []string{"agent", "create", "--name", "b", "--per-purchase", "1", "--daily", "2"}
	if _, err := do(g, args...); err != nil {
		t.Fatal(err)
	}
	if g.create["wallet"] != nil {
		t.Fatalf("no flag, but the body asks for a wallet: %v", g.create["wallet"])
	}
	if _, err := do(g, append(args, "--custody", "owner", "--wallet-address", toAddr)...); err != nil {
		t.Fatal(err)
	}
	if w, _ := g.create["wallet"].(map[string]any); w["custody"] != "owner" || w["address"] != toAddr {
		t.Fatalf("body wallet %v", g.create["wallet"])
	}
	if _, err := do(g, append(args, "--wallet-address", toAddr)...); err == nil {
		t.Fatal("an address with no custody kind was sent")
	}
}

func TestPurchase_B25_ConfirmAndReject(t *testing.T) {
	g := newGateway(t)
	id := "0190a000-0000-7000-8000-0000000000b1"
	if out, err := do(g, "purchase", "confirm", id); err != nil || !strings.Contains(out, "is reserved") {
		t.Fatalf("confirm: %q, %v", out, err)
	}
	if out, err := do(g, "purchase", "reject", id); err != nil || !strings.Contains(out, "is declined") {
		t.Fatalf("reject: %q, %v", out, err)
	}
	if len(g.purchaseCalls) != 2 || !strings.HasPrefix(g.purchaseCalls[0], "confirm ") || !strings.HasPrefix(g.purchaseCalls[1], "reject ") ||
		strings.TrimPrefix(g.purchaseCalls[0], "confirm ") == "" {
		t.Fatalf("calls %v, want a confirm and a reject, each with a key", g.purchaseCalls)
	}
	for _, bad := range [][]string{{"purchase"}, {"purchase", "confirm"}, {"purchase", "bogus", id}, {"purchase", "confirm", "not-a-uuid"},
		{"purchase", "confirm", id, "--signature", "0xabc"}, {"purchase", "payment", id, "extra"}, {"purchase", "reject", id, "--valid-before", "1"}} {
		if _, err := do(g, bad...); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
}

func TestWebhook_SetShowRemove(t *testing.T) {
	g := newGateway(t)
	if out, err := do(g, "webhook", "show"); err != nil || !strings.Contains(out, "no webhook") {
		t.Fatalf("show with none: %q, %v", out, err)
	}
	out, err := do(g, "webhook", "set", "https://hooks.example.com/a")
	if err != nil || g.webhook != "https://hooks.example.com/a" || !strings.Contains(out, "whsec_SECRET") || !strings.Contains(out, "not shown again") {
		t.Fatalf("set: %q, %v; want the secret and a warning", out, err)
	}
	out, err = do(g, "webhook", "show")
	if err != nil || !strings.Contains(out, "https://hooks.example.com/a") || strings.Contains(out, "SECRET") {
		t.Fatalf("show: %q, %v; want the URL and never the secret", out, err)
	}
	if out, err = do(g, "webhook", "remove"); err != nil || g.webhook != "" || !strings.Contains(out, "removed") {
		t.Fatalf("remove: %q, %v", out, err)
	}
	if len(g.webhookKeys) != 2 || g.webhookKeys[0] == "" || g.webhookKeys[0] == g.webhookKeys[1] {
		t.Fatalf("idempotency keys = %v, want a fresh one for each change", g.webhookKeys)
	}
	for _, bad := range [][]string{{"webhook"}, {"webhook", "set"}, {"webhook", "set", "a", "b"}, {"webhook", "bogus"}, {"webhook", "show", "x"}} {
		if _, err := do(g, bad...); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: err = %v, want the usage", bad, err)
		}
	}
}

func TestEvents_List(t *testing.T) {
	g := newGateway(t)
	out, err := do(g, "events", "list")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"12", "purchase.approved", "0190a000-0000-7000-8000-0000000000b1", "1.50 USDC", "--after 12"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q lacks %q", out, want)
		}
	}
	if _, err := do(g, "events", "list", "--after", "40"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(g.eventsAfter, []string{"0", "40"}) {
		t.Fatalf("after sent = %v, want 0 then 40", g.eventsAfter)
	}
	for _, bad := range [][]string{{"events"}, {"events", "bogus"}, {"events", "list", "x"}, {"events", "list", "--after", "x"}, {"events", "list", "--after", "-1"}} {
		if _, err := do(g, bad...); err == nil {
			t.Errorf("%v: want an error", bad)
		}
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

const publicURL = "http://public.example:8081"

// runQuickstart runs the subcommand against the stub gateway and a fake chain node, with a public URL unlike the gateway's.
func runQuickstart(g *gateway, node *devchaintest.Node) (string, error) {
	return runQuickstartAt(g, node, publicURL)
}

func runQuickstartAt(g *gateway, node *devchaintest.Node, public string) (string, error) {
	env := map[string]string{"ALLOWANCE_GATEWAY_URL": g.URL, "ALLOWANCE_CHAIN_RPC_URL": node.URL, "ALLOWANCE_PUBLIC_URL": public}
	var out bytes.Buffer
	err := run(context.Background(), []string{"quickstart"}, func(k string) string { return env[k] }, &out)
	return out.String(), err
}

func TestQuickstart_PrintsKeyAndConnectLine(t *testing.T) {
	g, node := newGateway(t), devchaintest.New(t)
	out, err := runQuickstart(g, node)
	if err != nil {
		t.Fatal(err)
	}

	email, _ := g.signup["email"].(string)
	password, _ := g.signup["password"].(string)
	if !regexp.MustCompile(`^quickstart-[0-9a-f]{8}@example\.com$`).MatchString(email) || len(password) != 24 {
		t.Fatalf("signed up %q with a %d-character password", email, len(password))
	}
	if g.login["email"] != email || g.login["password"] != password {
		t.Errorf("logged in with %v, want the account just made", g.login)
	}
	rules, _ := g.create["rules"].(map[string]any)
	if g.create["name"] != "quickstart" || rules["per_purchase"] != "1.50" || rules["daily"] != "10.00" || !slices.Equal(anyStrings(rules["allowed_sellers"]), []string{"seller"}) {
		t.Errorf("agent created as %v", g.create)
	}
	sent := node.Sent()
	if len(sent) != 1 || !strings.EqualFold(sent[0]["to"].(string), devchain.LocalMockUSDC) ||
		!strings.HasSuffix(sent[0]["data"].(string), strings.ToLower(strings.TrimPrefix(toAddr, "0x"))+strings.Repeat("0", 58)+"4c4b40") {
		t.Errorf("chain was asked to send %v, want a mint of 5.00 to %s", sent, toAddr)
	}

	connect := `claude mcp add --transport http allowance ` + publicURL + `/mcp --header "Authorization: Bearer alw_SECRET"`
	want := "Allowance is running with test money.\n\n" +
		"Owner pages: " + publicURL + "/login\n" +
		"  email:     " + email + "\n" +
		"  password:  " + password + "\n\n" +
		"Agent key (shown once): alw_SECRET\n\n" +
		"Connect Claude Code:\n  " + connect + "\n\n" +
		"Then ask it:\n  Use the allowance pay_x402 tool to buy http://seller:8080/nft/1, then tell me what you paid.\n\n" +
		"Stop and delete everything: docker compose down -v\n"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
	if n := strings.Count(out, "alw_SECRET"); n != 2 {
		t.Errorf("the key is printed %d times, want twice: its own line and the connect line", n)
	}
}

func TestQuickstart_FailurePrintsNoKey(t *testing.T) {
	for name, setup := range map[string]func(*gateway, *devchaintest.Node){
		"the agent is not created": func(g *gateway, _ *devchaintest.Node) { g.failCreate = true },
		"the mint is refused":      func(_ *gateway, n *devchaintest.Node) { n.RefuseSend = true },
	} {
		g, node := newGateway(t), devchaintest.New(t)
		setup(g, node)
		out, err := runQuickstart(g, node)
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if strings.Contains(out, "alw_SECRET") || strings.Contains(out, "Connect Claude Code") {
			t.Errorf("%s: output %q shows a key or a connect command", name, out)
		}
	}
}

func TestQuickstart_PublicURLDefaultsToTheGatewayURL(t *testing.T) {
	g := newGateway(t)
	out, err := runQuickstartAt(g, devchaintest.New(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Owner pages: "+g.URL+"/login\n") || !strings.Contains(out, "allowance "+g.URL+"/mcp --header") {
		t.Errorf("output %q should build its links on the gateway URL %s", out, g.URL)
	}
}

func TestQuickstart_AMintFailureSaysTheAgentIsNotFunded(t *testing.T) {
	g, node := newGateway(t), devchaintest.New(t)
	node.RefuseSend = true
	_, err := runQuickstart(g, node)
	if err == nil || !strings.Contains(err.Error(), "not funded") || !strings.Contains(err.Error(), "run the quickstart again") {
		t.Fatalf("error = %v, want it to say the owner and agent exist, are not funded, and that running again is safe", err)
	}
	if strings.Contains(err.Error(), "alw_SECRET") {
		t.Error("the error shows the key")
	}
}

func anyStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// P9: the CLI prints the payment an owner-held wallet signs and sends the signature with the confirm.
func TestPurchase_P9_PaymentPrintsTheTypedData(t *testing.T) {
	g := newGateway(t)
	out, err := do(g, "purchase", "payment", "0190a000-0000-7000-8000-0000000000b1")
	if err != nil || !strings.Contains(out, `"primaryType": "TransferWithAuthorization"`) || !strings.Contains(out, `"validBefore": "1800000300"`) {
		t.Fatalf("payment: %q, %v; want the typed data, indented", out, err)
	}
}

func TestPurchase_P9_ConfirmSendsTheSignature(t *testing.T) {
	g := newGateway(t)
	id := "0190a000-0000-7000-8000-0000000000b1"
	sig := "0x" + strings.Repeat("ab", 65)
	if out, err := do(g, "purchase", "confirm", id, "--valid-before", "1800000300", "--signature", sig); err != nil || !strings.Contains(out, "is reserved") {
		t.Fatalf("signed confirm: %q, %v", out, err)
	}
	if _, err := do(g, "purchase", "confirm", id); err != nil {
		t.Fatal(err)
	}
	if len(g.confirmBodies) != 2 || g.confirmBodies[0] != `{"signature":"`+sig+`","valid_before":1800000300}` || g.confirmBodies[1] != "" {
		t.Fatalf("confirm bodies %q, want the signature and then none", g.confirmBodies)
	}
	if len(g.purchaseCalls) != 2 || strings.TrimPrefix(g.purchaseCalls[0], "confirm ") == "" {
		t.Fatalf("calls %v, want each confirm with a key", g.purchaseCalls)
	}
}
