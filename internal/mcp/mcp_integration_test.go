//go:build integration

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

const unit = 1_000_000

var token = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")

type fakeBalance struct {
	mu     sync.Mutex
	micros int64
	err    error
}

func (b *fakeBalance) Balance(context.Context, string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.micros, b.err
}

// fakeChain answers the one read a declined payment needs and fails on anything that would move money.
type fakeChain struct{ t *testing.T }

func (c fakeChain) Domain(context.Context) (wallet.Domain, error) {
	return wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: token}, nil
}

func (c fakeChain) SignX402(context.Context, string, string, x402.Requirements, uuid.UUID) (x402.ExactEVMPayload, error) {
	c.t.Error("a payment was signed")
	return x402.ExactEVMPayload{}, errors.New("unexpected")
}

func (c fakeChain) AuthorizationUsed(context.Context, string, [32]byte) (bool, error) {
	c.t.Error("the chain was asked about a nonce")
	return false, errors.New("unexpected")
}

func (fakeChain) Invalidate(string) {}

type rig struct {
	t       *testing.T
	pool    *pgxpool.Pool
	q       *db.Queries
	owner   uuid.UUID
	balance *fakeBalance
	budget  *budget.Service
	pay     *purchases.Service
	tasks   *tasks.Service
	srv     *httptest.Server
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := dbtest.New(t)
	q := db.New(pool)
	owner, err := q.CreateOwner(context.Background(), db.CreateOwnerParams{Email: uuid.NewString() + "@example.com", PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Now())
	balance := &fakeBalance{micros: 12*unit + unit/2}
	b := budget.NewService(pool, clk, balance)
	sealer, err := wallet.NewKeystore(bytes.Repeat([]byte("k"), 32), "signed payments") //nolint:gosec // test value
	if err != nil {
		t.Fatal(err)
	}
	pay := purchases.NewService(pool, clk, b, fakeChain{t}, sealer, purchases.Settings{ChainID: 31337, Token: token, HTTPHosts: []string{"localhost"}})
	ts := tasks.New(clk, tasks.Limits{Steps: 30, Duration: 300 * time.Second, CostMicro: 500_000})
	srv := httptest.NewServer(NewHandler(Deps{Pool: pool, Pay: pay, Balances: balance, Clock: clk, Tasks: ts}))
	t.Cleanup(srv.Close)
	return &rig{t: t, pool: pool, q: q, owner: owner.ID, balance: balance, budget: b, pay: pay, tasks: ts, srv: srv}
}

type agentOpts struct {
	sellers []string
	any     bool
	expires *time.Time
	status  string
}

// agent stores an agent and returns it with its plain key.
func (r *rig) agent(o agentOpts) (db.Agent, string) {
	r.t.Helper()
	ctx := context.Background()
	key, err := agents.NewKey()
	if err != nil {
		r.t.Fatal(err)
	}
	ref := uuid.NewString()
	a, err := r.q.CreateAgent(ctx, db.CreateAgentParams{OwnerID: r.owner, Name: "a", KeyHash: key.Hash, KeyPrefix: key.Prefix, WalletAddress: "0x" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:40], WalletKeyRef: ref, ExpiresAt: o.expires})
	if err == nil {
		err = r.q.CreateWalletKey(ctx, db.CreateWalletKeyParams{Ref: ref, AgentID: a.ID, KeyEnc: []byte("sealed")})
	}
	if err == nil {
		_, err = r.q.CreateRules(ctx, db.CreateRulesParams{AgentID: a.ID, PerPurchaseMicro: 5 * unit, DailyMicro: 20 * unit, AnySeller: o.any, BlockedCategories: []string{"gambling"}})
	}
	for _, h := range o.sellers {
		if err == nil {
			err = r.q.AddAllowedSeller(ctx, db.AddAllowedSellerParams{AgentID: a.ID, Host: h})
		}
	}
	if err == nil && o.status != "" {
		a, err = r.q.SetAgentStatus(ctx, db.SetAgentStatusParams{ID: a.ID, Status: o.status})
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return a, key.Plain
}

func (r *rig) purchase(a db.Agent, requestID string, amount int64) budget.Outcome {
	r.t.Helper()
	out, err := r.budget.Reserve(context.Background(), budget.Request{AgentID: a.ID, DedupeKey: requestID, Rail: "x402", Source: "wallet", SellerHost: "a.example", Currency: "USDC", AmountMicro: amount})
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) status(key string) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, r.srv.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // a test server on loopback
	if err != nil {
		r.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
}

func TestAuth_OnlyALiveAgentKeyOpensTheEndpoint(t *testing.T) {
	r := newRig(t)
	_, liveKey := r.agent(agentOpts{})
	_, closedKey := r.agent(agentOpts{status: agents.StatusClosed})
	_, frozenKey := r.agent(agentOpts{status: agents.StatusFrozen})
	rotated, oldKey := r.agent(agentOpts{})
	fresh, err := agents.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.SetAgentKey(context.Background(), db.SetAgentKeyParams{ID: rotated.ID, KeyHash: fresh.Hash, KeyPrefix: fresh.Prefix}); err != nil {
		t.Fatal(err)
	}

	for name, tt := range map[string]struct {
		key  string
		want int
	}{
		"no key": {"", http.StatusUnauthorized}, "garbage": {"nope", http.StatusUnauthorized},
		"well-formed but unknown": {"alw_" + strings.Repeat("0", 43), http.StatusUnauthorized},
		"closed agent":            {closedKey, http.StatusUnauthorized}, "rotated-away key": {oldKey, http.StatusUnauthorized},
		"live agent": {liveKey, http.StatusOK}, "frozen agent still connects": {frozenKey, http.StatusOK},
		"the new key after rotation": {fresh.Plain, http.StatusOK},
	} {
		got, challenge := r.status(tt.key)
		if got != tt.want {
			t.Errorf("%s = %d, want %d", name, got, tt.want)
		}
		if tt.want == http.StatusUnauthorized && !strings.HasPrefix(challenge, "Bearer") {
			t.Errorf("%s: WWW-Authenticate = %q, want a Bearer challenge", name, challenge)
		}
	}
}

func TestP4_GetBudget_WalletBalanceReservationsAndRulesShowNoKey(t *testing.T) {
	r := newRig(t)
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	a, key := r.agent(agentOpts{sellers: []string{"b.example", "a.example"}, expires: &expires})
	if out := r.purchase(a, "first", 1_500_000); out.Decline != nil {
		t.Fatalf("setup purchase declined: %+v", out.Decline)
	}
	s := connect(t, r.srv.URL, key)
	res := call(t, s, "get_budget", nil)
	if res.IsError {
		t.Fatalf("tool error: %s", text(res))
	}
	want := map[string]any{
		"wallet": map[string]any{"address": a.WalletAddress, "available": "11.00", "reserved": "1.50", "currency": "USDC", "pays": "sellers that accept USDC (x402)"},
		"card":   map[string]any{"connected": false},
		"rules": map[string]any{"per_purchase": "5.00", "daily": "20.00", "spent_today": "1.50", "any_seller": false, "allowed_sellers": []any{"a.example", "b.example"},
			"blocked_categories": []any{"gambling"}, "expires_at": "2030-01-02T03:04:05Z", "frozen": false},
	}
	if got := structured(t, res.StructuredContent); !jsonEqual(got, want) {
		t.Errorf("get_budget = %v\nwant %v", got, want)
	}
	if strings.Contains(text(res), key) {
		t.Error("the agent key is in a tool result")
	}
}

func TestGetBudget_FrozenAgentSeesItAndAvailableNeverGoesNegative(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{sellers: []string{"a.example"}})
	r.purchase(a, "first", 3*unit)
	if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: agents.StatusFrozen}); err != nil {
		t.Fatal(err)
	}
	r.balance.micros = unit // less than is reserved, as when funds leave the wallet by other means
	res := call(t, connect(t, r.srv.URL, key), "get_budget", nil)
	got := structured(t, res.StructuredContent)
	rules, w := got["rules"].(map[string]any), got["wallet"].(map[string]any)
	if rules["frozen"] != true || w["available"] != "0.00" || rules["expires_at"] != nil {
		t.Errorf("rules %v wallet %v", rules, w)
	}
}

