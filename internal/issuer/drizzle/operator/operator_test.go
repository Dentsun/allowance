package operator_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Dentsun/allowance/internal/issuer/drizzle/operator"
)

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
