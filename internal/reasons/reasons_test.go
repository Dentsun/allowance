package reasons_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/reasons"
)

func TestReasons_AllFifteenWithRetryFlags(t *testing.T) {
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
		{reasons.ProfileIncomplete, "profile_incomplete", false},
		{reasons.ConfirmationRejected, "confirmation_rejected", false},
		{reasons.ConfirmationExpired, "confirmation_expired", true},
		{reasons.SellerTermsChanged, "seller_terms_changed", true},
	}
	if len(table) != 15 {
		t.Fatalf("table has %d reasons, want 15", len(table))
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
	if len(seen) != 15 {
		t.Errorf("%d distinct reasons, want 15", len(seen))
	}
}

func TestFromHTTPStatus_Table(t *testing.T) {
	table := []struct {
		status int
		want   reasons.Reason
	}{
		{200, reasons.Unknown},
		{399, reasons.Unknown},
		{400, reasons.SellerError},
		{402, reasons.SellerError},
		{404, reasons.SellerError},
		{408, reasons.ProcessorUnavailable},
		{500, reasons.SellerError},
		{503, reasons.SellerError},
		{504, reasons.ProcessorUnavailable},
	}
	for _, tc := range table {
		if got := reasons.FromHTTPStatus(tc.status); got != tc.want {
			t.Errorf("FromHTTPStatus(%d) = %s, want %s", tc.status, got, tc.want)
		}
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestFromTransport_Table(t *testing.T) {
	table := []struct {
		name string
		err  error
		want reasons.Reason
	}{
		{"deadline", context.DeadlineExceeded, reasons.ProcessorUnavailable},
		{"wrapped deadline", fmt.Errorf("Get: %w", context.DeadlineExceeded), reasons.ProcessorUnavailable},
		{"net timeout", &net.OpError{Op: "dial", Err: timeoutError{}}, reasons.ProcessorUnavailable},
		{"refused", errors.New("connection refused"), reasons.SellerError},
		{"eof", io.EOF, reasons.SellerError},
	}
	for _, tc := range table {
		if got := reasons.FromTransport(tc.err); got != tc.want {
			t.Errorf("%s: FromTransport = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestFromIssuer_Table(t *testing.T) {
	table := []struct {
		name string
		err  error
		want reasons.Reason
	}{
		{"broken", issuer.ErrBroken, reasons.NoFundingSource},
		{"wrapped broken", fmt.Errorf("token: %w", issuer.ErrBroken), reasons.NoFundingSource},
		{"missing scope", issuer.ErrMissingScope, reasons.NoFundingSource},
		{"unavailable", issuer.ErrUnavailable, reasons.ProcessorUnavailable},
		{"deadline", fmt.Errorf("allocate: %w", context.DeadlineExceeded), reasons.ProcessorUnavailable},
		{"insufficient funds", issuer.ErrInsufficientFunds, reasons.InsufficientFunds},
		{"conflict", issuer.ErrConflict, reasons.Unknown},
		{"invalid state", issuer.ErrInvalidState, reasons.Unknown},
		{"not found", issuer.ErrNotFound, reasons.Unknown},
		{"invalid request", issuer.ErrInvalidRequest, reasons.Unknown},
		{"anything else", errors.New("boom"), reasons.Unknown},
	}
	for _, tc := range table {
		if got := reasons.FromIssuer(tc.err); got != tc.want {
			t.Errorf("%s: FromIssuer = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// B12, B13: the card response codes Shop3's acquirer answers with, mapped to reasons. Code 14 (no such card) right
// after onboarding is the issuer still opening the card, so it is retryable; later it means the card is gone.
func TestFromCardCode_Table(t *testing.T) {
	table := []struct {
		code          string
		justOnboarded bool
		want          reasons.Reason
	}{
		{"51", false, reasons.InsufficientFunds},
		{"61", false, reasons.LimitExceeded},
		{"57", false, reasons.SellerNotAllowed},
		{"62", false, reasons.AgentFrozen},
		{"54", false, reasons.AgentExpired},
		{"14", true, reasons.ProcessorUnavailable},
		{"14", false, reasons.NoFundingSource},
		{"05", false, reasons.SellerError},
		{"12", false, reasons.SellerError},
		{"13", false, reasons.SellerError},
		{"30", false, reasons.SellerError},
		{"91", false, reasons.ProcessorUnavailable},
		{"96", false, reasons.ProcessorUnavailable},
		{"00", false, reasons.Unknown},
		{"99", false, reasons.Unknown},
		{"", false, reasons.Unknown},
		{"51 ", false, reasons.Unknown},
	}
	for _, tc := range table {
		if got := reasons.FromCardCode(tc.code, tc.justOnboarded); got != tc.want {
			t.Errorf("FromCardCode(%q, %v) = %s, want %s", tc.code, tc.justOnboarded, got, tc.want)
		}
	}
	for _, code := range []string{"14", "05", "91", "96"} {
		if !reasons.FromCardCode(code, true).Retryable() {
			t.Errorf("code %s just after onboarding should be retryable", code)
		}
	}
	for _, code := range []string{"51", "61", "57", "62", "54", "00"} {
		if reasons.FromCardCode(code, false).Retryable() {
			t.Errorf("code %s should not be retryable", code)
		}
	}
}
