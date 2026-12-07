package operator_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/issuer/drizzle/operator"
)

const fakeDrizzlectlOutput = "fake-drizzlectl-output-must-not-leak"

// TestMain lets the test binary stand in for drizzlectl: a child started with OPERATOR_FAKE_DRIZZLECTL set prints
// to stderr and fails, as a broken funding command would.
func TestMain(m *testing.M) {
	switch os.Getenv("OPERATOR_FAKE_DRIZZLECTL") {
	case "1":
		fmt.Fprintln(os.Stderr, fakeDrizzlectlOutput)
		os.Exit(3)
	case "close-day":
		fmt.Println("business_date 2026-12-05 status computed records 1 net 3500")
		fmt.Println("business_date 2026-12-06 status settled records 2 net 4100")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestLedgerInvariantOK_ReadsTheVerdict(t *testing.T) {
	cases := []struct {
		name, body string
		ok, err    bool
	}{
		{"intact", "# HELP ledger_invariant_ok x\nledger_invariant_ok 1\nledger_invariant_failures_total 0\n", true, false},
		{"broken now", "ledger_invariant_ok 0\nledger_invariant_failures_total 1\n", false, false},
		{"broken earlier", "ledger_invariant_ok 1\nledger_invariant_failures_total 2\n", false, false},
		{"no check yet", "# HELP ledger_invariant_ok No check has run yet.\nledger_invariant_failures_total 0\n", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer srv.Close()
			ok, err := operator.LedgerInvariantOK(context.Background(), srv.URL)
			if ok != tc.ok || (err != nil) != tc.err {
				t.Fatalf("got %v, %v; want %v and an error %v", ok, err, tc.ok, tc.err)
			}
		})
	}
}

// ADR 0047: the operator makes clients with the sub-accounts scope and finds a sub-account by its reference.
func TestCustomer_UsesSubAccountContract(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"customer_id":"c1","account_id":"a1"}`))
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"t"}`))
	})
	mux.HandleFunc("POST /v1/api-clients", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Scopes []string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || !slices.Equal(in.Scopes, []string{"sub-accounts"}) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"cl1","secret":"s"}`))
	})
	mux.HandleFunc("GET /v1/accounts/a1/sub-accounts", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"subaccounts":[{"id":"other","reference":"gw-0"},{"id":"s1","reference":"gw-1"}]}`))
	})
	mux.HandleFunc("GET /v1/sub-accounts/s1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"s1","reference":"gw-1","status":"active","balance":{"available_minor":700}}`))
	})
	mux.HandleFunc("PATCH /v1/sub-accounts/s1", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx := context.Background()
	c, err := operator.New(srv.URL, "").SignUp(ctx, "a@example.com", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.NewAPIClient(ctx, "smoke"); err != nil {
		t.Fatal(err)
	}
	s, err := c.SubAccountByRef(ctx, "gw-1")
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "s1" || s.Reference != "gw-1" || s.Balance.AvailableMinor != 700 {
		t.Fatalf("SubAccountByRef = %+v, want s1 with 700 available", s)
	}
	if err := c.PatchSubAccount(ctx, s.ID, map[string]string{"status": "frozen"}); err != nil {
		t.Fatal(err)
	}
}

func TestFund_FailedCommand_ErrorHoldsAmountAndStatusOnly(t *testing.T) {
	t.Setenv("OPERATOR_FAKE_DRIZZLECTL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	err = operator.New("http://127.0.0.1:1", exe).Fund(context.Background(), "acct", 1234, "key")
	if err == nil {
		t.Fatal("Fund returned nil for a failing drizzlectl")
	}
	if msg := err.Error(); strings.Contains(msg, fakeDrizzlectlOutput) || !strings.Contains(msg, "12.34") || !strings.Contains(msg, "exit status 3") {
		t.Fatalf("error %q: want the amount and exit status, and none of the command's output", msg)
	}
}

func TestCloseDay_ReturnsTheLastBatchStatus(t *testing.T) {
	t.Setenv("OPERATOR_FAKE_DRIZZLECTL", "close-day")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status, err := operator.New("http://127.0.0.1:1", exe).CloseDay(context.Background())
	if err != nil || status != "settled" {
		t.Fatalf("CloseDay = %q, %v; want the last line's status, settled", status, err)
	}
}

func TestCloseDay_FailedCommand_ErrorHoldsTheExitStatusOnly(t *testing.T) {
	t.Setenv("OPERATOR_FAKE_DRIZZLECTL", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_, err = operator.New("http://127.0.0.1:1", exe).CloseDay(context.Background())
	if err == nil || strings.Contains(err.Error(), fakeDrizzlectlOutput) || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("error = %v, want the exit status and none of the command's output", err)
	}
}

func TestTraceServices_FindsEveryResourceInEitherTempoShape(t *testing.T) {
	v1 := `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"shop3"}}]}},
		{"resource":{"attributes":[{"key":"telemetry.sdk.name","value":{"stringValue":"opentelemetry"}},{"key":"service.name","value":{"stringValue":"allowance-gateway"}}]}}]}`
	v2 := `{"trace":{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"card-auth"}}]}},
		{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"card-auth"}}]}}]}}`
	for name, tc := range map[string]struct {
		body string
		want string
	}{"batches": {v1, "allowance-gateway,shop3"}, "resourceSpans": {v2, "card-auth"}} {
		var path string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { path = r.URL.Path; _, _ = w.Write([]byte(tc.body)) }))
		got, err := operator.TraceServices(context.Background(), srv.URL, "0af7651916cd43dd8448eb211c80319c")
		srv.Close()
		if err != nil || strings.Join(got, ",") != tc.want || path != "/api/traces/0af7651916cd43dd8448eb211c80319c" {
			t.Errorf("%s: got %v, %v from %s; want %s", name, got, err, path, tc.want)
		}
	}
}

func TestTraceServices_NotIngestedYetIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := operator.TraceServices(context.Background(), srv.URL, "0af7651916cd43dd8448eb211c80319c"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("error = %v, want one naming the 404", err)
	}
}
