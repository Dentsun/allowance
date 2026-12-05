// Package reasons holds the eleven reasons an agent can be given for a declined or failed payment, with their
// retry flags. The tables that map card codes, HTTP replies and chain errors onto them belong to the pay flow.
package reasons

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
)

// Retryable reports whether the same request may succeed if sent again later.
func (r Reason) Retryable() bool {
	switch r {
	case SellerError, PaymentExpired, ProcessorUnavailable:
		return true
	}
	return false
}
