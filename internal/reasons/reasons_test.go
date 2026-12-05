package reasons_test

import (
	"testing"

	"github.com/Dentsun/allowance/internal/reasons"
)

func TestReasons_AllElevenWithRetryFlags(t *testing.T) {
	table := []struct {
		r     reasons.Reason
		name  string
		retry bool
	}{
		{reasons.InsufficientFunds, "insufficient_funds", false},
		{reasons.LimitExceeded, "limit_exceeded", false},
		{reasons.SellerNotAllowed, "seller_not_allowed", false},
		{reasons.AgentFrozen, "agent_frozen", false},
		{reasons.AgentExpired, "agent_expired", false},
		{reasons.NoFundingSource, "no_funding_source", false},
		{reasons.PaymentMismatch, "payment_mismatch", false},
		{reasons.SellerError, "seller_error", true},
		{reasons.PaymentExpired, "payment_expired", true},
		{reasons.ProcessorUnavailable, "processor_unavailable", true},
		{reasons.Unknown, "unknown", false},
	}
	if len(table) != 11 {
		t.Fatalf("table has %d reasons, want 11", len(table))
	}
	seen := map[reasons.Reason]bool{}
	for _, tc := range table {
		if string(tc.r) != tc.name {
			t.Errorf("reason %q, want %q", tc.r, tc.name)
		}
		if got := tc.r.Retryable(); got != tc.retry {
			t.Errorf("%s: Retryable() = %v, want %v", tc.r, got, tc.retry)
		}
		seen[tc.r] = true
	}
	if len(seen) != 11 {
		t.Errorf("%d distinct reasons, want 11", len(seen))
	}
}
