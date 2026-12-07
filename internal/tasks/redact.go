package tasks

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

const redacted = "[redacted]"

// secretKeys are the object keys whose values are dropped whole, matched without regard to case.
var secretKeys = map[string]bool{
	"authorization": true, "password": true, "secret": true, "client_secret": true, "api_key": true,
	"private_key": true, "card_number": true, "cvc": true, "cvv": true,
}

var (
	agentKeyPattern = regexp.MustCompile(`alw_[0-9A-Za-z]+`)
	jwtPattern      = regexp.MustCompile(`eyJ[0-9A-Za-z_-]*\.[0-9A-Za-z_-]+\.[0-9A-Za-z_-]*`)
	bearerPattern   = regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;]+`)
	// A secret field inside JSON that travels as a string, such as a pay_x402 body.
	secretFieldPattern = regexp.MustCompile(`(?i)"(authorization|password|secret|client_secret|api_key|private_key|card_number|cvc|cvv)"\s*:\s*"(?:[^"\\]|\\.)*"`)
	// Card shapes only (contiguous, 4-4-4-4(-3) and 4-6-5), so a UUID whose groups are all digits is left alone.
	cardPattern = regexp.MustCompile(`\b(?:\d{13,19}|\d{4} \d{4} \d{4} \d{4}(?: \d{3})?|\d{4}-\d{4}-\d{4}-\d{4}(?:-\d{3})?|\d{4} \d{6} \d{5}|\d{4}-\d{6}-\d{5})\b`)
)

// Redact returns the JSON with agent keys, JWTs, bearer tokens, Luhn-valid card numbers and the values of secret
// fields replaced by "[redacted]". Transaction hashes, addresses, UUIDs and amounts are left alone. Input that is not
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
	s = jwtPattern.ReplaceAllString(s, redacted)
	s = bearerPattern.ReplaceAllString(s, "Bearer "+redacted)
	return cardPattern.ReplaceAllStringFunc(s, func(run string) string {
		if luhn(run) {
			return redacted
		}
		return run
	})
}

// luhn reports whether the digits in s pass the Luhn check; spaces and hyphens are skipped.
func luhn(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		d := int(s[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
