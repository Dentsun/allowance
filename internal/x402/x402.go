// Package x402 reads and writes the x402 v2 HTTP headers for the exact scheme. It holds no keys and makes no
// network calls: signing is internal/wallet, and the seller side is examples/seller (ADR 0016).
package x402

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Header names of the HTTP transport.
const (
	HeaderRequired  = "PAYMENT-REQUIRED"
	HeaderSignature = "PAYMENT-SIGNATURE"
	HeaderResponse  = "PAYMENT-RESPONSE"
)

const (
	// Version is the only protocol version this client speaks.
	Version = 2
	// SchemeExact is the only scheme this client signs.
	SchemeExact = "exact"

	transferEIP3009 = "eip3009"
	// A seller's header is untrusted input. Real ones are well under 2 KiB.
	maxHeaderBytes = 64 << 10
)

// ResourceInfo describes what is being sold.
type ResourceInfo struct {
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
}

// Requirements is one way the seller will accept payment. Extra is kept unparsed and echoed back in the
// payment, because a seller compares the echoed option with its own after parsing it.
type Requirements struct {
	Scheme            string          `json:"scheme"`
	Network           string          `json:"network"`
	Amount            string          `json:"amount"`
	Asset             string          `json:"asset"`
	PayTo             string          `json:"payTo"`
	MaxTimeoutSeconds int             `json:"maxTimeoutSeconds"`
	Extra             json.RawMessage `json:"extra,omitempty"`
}

// PaymentRequired is the decoded PAYMENT-REQUIRED header of a 402 reply.
type PaymentRequired struct {
	X402Version int            `json:"x402Version"`
	Error       string         `json:"error,omitempty"`
	Resource    ResourceInfo   `json:"resource"`
	Accepts     []Requirements `json:"accepts"`
}

// Authorization is the EIP-3009 transferWithAuthorization message. Every number is a decimal string and the
// nonce is 0x-prefixed hex, as the scheme's examples show.
type Authorization struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	ValidAfter  string `json:"validAfter"`
	ValidBefore string `json:"validBefore"`
	Nonce       string `json:"nonce"`
}

// ExactEVMPayload is the scheme-specific part of a payment: the signature (r, s, v with v 27 or 28) and what it signs.
type ExactEVMPayload struct {
	Signature     string        `json:"signature"`
	Authorization Authorization `json:"authorization"`
}

// PaymentPayload is the content of the PAYMENT-SIGNATURE header.
type PaymentPayload struct {
	X402Version int             `json:"x402Version"`
	Resource    *ResourceInfo   `json:"resource,omitempty"`
	Accepted    Requirements    `json:"accepted"`
	Payload     ExactEVMPayload `json:"payload"`
}

// Settlement is the content of the PAYMENT-RESPONSE header.
type Settlement struct {
	Success     bool   `json:"success"`
	ErrorReason string `json:"errorReason,omitempty"`
	Payer       string `json:"payer,omitempty"`
	Transaction string `json:"transaction"`
	Network     string `json:"network"`
}

// Network is the CAIP-2 name of an EVM chain.
func Network(chainID int64) string { return "eip155:" + strconv.FormatInt(chainID, 10) }

// ParsePaymentRequired decodes a PAYMENT-REQUIRED header.
func ParsePaymentRequired(header string) (PaymentRequired, error) {
	var pr PaymentRequired
	if err := decode(header, &pr); err != nil {
		return PaymentRequired{}, fmt.Errorf("x402: PAYMENT-REQUIRED: %w", err)
	}
	if pr.X402Version != Version {
		return PaymentRequired{}, fmt.Errorf("x402: PAYMENT-REQUIRED: version %d is not supported", pr.X402Version)
	}
	if len(pr.Accepts) == 0 {
		return PaymentRequired{}, errors.New("x402: PAYMENT-REQUIRED: no payment options")
	}
	return pr, nil
}

// Select returns the first option this client can pay: scheme exact, the given network and asset, and the
// EIP-3009 transfer method (the default when the seller names none).
func (p PaymentRequired) Select(network, asset string) (Requirements, bool) {
	for _, o := range p.Accepts {
		if o.Scheme == SchemeExact && o.Network == network && strings.EqualFold(o.Asset, asset) && o.transferMethod() == transferEIP3009 {
			return o, true
		}
	}
	return Requirements{}, false
}

func (r Requirements) transferMethod() string {
	var extra struct {
		Method string `json:"assetTransferMethod"`
	}
	if len(r.Extra) == 0 {
		return transferEIP3009
	}
	if json.Unmarshal(r.Extra, &extra) != nil {
		return ""
	}
	if extra.Method == "" {
		return transferEIP3009
	}
	return extra.Method
}

// AmountMicro returns the amount in token base units. USDC has 6 decimals, so base units are micros. Only a
// positive run of digits that fits int64 is accepted: no sign, space, fraction, exponent or leading zero.
func (r Requirements) AmountMicro() (int64, error) {
	s := r.Amount
	if s == "" || s[0] == '0' || strings.Trim(s, "0123456789") != "" {
		return 0, errors.New("x402: amount is not a positive whole number")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.New("x402: amount does not fit in 64 bits")
	}
	return n, nil
}

// EncodePayment builds the PAYMENT-SIGNATURE header value.
func EncodePayment(p PaymentPayload) (string, error) { return encode(p) }

// ParsePayment decodes a PAYMENT-SIGNATURE header, for a seller.
func ParsePayment(header string) (PaymentPayload, error) {
	var p PaymentPayload
	if err := decode(header, &p); err != nil {
		return PaymentPayload{}, fmt.Errorf("x402: PAYMENT-SIGNATURE: %w", err)
	}
	if p.X402Version != Version || p.Payload.Signature == "" {
		return PaymentPayload{}, errors.New("x402: PAYMENT-SIGNATURE: wrong version or no signature")
	}
	return p, nil
}

// EncodeSettlement builds the PAYMENT-RESPONSE header value, for a seller.
func EncodeSettlement(s Settlement) (string, error) { return encode(s) }

// ParseSettlement decodes a PAYMENT-RESPONSE header.
func ParseSettlement(header string) (Settlement, error) {
	var s Settlement
	if err := decode(header, &s); err != nil {
		return Settlement{}, fmt.Errorf("x402: PAYMENT-RESPONSE: %w", err)
	}
	return s, nil
}

// PaymentRequiredHeader builds the PAYMENT-REQUIRED header value, for a seller.
func PaymentRequiredHeader(p PaymentRequired) (string, error) { return encode(p) }

func encode(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func decode(header string, v any) error {
	if header == "" || len(header) > maxHeaderBytes {
		return errors.New("empty or too large")
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return errors.New("not base64")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		return errors.New("not valid JSON of the expected shape")
	}
	if dec.More() {
		return errors.New("data after the JSON value")
	}
	return nil
}
