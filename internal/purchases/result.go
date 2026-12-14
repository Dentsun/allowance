package purchases

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/reasons"
)

// The statuses of a Result that are not purchase statuses.
const (
	StatusFree    = "free"    // the seller did not ask for payment, so nothing was bought and nothing is recorded
	StatusPending = "pending" // the payment is not settled yet: send the same request ID (or checkout session) to ask again
	// StatusAwaitingConfirmation is the purchase's own status: it waits for the owner's confirmation, and nothing is paid until then.
	StatusAwaitingConfirmation = "awaiting_confirmation"
)

// The Decline rules the pay flows add to budget's.
const (
	RulePayee    = "payee"     // the seller's payee differs from the one on file
	RuleProfile  = "profile"   // the owner's checkout profile lacks the fields in Subject (ADR 0074)
	RuleMerchant = "merchant"  // the shop's merchant ID differs from its descriptor's
	RuleCardCode = "card_code" // the card issuer declined; Subject is the response code when it is two digits
)

const (
	sameIDAdvice   = " Send it again with the same request ID."
	newIDAdvice    = " Send it again with a new request ID."
	checkoutAdvice = " Call pay_checkout again for this checkout session."
)

// cardCode is the only form of a shop's response code that reaches a sentence.
var cardCode = regexp.MustCompile(`^[0-9]{2}$`)

// advice is the retry sentence for a rail: a checkout is retried by its session, an x402 payment by a request ID that
// is the same while the outcome is open and new once it has failed.
func advice(rail string, sameID bool) string {
	switch {
	case rail == "checkout":
		return checkoutAdvice
	case sameID:
		return sameIDAdvice
	}
	return newIDAdvice
}