func TestGetBudget_BalanceFailureIsAFixedSentence(t *testing.T) {
	r := newRig(t)
	_, key := r.agent(agentOpts{})
	r.balance.err = errors.New("dial https://rpc.example/key-1234: refused")
	res := call(t, connect(t, r.srv.URL, key), "get_budget", nil)
	if !res.IsError || text(res) != msgNoBalance {
		t.Fatalf("result = %v %q", res.IsError, text(res))
	}
}

func TestGetBudget_AnySellerAgentHasEmptyList(t *testing.T) {
	r := newRig(t)
	_, key := r.agent(agentOpts{any: true})
	rules := structured(t, call(t, connect(t, r.srv.URL, key), "get_budget", nil).StructuredContent)["rules"].(map[string]any)
	if rules["any_seller"] != true || len(rules["allowed_sellers"].([]any)) != 0 {
		t.Errorf("rules = %v", rules)
	}
}

func TestListPurchases_NewestFirstLimitedAndOnlyTheCallersOwn(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{any: true})
	other, _ := r.agent(agentOpts{any: true})
	for _, id := range []string{"p1", "p2", "p3"} {
		r.purchase(a, id, unit)
	}
	r.purchase(other, "theirs", unit)
	s := connect(t, r.srv.URL, key)

	list := func(args map[string]any) []any {
		res := call(t, s, "list_purchases", args)
		if res.IsError {
			t.Fatalf("tool error: %s", text(res))
		}
		return structured(t, res.StructuredContent)["purchases"].([]any)
	}
	all := list(nil)
	if len(all) != 3 {
		t.Fatalf("got %d purchases, want 3: %v", len(all), all)
	}
	var ids []string
	for _, p := range all {
		ids = append(ids, p.(map[string]any)["purchase_id"].(string))
	}
	if ids[0] <= ids[1] || ids[1] <= ids[2] {
		t.Errorf("not newest first: %v", ids)
	}
	first := all[0].(map[string]any)
	if first["status"] != "reserved" || first["amount"] != "1.00" || first["currency"] != "USDC" || first["seller_host"] != "a.example" || first["source"] != "wallet" {
		t.Errorf("purchase = %v", first)
	}
	for _, leaked := range []string{"raw", "dedupe_key", "agent_id", "signed_payment"} {
		if _, ok := first[leaked]; ok {
			t.Errorf("%s is in the list", leaked)
		}
	}
	if got := list(map[string]any{"limit": 2}); len(got) != 2 {
		t.Errorf("limit 2 gave %d", len(got))
	}
	for _, bad := range []int{0, -1, maxLimit + 1} {
		if res := call(t, s, "list_purchases", map[string]any{"limit": bad}); !res.IsError {
			t.Errorf("limit %d was accepted", bad)
		}
	}
}

