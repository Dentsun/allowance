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
