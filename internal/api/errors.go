package api

import (
	"log/slog"
	"net/http"
)

// Error reasons. The message for each is a fixed sentence: never library, database or seller text.
const (
	reasonInvalidRequest       = "invalid_request"
	reasonUnauthorized         = "unauthorized"
	reasonInvalidCredentials   = "invalid_credentials" //nolint:gosec // a reason name, not a credential
	reasonNotFound             = "not_found"
	reasonMethodNotAllowed     = "method_not_allowed"
	reasonEmailTaken           = "email_taken"
	reasonAgentClosed          = "agent_closed"
	reasonAgentNotActive       = "agent_not_active"
	reasonPurchaseNotWaiting   = "purchase_not_waiting"
	reasonIdempotencyConflict  = "idempotency_conflict"
	reasonPreconditionFailed   = "precondition_failed"
	reasonRequestTooLarge      = "request_too_large"
	reasonConnectionRejected   = "connection_rejected"
	reasonMissingScope         = "missing_scope"
	reasonAccountNotSingle     = "account_not_single"
	reasonConnectionInUse      = "connection_in_use"
	reasonIssuerUnavailable    = "issuer_unavailable"
	reasonNoConnection         = "no_connection"
	reasonAlreadyConnected     = "already_connected"
	reasonNotConnected         = "not_connected"
	reasonIssuerConflict       = "issuer_conflict"
	reasonInsufficientFunds    = "insufficient_funds"
	reasonTaskOpen             = "task_open"
	reasonTaskNotOpen          = "task_not_open"
	reasonBalanceUnavailable   = "balance_unavailable"
	reasonInsufficientWallet   = "insufficient_wallet_funds"
	reasonWithdrawalsOff       = "withdrawals_off"
	reasonWebhooksOff          = "webhooks_off"
	reasonChainUnavailable     = "chain_unavailable"
	reasonWalletAddressTaken   = "wallet_address_taken"
	reasonCustodyNotOffered    = "custody_not_offered"
	reasonCustodyUnavailable   = "custody_unavailable"
	reasonConfirmAlways        = "confirm_must_be_always"
	reasonNotGatewayHeld       = "wallet_not_gateway_held"
	reasonSignatureRequired    = "signature_required"
	reasonSignatureNotExpected = "signature_not_expected"
	reasonSignatureInvalid     = "signature_invalid"
	reasonTooManySignups       = "too_many_signups"
	reasonTooManyLogins        = "too_many_logins"
	reasonTooManyCalls         = "too_many_calls"
	reasonInternalError        = "internal_error"
)

var messages = map[string]string{ //nolint:gosec // fixed sentences, not credentials
	reasonInvalidRequest:       "The request is not valid.",
	reasonUnauthorized:         "A valid bearer token is required.",
	reasonInvalidCredentials:   "The email or password is wrong.",
	reasonNotFound:             "Not found.",
	reasonMethodNotAllowed:     "This method is not allowed on this path.",
	reasonEmailTaken:           "An owner with this email already exists.",
	reasonAgentClosed:          "This agent is closed.",
	reasonAgentNotActive:       "This agent is frozen, closed or expired, so its purchase keeps waiting.",
	reasonPurchaseNotWaiting:   "This purchase is not waiting for a confirmation, or its wait has run out.",
	reasonIdempotencyConflict:  "This Idempotency-Key was already used for a different request.",
	reasonPreconditionFailed:   "The allowed-seller list changed since it was read. Read the agent again and retry.",
	reasonRequestTooLarge:      "The request body is too large.",
	reasonConnectionRejected:   "The issuer did not accept this client ID and secret.",
	reasonMissingScope:         "The issuer's client does not have the sub-accounts scope.",
	reasonAccountNotSingle:     "The client's customer must have exactly one account at the issuer.",
	reasonConnectionInUse:      "Agents are still connected through this issuer connection.",
	reasonIssuerUnavailable:    "The issuer could not be reached or answered with an error. Try again.",
	reasonNoConnection:         "The owner has no active connection to this issuer.",
	reasonAlreadyConnected:     "This agent is already connected to an issuer, or was and is closed.",
	reasonNotConnected:         "This agent is not connected to an issuer card.",
	reasonIssuerConflict:       "The issuer refused this request for the agent's state. Repeat the original request or wait for the agent to settle.",
	reasonInsufficientFunds:    "There is not enough money at the issuer for this move.",
	reasonTaskOpen:             "This agent already has an open task. Stop it or wait for it to end.",
	reasonTaskNotOpen:          "This task has ended, or for a cost report, has not been claimed yet.",
	reasonBalanceUnavailable:   "The wallet balance could not be read in time. Try again.",
	reasonInsufficientWallet:   "The wallet balance, less open reservations and pending withdrawals, is below this amount.",
	reasonWithdrawalsOff:       "Withdrawals are not available on this gateway.",
	reasonWebhooksOff:          "Webhooks are not available on this gateway.",
	reasonChainUnavailable:     "The chain could not be read. Try again.",
	reasonWalletAddressTaken:   "Another agent already uses this wallet address.",
	reasonCustodyNotOffered:    "This gateway does not offer this custody kind.",
	reasonCustodyUnavailable:   "The custody provider could not be reached or answered with an error. Try again.",
	reasonConfirmAlways:        "This agent's wallet is owner-held, so every purchase waits for a confirmation: confirm can only be always.",
	reasonNotGatewayHeld:       "This agent's wallet is owner-held: the gateway holds no key for it and cannot sign for it.",
	reasonSignatureRequired:    "This payment is from your own wallet: read it with GET /v1/purchases/{id}/payment, sign it and confirm with valid_before and signature.",
	reasonSignatureNotExpected: "This purchase is confirmed without a body: the gateway pays it.",
	reasonSignatureInvalid:     "The signature is not your wallet's signature of this payment, or valid_before is not 30 to 300 seconds ahead. Read the payment again and sign it.",
	reasonTooManySignups:       "Too many sign-ups from this address. Try again later.",
	reasonTooManyLogins:        "Too many log-in attempts. Try again later.",
	reasonTooManyCalls:         "Too many calls from this agent. Try again later.",
	reasonInternalError:        "Something went wrong on the server.",
}

func writeError(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, Error{Reason: reason, Message: messages[reason]})
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, reasonUnauthorized)
}

// writeInternal logs the cause (never a body, token or header) and answers a fixed 500.
func writeInternal(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), what, "error", err)
	writeError(w, http.StatusInternalServerError, reasonInternalError)
}
