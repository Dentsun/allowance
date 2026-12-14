// Package reasons holds the fifteen reasons an agent can be given for a declined or failed payment, with their
// retry flags, and the tables that map HTTP replies, transport errors, issuer errors and card response codes onto them.
package reasons

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/Dentsun/allowance/internal/issuer"
)

// Reason is what an agent is told when a payment does not go through.
type Reason string

const (
	InsufficientFunds    Reason = "insufficient_funds"
	LimitExceeded        Reason = "limit_exceeded"
	SellerNotAllowed     Reason = "seller_not_allowed"
	AgentFrozen          Reason = "agent_frozen"
	AgentExpired         Reason = "agent_expired"
	NoFundingSource      Reason = "no_funding_source"
	PaymentMismatch      Reason = "payment_mismatch"
	SellerError          Reason = "seller_error"
	PaymentExpired       Reason = "payment_expired"
	ProcessorUnavailable Reason = "processor_unavailable"
	Unknown              Reason = "unknown"
	ProfileIncomplete    Reason = "profile_incomplete" // the owner's checkout profile lacks a required field (ADR 0074)
	// The owner's answer to a purchase that waited for a confirmation, and a seller that changed its offer meanwhile (ADR 0082).
	ConfirmationRejected Reason = "confirmation_rejected"
	ConfirmationExpired  Reason = "confirmation_expired"
	SellerTermsChanged   Reason = "seller_terms_changed"
)

// Retryable reports whether the same request may succeed if sent again later.
func (r Reason) Retryable() bool {
	switch r {
	case SellerError, PaymentExpired, ProcessorUnavailable, ConfirmationExpired, SellerTermsChanged:
		return true
	}
	return false
}

// FromHTTPStatus maps a seller's HTTP status to a reason: a timeout status is a processor problem, any other
// error status is the seller's, and a status below 400 is not an error at all.
func FromHTTPStatus(status int) Reason {
	switch {
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return ProcessorUnavailable
	case status >= http.StatusBadRequest:
		return SellerError
	}
	return Unknown
}

// FromTransport maps a failed seller call (no reply at all) to a reason: a timeout is a processor problem and
// anything else, such as a refused connection, is the seller's.
func FromTransport(err error) Reason {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return ProcessorUnavailable
	}
	return SellerError
}

// FromIssuer maps an error from an issuer call to a reason: a broken connection or a missing scope means the
// card cannot be used, a timeout or outage is retryable, and anything the gateway does not expect is unknown.
func FromIssuer(err error) Reason {
	switch {
	case errors.Is(err, issuer.ErrBroken), errors.Is(err, issuer.ErrMissingScope):
		return NoFundingSource
	case errors.Is(err, issuer.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		return ProcessorUnavailable
	case errors.Is(err, issuer.ErrInsufficientFunds):
		return InsufficientFunds
	}
	return Unknown
}

// FromCardCode maps the response code of a declined card payment to a reason. Code 14 (no such card) within moments
// of onboarding is the issuer still opening the card, so it is retryable; later it means the agent has no usable card.
// A code the gateway does not know is unknown.
func FromCardCode(code string, justOnboarded bool) Reason {
	switch code {
	case "51":
		return InsufficientFunds
	case "61":
		return LimitExceeded
	case "57":
		return SellerNotAllowed
	case "62":
		return AgentFrozen
	case "54":
		return AgentExpired
	case "14":
		if justOnboarded {
			return ProcessorUnavailable
		}
		return NoFundingSource
	case "05", "12", "13", "30":
		return SellerError
	case "91", "96":
		return ProcessorUnavailable
	}
	return Unknown
}
