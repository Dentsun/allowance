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
	if os.Getenv("OPERATOR_FAKE_DRIZZLECTL") == "1" {
		fmt.Fprintln(os.Stderr, fakeDrizzlectlOutput)
		os.Exit(3)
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
