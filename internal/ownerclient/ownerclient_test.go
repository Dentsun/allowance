package ownerclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func TestClient_SignUpLoginCreateListAndPatch(t *testing.T) {
	keys := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/owners", func(w http.ResponseWriter, r *http.Request) {
		keys[r.Header.Get("Idempotency-Key")] = true
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"session-token","expires_at":"2030-01-01T00:00:00Z"}`))
	})
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer session-token" {
				http.Error(w, `{"reason":"unauthorized","message":"no"}`, http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("POST /v1/agents", authed(func(w http.ResponseWriter, r *http.Request) {
		keys[r.Header.Get("Idempotency-Key")] = true
		var in api.AgentCreate
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name != "a" {
			t.Errorf("create body: %+v, %v", in, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"0190a000-0000-7000-8000-000000000001","key":"alw_x","name":"a","wallet_address":"0xabc"}`))
	}))
	mux.HandleFunc("GET /v1/agents", authed(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"0190a000-0000-7000-8000-000000000001","name":"a"}]`))
	}))
	mux.HandleFunc("PATCH /v1/agents/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		keys[r.Header.Get("Idempotency-Key")] = true
		var in api.AgentUpdate
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Frozen == nil || !*in.Frozen {
			t.Errorf("patch body: %+v, %v", in, err)
		}
		_, _ = w.Write([]byte(`{"id":"0190a000-0000-7000-8000-000000000001","name":"a","status":"frozen"}`))
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()
	if _, err := c.ListAgents(ctx); !IsStatus(err, http.StatusUnauthorized) {
		t.Fatalf("before login: %v, want a 401", err)
	}
	if err := c.SignUp(ctx, "a@example.com", "a long enough password"); err != nil { //nolint:gosec // test value
		t.Fatal(err)
	}
	if err := c.Login(ctx, "a@example.com", "a long enough password"); err != nil { //nolint:gosec // test value
		t.Fatal(err)
	}
	agent, err := c.CreateAgent(ctx, api.AgentCreate{Name: "a", Rules: api.RulesInput{PerPurchase: "1.50", Daily: "10"}})
	if err != nil || agent.Key != "alw_x" {
		t.Fatalf("create: %+v, %v", agent, err)
	}
	list, err := c.ListAgents(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v, %v", list, err)
	}
	frozen := true
	if _, err := c.PatchAgent(ctx, agent.Id, api.AgentUpdate{Frozen: &frozen}); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 {
		t.Errorf("%d distinct idempotency keys for 3 mutating calls, want 3: a repeated key would replay the first reply", len(keys))
	}
}

func TestClient_ErrorsCarryTheReasonAndNeverTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"email_taken","message":"fixed sentence"}`))
	}))
	defer srv.Close()
	err := New(srv.URL).SignUp(context.Background(), "a@example.com", "a long enough password") //nolint:gosec // test value
	if !IsStatus(err, http.StatusConflict) || err.Error() != "gateway answered 409 email_taken" {
		t.Fatalf("error = %v", err)
	}
}

func TestClient_SetDeliveryAddress(t *testing.T) {
	var got api.OwnerUpdate
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/v1/owners/me" {
			t.Errorf("%s %s, want PATCH /v1/owners/me", r.Method, r.URL.Path)
		}
		key = r.Header.Get("Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	if err := New(srv.URL).SetDeliveryAddress(context.Background(), "0x90f79bf6eb2c4f870365e785982e1f101e93b906"); err != nil {
		t.Fatal(err)
	}
	if got.DeliveryAddress != "0x90f79bf6eb2c4f870365e785982e1f101e93b906" || key == "" {
		t.Errorf("body %+v, idempotency key %q", got, key)
	}
}

func TestClient_PutProfile(t *testing.T) {
	var got api.ProfileInput
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/profile" {
			t.Errorf("%s %s, want PUT /v1/profile", r.Method, r.URL.Path)
		}
		key = r.Header.Get("Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	in := api.ProfileInput{Name: "Scenario Owner", Email: "o@example.com", LineOne: "1 Test Street", City: "Springfield", Region: "OR", PostalCode: "97477", Country: "US"}
	if err := New(srv.URL).PutProfile(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got != in || key == "" {
		t.Errorf("body %+v, idempotency key %q", got, key)
	}
}

func TestClient_ListActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/agents/0190a000-0000-7000-8000-000000000001/activity" || r.URL.Query().Get("limit") != "200" {
			t.Errorf("%s %s, want GET .../activity?limit=200", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(`[{"id":"0190a000-0000-7000-8000-000000000002","task_id":null,"kind":"tool_call","tool":"get_budget","input":{},"output":{"x":1},"created_at":"2030-01-01T00:00:00Z"}]`))
	}))
	defer srv.Close()
	rows, err := New(srv.URL).ListActivity(context.Background(), uuid.MustParse("0190a000-0000-7000-8000-000000000001"))
	if err != nil || len(rows) != 1 || rows[0].Tool != "get_budget" {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
}

func TestClient_ListEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/events" || r.URL.Query().Get("after") != "7" || r.Header.Get("Idempotency-Key") != "" {
			t.Errorf("%s %s, want GET /v1/events?after=7 with no Idempotency-Key", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(`{"events":[{"seq":8,"id":"0190a000-0000-7000-8000-000000000003","type":"purchase.approved","created_at":"2030-01-01T00:00:00Z","data":{"purchase":{"id":"p"}}}],"next_after":8}`))
	}))
	defer srv.Close()
	page, err := New(srv.URL).ListEvents(context.Background(), 7)
	if err != nil || len(page.Events) != 1 || page.Events[0].Seq != 8 || page.Events[0].Type != "purchase.approved" || page.NextAfter != 8 {
		t.Fatalf("page = %+v, %v", page, err)
	}
}