// sellerAsking402 answers every request with a 402 for 1.50 USDC and counts the requests.
func sellerAsking402(t *testing.T) (url string, hits func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	offer := x402.PaymentRequired{X402Version: x402.Version, Accepts: []x402.Requirements{{
		Scheme: x402.SchemeExact, Network: x402.Network(31337), Amount: "1500000", Asset: token.Hex(), PayTo: "0x" + strings.Repeat("cd", 20),
		MaxTimeoutSeconds: 60, Extra: json.RawMessage(`{"name":"USDC","version":"2"}`),
	}}}
	header, err := x402.PaymentRequiredHeader(offer)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		w.Header().Set(x402.HeaderRequired, header)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	t.Cleanup(srv.Close)
	return strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/thing", func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func purchaseCount(t *testing.T, r *rig, a db.Agent) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from purchases where agent_id = $1", a.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestP3_PayX402_DuplicateRequestIDGivesTheSameResultAndOneRow(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{}) // no allowed seller: the rules decline it
	url, _ := sellerAsking402(t)
	s := connect(t, r.srv.URL, key)
	args := map[string]any{"url": url, "request_id": "same"}
	first := structured(t, call(t, s, "pay_x402", args).StructuredContent)
	second := structured(t, call(t, s, "pay_x402", args).StructuredContent)
	if first["status"] != "declined" || first["reason"] != "seller_not_allowed" || first["purchase_id"] == nil || !jsonEqual(first, second) {
		t.Fatalf("first %v, second %v", first, second)
	}
	if n := purchaseCount(t, r, a); n != 1 {
		t.Fatalf("%d purchase rows, want 1", n)
	}
}

func TestP3_PayX402_ConcurrentCallsWithOneRequestIDMakeOneRow(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	url, _ := sellerAsking402(t)
	const callers = 12
	results := make([]map[string]any, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := callOnce(r.srv.URL, key, "pay_x402", map[string]any{"url": url, "request_id": "race"})
			if err != nil {
				errs[i] = err
				return
			}
			results[i] = structured(t, res.StructuredContent)
		}()
	}
	wg.Wait()
	for i, got := range results {
		if errs[i] != nil {
			t.Errorf("call %d: %v", i, errs[i])
			continue
		}
		if !jsonEqual(got, results[0]) || got["status"] != "declined" {
			t.Errorf("call %d = %v, call 0 = %v", i, got, results[0])
		}
	}
	if n := purchaseCount(t, r, a); n != 1 {
		t.Fatalf("%d purchase rows, want 1", n)
	}
}

func TestPayX402_InvalidURLIsAToolErrorAndNothingIsSent(t *testing.T) {
	r := newRig(t)
	a, key := r.agent(agentOpts{})
	_, hits := sellerAsking402(t)
	s := connect(t, r.srv.URL, key)
	for _, url := range []string{"http://seller.example/a", "https://user:pw@seller.example/a", "https://127.0.0.1/a", "ftp://seller.example/a"} {
		if res := call(t, s, "pay_x402", map[string]any{"url": url, "request_id": "bad"}); !res.IsError || text(res) != msgBadPay {
			t.Errorf("%s: %v %q", url, res.IsError, text(res))
		}
	}
	if hits() != 0 || purchaseCount(t, r, a) != 0 {
		t.Error("something was sent or stored")
	}
}

func TestPayX402_LongTextReplyFromTheRealPayFlowIsMarkedTruncated(t *testing.T) {
	r := newRig(t)
	_, key := r.agent(agentOpts{})
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("a", 100<<10)))
	}))
	t.Cleanup(seller.Close)
	url := strings.Replace(seller.URL, "127.0.0.1", "localhost", 1)
	res := call(t, connect(t, r.srv.URL, key), "pay_x402", map[string]any{"url": url, "request_id": "long"})
	if res.IsError {
		t.Fatalf("tool error: %s", text(res))
	}
	got := structured(t, res.StructuredContent)["seller_response"].(map[string]any)
	if body := got["body"].(string); got["truncated"] != true || len(body) != maxSellerBody {
		t.Fatalf("truncated=%v, body %d bytes; want true and %d", got["truncated"], len(got["body"].(string)), maxSellerBody)
	}
}
