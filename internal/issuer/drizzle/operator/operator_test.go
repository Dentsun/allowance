package operator_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
