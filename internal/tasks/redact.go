package tasks

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Dentsun/allowance/internal/secretscan"
)

const redacted = "[redacted]"

// secretKeys are the object keys whose values are dropped whole, matched without regard to case.
var secretKeys = map[string]bool{
	"authorization": true, "password": true, "secret": true, "client_secret": true, "api_key": true,
	"private_key": true, "card_number": true, "cvc": true, "cvv": true,
	// Personal fields of a checkout profile (ADR 0074); city, region and country stay.
	"line_one": true, "line_two": true, "postal_code": true, "phone": true, "phone_number": true, "email": true,
}

var (
	agentKeyPattern = regexp.MustCompile(`alw_[0-9A-Za-z]+`)
	bearerPattern   = regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;]+`)
	// A secret field inside JSON that travels as a string, such as a pay_x402 body.
	secretFieldPattern = regexp.MustCompile(`(?i)"(authorization|password|secret|client_secret|api_key|private_key|card_number|cvc|cvv|line_one|line_two|postal_code|phone|phone_number|email)"\s*:\s*"(?:[^"\\]|\\.)*"`)
)

// Redact returns the JSON with agent keys, JWTs, bearer tokens, Luhn-valid card numbers and the values of secret and
// personal fields (address lines, postal code, phone, email) replaced by "[redacted]". Transaction hashes, wallet
// addresses, UUIDs, amounts, names, cities and regions are left alone. Input that is not
// JSON comes back as one redacted string, so nothing unchecked is stored.
func Redact(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return []byte(`"` + redacted + `"`)
	}
	out, err := json.Marshal(redactValue(v))
	if err != nil {
		return []byte(`"` + redacted + `"`)
	}
	return out
}

func redactValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			if secretKeys[strings.ToLower(k)] {
				x[k] = redacted
			} else {
				x[k] = redactValue(item)
			}
		}
	case []any:
		for i, item := range x {
			x[i] = redactValue(item)
		}
	case string:
		return redactString(x)
	}
	return v
}

func redactString(s string) string {
	s = secretFieldPattern.ReplaceAllString(s, `"$1":"`+redacted+`"`)
	s = agentKeyPattern.ReplaceAllString(s, redacted)
	s = secretscan.JWT.ReplaceAllString(s, redacted)
	s = bearerPattern.ReplaceAllString(s, "Bearer "+redacted)
	return secretscan.Card.ReplaceAllStringFunc(s, func(run string) string {
		if secretscan.Luhn(run) {
			return redacted
		}
		return run
	})
}