// SellerResponse is what the seller sent back, kept as data. Body is UTF-8 text, or base64 when Encoding says so.
// Truncated is set when the seller sent more than was kept.
type SellerResponse struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        string `json:"body"`
	Encoding    string `json:"encoding,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// Result is the answer to a pay request. Status is approved, declined, paid_no_delivery, expired, refunded, pending
// or free. Every field comes from the stored purchase or from gateway sentences, never from seller text, except
// SellerResponse, which is the seller's reply as data.
type Result struct {
	Status         string
	PurchaseID     uuid.UUID
	Reason         reasons.Reason
	Retryable      bool
	Message        string
	Amount         string
	Currency       string
	Source         string
	PaymentRef     string
	OrderID        string // the shop's order, for an approved or refunded card checkout
	SellerResponse *SellerResponse
}

// payment is the non-secret record of the signed authorization, kept in the purchase's raw detail. The wallet
// address is the payer; the nonce is derived from the purchase ID.
type payment struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Nonce       string `json:"nonce"`
	ValidBefore int64  `json:"valid_before"`
}

// settlementDetail records how a payment was settled, for the owner reading the purchase.
type settlementDetail struct {
	ResolvedBy  string         `json:"resolved_by,omitempty"` // caller or reconciler; empty on a reply stored before settlement
	ReplyStatus int            `json:"reply_status,omitempty"`
	ReplyReason reasons.Reason `json:"reply_reason,omitempty"`
}

// stored is the shape of a purchase's raw detail.
type stored struct {
	Decline        *budget.Decline   `json:"decline,omitempty"`
	Payment        *payment          `json:"payment,omitempty"`
	Checkout       *checkoutRecord   `json:"checkout,omitempty"`
	SellerResponse *SellerResponse   `json:"seller_response,omitempty"`
	Settlement     *settlementDetail `json:"settlement,omitempty"`
}

func parseRaw(raw []byte) stored {
	var s stored
	_ = json.Unmarshal(raw, &s) // a raw detail that does not parse reads as empty: the row's own columns still answer
	return s
}

// DeclineOf returns the rule, reason and values stored on a declined purchase, or nil.
func DeclineOf(raw []byte) *budget.Decline { return parseRaw(raw).Decline }

// resultFor builds the answer from a stored purchase. First calls, replays and waiting duplicates all use it,
// so a replay equals the first answer.
func resultFor(p db.GetPurchaseRow) Result {
	st := parseRaw(p.Raw)
	r := Result{PurchaseID: p.ID, Amount: money.Format(p.AmountMicro), Currency: p.Currency, Source: p.Source}
	switch p.Status {
	case "approved":
		r.Status, r.PaymentRef, r.OrderID, r.SellerResponse = "approved", p.PaymentRef, p.OrderID, st.SellerResponse
	case "refunded":
		r.Status, r.PaymentRef, r.OrderID, r.SellerResponse = "refunded", p.PaymentRef, p.OrderID, st.SellerResponse
		r.Message = "The shop refunded this purchase. The money returns through the card issuer, and the amount no longer counts against the daily limit."
	case "paid_no_delivery":
		r.Status, r.Reason, r.PaymentRef, r.SellerResponse = "paid_no_delivery", reasons.SellerError, p.PaymentRef, st.SellerResponse
		r.Message = "The payment was sent and the seller did not deliver. It will not be paid again."
	case "expired":
		r.Status, r.Reason, r.Retryable, r.SellerResponse = "expired", reasons.PaymentExpired, true, st.SellerResponse
		r.Message = MessageFor(budget.Decline{Reason: reasons.PaymentExpired}, p.Currency) + advice(p.Rail, false)
		if st.Settlement != nil && st.Settlement.ReplyStatus >= 400 && st.Settlement.ReplyReason != "" {
			r.Message = fmt.Sprintf("The seller refused the payment (HTTP %d, %s). ", st.Settlement.ReplyStatus, st.Settlement.ReplyReason) + r.Message
		}
	case "declined":
		d := budget.Decline{Reason: reasons.Reason(p.Reason)}
		if st.Decline != nil {
			d = *st.Decline
		}
		r.Status, r.Reason, r.Retryable, r.Message = "declined", d.Reason, d.Reason.Retryable(), MessageFor(d, p.Currency)
		if r.Retryable {
			r.Message += advice(p.Rail, false)
		}
	case "awaiting_confirmation":
		r.Status = StatusAwaitingConfirmation
		r.Message = "Your owner has to confirm this purchase before it is paid, and nothing has been paid yet." + advice(p.Rail, true)
	case "reserved", "paying":
		r.Status, r.Reason, r.Retryable = StatusPending, reasons.ProcessorUnavailable, true
		r.Message = "The payment is still being settled." + advice(p.Rail, true)
	default:
		r.Status, r.Reason, r.Message = p.Status, reasons.Unknown, MessageFor(budget.Decline{Reason: reasons.Unknown}, p.Currency)
	}
	return r
}

// unrecorded is the answer to a failure before any purchase was written: nothing was reserved or paid.
func unrecorded(reason reasons.Reason) Result { return unrecordedOn("x402", "USDC", reason) }

// unrecordedCheckout is unrecorded for a card checkout, whose retry names the session.
func unrecordedCheckout(reason reasons.Reason) Result { return unrecordedOn("checkout", "USD", reason) }

// unrecordedProfile is the answer to a card checkout refused because the owner's checkout profile lacks the missing
// fields, named by the gateway's own field names. Only the owner can fix it, so it is not retryable.
func unrecordedProfile(missing []string) Result {
	d := budget.Decline{Reason: reasons.ProfileIncomplete, Rule: RuleProfile, Subject: strings.Join(missing, ", ")}
	return Result{Status: "declined", Reason: reasons.ProfileIncomplete, Message: MessageFor(d, "USD")}
}

func unrecordedOn(rail, currency string, reason reasons.Reason) Result {
	r := Result{Status: "declined", Reason: reason, Retryable: reason.Retryable(), Message: MessageFor(budget.Decline{Reason: reason}, currency)}
	if r.Retryable {
		r.Message += advice(rail, true)
	}
	return r
}

// MessageFor writes the sentence an agent reads for a decline. It is built from the rule, the reason and the
// numbers the gateway checked, never from text a seller, an issuer or the chain sent. currency is the purchase's own
// (USD for a card checkout, USDC for an x402 payment); the wallet-funds rule only applies to a wallet, so it is always USDC.
func MessageFor(d budget.Decline, currency string) string {
	amt := func(key string) string { return money.Format(d.Values[key]) + " " + currency }
	usdc := func(key string) string { return money.Format(d.Values[key]) + " USDC" }
	switch d.Rule {
	case budget.RuleFrozen:
		return "This agent is frozen by its owner."
	case budget.RuleExpired:
		return "This agent expired at " + d.Subject + "."
	case budget.RuleAllowedSellers:
		return fmt.Sprintf("The seller %s is not on this agent's allowed list.", d.Subject)
	case budget.RuleBlockedCategory:
		return fmt.Sprintf("The category %s is blocked for this agent.", d.Subject)
	case budget.RulePerPurchaseCap:
		return fmt.Sprintf("The amount %s is over the per-purchase cap of %s.", amt("amount_micro"), amt("cap_micro"))
	case budget.RuleDailyLimit:
		return fmt.Sprintf("The amount %s does not fit the daily limit of %s, of which %s is used.", amt("amount_micro"), amt("limit_micro"), amt("used_micro"))
	case budget.RuleFunds:
		return fmt.Sprintf("The amount %s is more than the %s available in the wallet.", usdc("amount_micro"), usdc("available_micro"))
	case RulePayee:
		return "The seller's payee address is not the one on file for this seller."
	case RuleMerchant:
		return "The shop's merchant ID is not the one on file for this seller."
	case RuleProfile:
		return "Your owner's checkout profile is missing " + d.Subject + ", so goods cannot be shipped. Ask your owner to complete it on the Profile page, then call pay_checkout again."
	case RuleCardCode:
		if cardCode.MatchString(d.Subject) {
			return "The card issuer declined the payment (response code " + d.Subject + ")."
		}
		return "The card issuer declined the payment."
	}
	switch d.Reason {
	case reasons.InsufficientFunds:
		return "The wallet does not hold enough for this payment."
	case reasons.LimitExceeded:
		return "This payment is over a spending limit."
	case reasons.SellerNotAllowed:
		return "This agent may not pay this seller."
	case reasons.AgentFrozen:
		return "This agent is frozen by its owner."
	case reasons.AgentExpired:
		return "This agent has expired."
	case reasons.NoFundingSource:
		return "No funding source is connected for this payment."
	case reasons.PaymentMismatch:
		return "The seller's payment terms differ from what is on file."
	case reasons.SellerError:
		return "The seller did not accept the payment or offered no payment option this gateway supports."
	case reasons.PaymentExpired:
		return "The signed payment was not used in time and has been cancelled."
	case reasons.ProcessorUnavailable:
		return "The payment service did not answer in time."
	case reasons.ProfileIncomplete:
		return "Your owner's checkout profile is incomplete, so goods cannot be shipped."
	case reasons.ConfirmationRejected:
		return "Your owner rejected this purchase, so nothing was paid."
	case reasons.ConfirmationExpired:
		return "Your owner did not answer in time, so this purchase was cancelled and nothing was paid."
	case reasons.SellerTermsChanged:
		return "The seller's offer changed while your owner was deciding, so nothing was paid."
	}
	return "The payment failed for a reason the gateway does not recognise."
}
