package drizzle_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
)

const testCard = "4000000000000002"

type call struct {
	method, path, key string
	body              map[string]any
}

// recorder adds every other route to the stub: it records each request and answers with the status and body set.
type recorder struct {
	*stub
	calls  []call
	status int
	reply  string
}

func newRecorder(t *testing.T, status int, reply string) *recorder {
	t.Helper()
	r := &recorder{stub: newStub(t), status: status, reply: reply}
	h := func(w http.ResponseWriter, req *http.Request) {
		if r.rejectTokens.Load() || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer token-") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"reason": "unauthorized", "message": "no"})
			return
		}
		raw, _ := io.ReadAll(req.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		r.mu.Lock()
		r.calls = append(r.calls, call{req.Method, req.URL.Path, req.Header.Get("Idempotency-Key"), body})
		status, reply := r.status, r.reply
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}
	r.mux.HandleFunc("/", h)
	return r
}

func (r *recorder) set(status int, reply string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.reply = status, reply
}

func (r *recorder) recorded() []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func keys(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

// ADR 0047: every call of issuer.Issuer goes to Drizzle's sub-account routes.
func TestAdapter_UsesSubAccountPaths(t *testing.T) {
	r := newRecorder(t, http.StatusOK, "")
	c := drizzle.New(clock.NewFake(now))
	ctx := context.Background()
	steps := []struct {
		status int
		reply  string
		call   func() error
	}{
		{http.StatusCreated, `{"subaccount":{"id":"ag-1","status":"active","allocation":{"status":"none"}}}`, func() error {
			_, err := c.Onboard(ctx, r.conn(), issuer.AgentSpec{ID: "gw-agent-1", Name: "A"})
			return err
		}},
		{http.StatusOK, `{"id":"ag-1","status":"active","balance":{"available_minor":0,"held_minor":0}}`, func() error {
			_, err := c.Balance(ctx, r.conn(), "ag-1")
			return err
		}},
		{http.StatusOK, `{"id":"ag-1"}`, func() error { return c.SyncRules(ctx, r.conn(), "ag-1", issuer.Rules{}) }},
		{http.StatusOK, `{"id":"ag-1"}`, func() error { return c.Freeze(ctx, r.conn(), "ag-1", true) }},
		{http.StatusCreated, `{}`, func() error { return c.Allocate(ctx, r.conn(), "ag-1", 10_000, "k1") }},
		{http.StatusCreated, `{}`, func() error { return c.Return(ctx, r.conn(), "ag-1", 10_000, "k2") }},
		{http.StatusCreated, `{"number":"` + testCard + `"}`, func() error {
			_, err := c.ReplaceCard(ctx, r.conn(), "ag-1")
			return err
		}},
		{http.StatusAccepted, `{"id":"ag-1"}`, func() error { return c.Offboard(ctx, r.conn(), "ag-1") }},
	}
	for i, s := range steps {
		r.set(s.status, s.reply)
		if err := s.call(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	want := []string{
		"POST /v1/accounts/" + accountID + "/sub-accounts",
		"GET /v1/sub-accounts/ag-1",
		"PATCH /v1/sub-accounts/ag-1",
		"PATCH /v1/sub-accounts/ag-1",
		"POST /v1/sub-accounts/ag-1/allocations",
		"POST /v1/sub-accounts/ag-1/returns",
		"POST /v1/sub-accounts/ag-1/card",
		"DELETE /v1/sub-accounts/ag-1",
	}
	var got []string
	for _, c := range r.recorded() {
		got = append(got, c.method+" "+c.path)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("calls =\n%v\nwant\n%v", got, want)
	}
}

func TestSyncRules_NilExpiryLeavesItAndListsAreNeverSent_B13(t *testing.T) {
	r := newRecorder(t, http.StatusOK, `{"id":"ag-1","status":"active"}`)
	c := drizzle.New(clock.NewFake(now))
	ctx := context.Background()
	if err := c.SyncRules(ctx, r.conn(), "ag-1", issuer.Rules{PerPurchaseCapMicros: 1_234_567, DailyLimitMicros: 5_000}); err != nil {
		t.Fatal(err)
	}
	expiry := now.Add(48 * time.Hour)
	if err := c.SyncRules(ctx, r.conn(), "ag-1", issuer.Rules{PerPurchaseCapMicros: 10_000, DailyLimitMicros: 20_000, ExpiresAt: &expiry}); err != nil {
		t.Fatal(err)
	}
	got := r.recorded()
	if len(got) != 2 || got[0].method != http.MethodPatch || got[0].path != "/v1/sub-accounts/ag-1" {
		t.Fatalf("calls = %+v, want two PATCH /v1/sub-accounts/ag-1", got)
	}
	if k := keys(got[0].body); !slices.Equal(k, []string{"daily_limit_minor", "per_txn_limit_minor"}) {
		t.Errorf("first body keys = %v, want only the two limits", k)
	}
	if got[0].body["per_txn_limit_minor"] != float64(123) || got[0].body["daily_limit_minor"] != float64(1) {
		t.Errorf("first body = %v, want 123 and 1 cents", got[0].body)
	}
	if k := keys(got[1].body); !slices.Equal(k, []string{"daily_limit_minor", "expires_at", "per_txn_limit_minor"}) {
		t.Errorf("second body keys = %v, want the limits and the expiry", k)
	}
	if got[1].body["expires_at"] != expiry.Format(time.RFC3339) {
		t.Errorf("expires_at = %v, want %s", got[1].body["expires_at"], expiry.Format(time.RFC3339))
	}
}

func TestReplaceCard_SendsAFreshKeyEachCall(t *testing.T) {
	r := newRecorder(t, http.StatusCreated, `{"id":"card-1","number":"`+testCard+`","last4":"0002","expiry":"3012"}`)
	c := drizzle.New(clock.NewFake(now))
	for range 2 {
		card, err := c.ReplaceCard(context.Background(), r.conn(), "ag-1")
		if err != nil {
			t.Fatal(err)
		}
		if card.Number != testCard || card.Last4 != "0002" || card.Expiry != "3012" {
			t.Fatalf("card (last four %q, expiry %q): want the number, last four and expiry from the reply", card.Last4, card.Expiry)
		}
	}
	got := r.recorded()
	if len(got) != 2 || got[0].method != http.MethodPost || got[0].path != "/v1/sub-accounts/ag-1/card" {
		t.Fatalf("calls = %+v, want two POST /v1/sub-accounts/ag-1/card", got)
	}
	if got[0].key == "" || got[0].key == got[1].key {
		t.Errorf("keys %q and %q: want two different keys, so a repeat is never answered without the number", got[0].key, got[1].key)
	}
}

func TestReplaceCard_ReplyWithoutANumber_IsUnavailable(t *testing.T) {
	r := newRecorder(t, http.StatusCreated, `{"id":"card-1","last4":"0002","expiry":"3012"}`)
	_, err := drizzle.New(clock.NewFake(now)).ReplaceCard(context.Background(), r.conn(), "ag-1")
	if !errors.Is(err, issuer.ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
}

func TestAllocate_PassesTheCallersKey_AndRefusesSubCentLocally(t *testing.T) {
	r := newRecorder(t, http.StatusCreated, `{"transaction_id":"t","subaccount_id":"ag-1","kind":"allocation","amount_minor":123}`)
	c := drizzle.New(clock.NewFake(now))
	ctx := context.Background()
	if err := c.Allocate(ctx, r.conn(), "ag-1", 1_230_000, "owner-key-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Return(ctx, r.conn(), "ag-1", 10_000, "owner-key-2"); err != nil {
		t.Fatal(err)
	}
	got := r.recorded()
	want := []call{
		{http.MethodPost, "/v1/sub-accounts/ag-1/allocations", "owner-key-1", map[string]any{"amount_minor": float64(123)}},
		{http.MethodPost, "/v1/sub-accounts/ag-1/returns", "owner-key-2", map[string]any{"amount_minor": float64(1)}},
	}
	if len(got) != 2 {
		t.Fatalf("calls = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].method != want[i].method || got[i].path != want[i].path || got[i].key != want[i].key || !maps.Equal(got[i].body, want[i].body) {
			t.Errorf("call %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	for _, micros := range []int64{12_345, 0, -10_000} {
		if err := c.Allocate(ctx, r.conn(), "ag-1", micros, "k"); !errors.Is(err, issuer.ErrInvalidRequest) {
			t.Errorf("Allocate %d micros: got %v, want ErrInvalidRequest", micros, err)
		}
		if err := c.Return(ctx, r.conn(), "ag-1", micros, "k"); !errors.Is(err, issuer.ErrInvalidRequest) {
			t.Errorf("Return %d micros: got %v, want ErrInvalidRequest", micros, err)
		}
	}
	if n := len(r.recorded()); n != 2 {
		t.Errorf("%d calls, want 2: an amount refused locally sends nothing", n)
	}
}

func TestOnboard_RepeatWithoutNumber_IsNotAnError(t *testing.T) {
	const repeat = `{"subaccount":{"id":"ag-1","status":"active","allocation":{"requested_minor":500,"status":"allocated"}},` +
		`"card":{"id":"card-1","last4":"0002","expiry":"3012"}}`
	r := newRecorder(t, http.StatusOK, repeat)
	c := drizzle.New(clock.NewFake(now))
	spec := issuer.AgentSpec{ID: "gw-agent-1", Name: "Agent", OpeningAllocationMicros: 5_000_000,
		Rules: issuer.Rules{PerPurchaseCapMicros: 10_000, DailyLimitMicros: 10_000}}
	got, err := c.Onboard(context.Background(), r.conn(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// links.Onboard asks for a new card when Card is nil, so a reply without a number must give nil.
	if got.ID != "ag-1" || got.Status != issuer.StatusActive || got.Allocation != issuer.AllocationAllocated || got.Card != nil {
		t.Fatalf("Onboard = %+v, want agent ag-1, active, allocated, and no card", got)
	}

	r.set(http.StatusCreated, `{"subaccount":{"id":"ag-2","status":"active","allocation":{"requested_minor":500,"status":"refused"}},`+
		`"card":{"id":"card-2","number":"`+testCard+`","last4":"0002","expiry":"3012"}}`)
	got, err = c.Onboard(context.Background(), r.conn(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got.Allocation != issuer.AllocationRefused || got.Card == nil || got.Card.Number != testCard || got.Card.Expiry != "3012" {
		t.Fatalf("Onboard = %+v, want a refused allocation and the card with its number", got)
	}

	calls := r.recorded()
	if calls[0].method != http.MethodPost || calls[0].path != "/v1/accounts/"+accountID+"/sub-accounts" {
		t.Fatalf("call = %s %s, want POST /v1/accounts/%s/sub-accounts", calls[0].method, calls[0].path, accountID)
	}
	want := map[string]any{"name": "Agent", "reference": "gw-agent-1", "per_txn_limit_minor": float64(1),
		"daily_limit_minor": float64(1), "opening_allocation_minor": float64(500)}
	if !maps.Equal(calls[0].body, want) {
		t.Errorf("body = %v, want %v (no expiry when there is none)", calls[0].body, want)
	}
}

func TestBalance_ReadsStatusAndBothAmounts(t *testing.T) {
	r := newRecorder(t, http.StatusOK, `{"id":"ag-1","status":"frozen","balance":{"posted_minor":5000,"held_minor":3500,"available_minor":1500}}`)
	got, err := drizzle.New(clock.NewFake(now)).Balance(context.Background(), r.conn(), "ag-1")
	if err != nil {
		t.Fatal(err)
	}
	if got != (issuer.Balance{AvailableMicros: 15_000_000, HeldMicros: 35_000_000, Status: issuer.StatusFrozen}) {
		t.Fatalf("Balance = %+v", got)
	}
	if calls := r.recorded(); calls[0].method != http.MethodGet || calls[0].path != "/v1/sub-accounts/ag-1" {
		t.Fatalf("call = %+v, want GET /v1/sub-accounts/ag-1", calls[0])
	}
}

func TestFreezeAndOffboard_SendTheirRequests(t *testing.T) {
	r := newRecorder(t, http.StatusOK, `{"id":"ag-1","status":"frozen"}`)
	c := drizzle.New(clock.NewFake(now))
	ctx := context.Background()
	if err := c.Freeze(ctx, r.conn(), "ag-1", true); err != nil {
		t.Fatal(err)
	}
	if err := c.Freeze(ctx, r.conn(), "ag-1", false); err != nil {
		t.Fatal(err)
	}
	r.set(http.StatusAccepted, `{"id":"ag-1","status":"closing"}`)
	if err := c.Offboard(ctx, r.conn(), "ag-1"); err != nil {
		t.Fatal(err)
	}
	got := r.recorded()
	if len(got) != 3 || !maps.Equal(got[0].body, map[string]any{"status": "frozen"}) || !maps.Equal(got[1].body, map[string]any{"status": "active"}) ||
		got[2].method != http.MethodDelete || got[2].path != "/v1/sub-accounts/ag-1" {
		t.Fatalf("calls = %+v, want PATCH frozen, PATCH active, DELETE", got)
	}
}

func TestErrors_StatusAndReasonMapToSentinels(t *testing.T) {
	freeze := func(c *drizzle.Client, conn issuer.Connection) error {
		return c.Freeze(context.Background(), conn, "ag-1", true)
	}
	offboard := func(c *drizzle.Client, conn issuer.Connection) error {
		return c.Offboard(context.Background(), conn, "ag-1")
	}
	onboard := func(c *drizzle.Client, conn issuer.Connection) error {
		_, err := c.Onboard(context.Background(), conn, issuer.AgentSpec{ID: "gw", Name: "A"})
		return err
	}
	const agent = `{"subaccount":{"id":"ag-1","status":"active","allocation":{"status":"none"}}}`
	cases := []struct {
		name   string
		call   func(*drizzle.Client, issuer.Connection) error
		status int
		reply  string
		want   error
	}{
		{"200 on a PATCH", freeze, 200, `{"id":"ag-1"}`, nil},
		{"400", freeze, 400, `{"reason":"invalid_request","message":"m"}`, issuer.ErrInvalidRequest},
		{"401", freeze, 401, `{"reason":"unauthorized","message":"m"}`, issuer.ErrBroken},
		{"403", freeze, 403, `{"reason":"forbidden","message":"m"}`, issuer.ErrMissingScope},
		{"404", freeze, 404, `{"reason":"not_found","message":"m"}`, issuer.ErrNotFound},
		{"409 idempotency_conflict", onboard, 409, `{"reason":"idempotency_conflict","message":"m"}`, issuer.ErrConflict},
		{"409 invalid_state", freeze, 409, `{"reason":"invalid_state","message":"m"}`, issuer.ErrInvalidState},
		{"409 other reason", freeze, 409, `{"reason":"something_else","message":"m"}`, issuer.ErrInvalidState},
		{"409 without a body", freeze, 409, ``, issuer.ErrInvalidState},
		{"422 insufficient_funds", freeze, 422, `{"reason":"insufficient_funds","message":"m"}`, issuer.ErrInsufficientFunds},
		{"422 other reason", freeze, 422, `{"reason":"invalid_request","message":"m"}`, issuer.ErrInvalidRequest},
		{"429", freeze, 429, `{"reason":"slow_down","message":"m"}`, issuer.ErrUnavailable},
		{"500", freeze, 500, `{"reason":"internal_error","message":"m"}`, issuer.ErrUnavailable},
		{"503", freeze, 503, `{"reason":"ledger_unavailable","message":"m"}`, issuer.ErrUnavailable},
		{"302", freeze, 302, ``, issuer.ErrUnavailable},
		{"201 where 200 is expected", freeze, 201, `{"id":"ag-1"}`, issuer.ErrUnavailable},
		{"200 that is not JSON", freeze, 200, `not json`, issuer.ErrUnavailable},
		{"202 on Offboard", offboard, 202, `{"id":"ag-1","status":"closing"}`, nil},
		{"200 on Offboard", offboard, 200, `{"id":"ag-1","status":"closing"}`, issuer.ErrUnavailable},
		{"201 on Onboard", onboard, 201, agent, nil},
		{"200 on Onboard", onboard, 200, agent, nil},
		{"202 on Onboard", onboard, 202, agent, issuer.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecorder(t, tc.status, tc.reply)
			err := tc.call(drizzle.New(clock.NewFake(now)), r.conn())
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestErrors_NeverCarryTheReplyBody_P4(t *testing.T) {
	leak := `{"reason":"insufficient_funds","message":"` + clientSecret + ` ` + testCard + `"}`
	for _, status := range []int{400, 409, 422, 500, 200} {
		r := newRecorder(t, status, leak)
		_, err := drizzle.New(clock.NewFake(now)).ReplaceCard(context.Background(), r.conn(), "ag-1")
		if err == nil {
			t.Fatalf("status %d: no error", status)
		}
		if strings.Contains(err.Error(), clientSecret) || strings.Contains(err.Error(), testCard) || strings.Contains(err.Error(), "insufficient_funds") {
			t.Errorf("status %d: the error copies the reply body", status)
		}
	}
}

func TestEveryBearerCall_Unauthorised_DropsTheCachedToken_B21(t *testing.T) {
	r := newRecorder(t, http.StatusOK, `{"id":"ag-1","status":"active","balance":{"available_minor":1,"held_minor":0}}`)
	c := drizzle.New(clock.NewFake(now))
	ctx := context.Background()
	if _, err := c.Balance(ctx, r.conn(), "ag-1"); err != nil {
		t.Fatal(err)
	}
	r.rejectTokens.Store(true)
	if _, err := c.Balance(ctx, r.conn(), "ag-1"); !errors.Is(err, issuer.ErrBroken) {
		t.Fatalf("got %v, want ErrBroken", err)
	}
	r.rejectTokens.Store(false)
	if _, err := c.Balance(ctx, r.conn(), "ag-1"); err != nil {
		t.Fatal(err)
	}
	if n := r.tokens.Load(); n != 2 {
		t.Fatalf("%d token requests, want 2: the rejected token must not be reused", n)
	}
}

func TestVerify_ReturnsAvailable_WithTheFreshToken(t *testing.T) {
	s := newStub(t)
	c := drizzle.New(clock.NewFake(now))
	if _, err := c.Account(context.Background(), s.conn()); err != nil { // caches a token Verify must not use
		t.Fatal(err)
	}
	conn := s.conn()
	conn.AccountID = "" // linking verifies a pair before the gateway knows its account
	got, err := c.Verify(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != accountID || got.AvailableMicros != 123_450_000 {
		t.Fatalf("Verify = %+v, want account %s with 123,450,000 micros", got, accountID)
	}
	if n := s.tokens.Load(); n != 2 {
		t.Fatalf("%d token requests, want 2: one for Account and a fresh one for Verify", n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bearers) != 3 || s.bearers[1] != "Bearer token-2" || s.bearers[2] != "Bearer token-2" {
		t.Fatalf("bearers = %v, want Verify to read /v1/me and the account with its own fresh token", s.bearers)
	}
}
