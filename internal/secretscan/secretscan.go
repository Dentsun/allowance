// Package secretscan looks for secrets in text a run produced: tool results, activity rows and gateway logs (P4). It
// finds the exact values it is told about, and anything shaped like an agent key, a webhook secret, a JWT or a card number. A Finding
// says where and what kind, never the value, so a failing scan does not copy the leak into the test output.
package secretscan

import (
	"fmt"
	"regexp"
	"strings"
)

// Kinds of finding for a value that matched by its shape.
const (
	KindAgentKey      = "agent key"
	KindWebhookSecret = "webhook secret"
	KindJWT           = "jwt"
	KindCardNumber    = "card number"
)

// minKnownLen keeps a blank or tiny known value from matching everything.
const minKnownLen = 8

// JWT and Card are shared with the activity log's redaction, so what the log removes and what the scan looks for agree.
// Card matches card shapes only (contiguous, 4-4-4-4(-3) and 4-6-5), so a UUID whose groups are all digits is left alone;
// a match is a card number when it also passes Luhn.
var (
	JWT  = regexp.MustCompile(`eyJ[0-9A-Za-z_-]*\.[0-9A-Za-z_-]+\.[0-9A-Za-z_-]*`)
	Card = regexp.MustCompile(`\b(?:\d{13,19}|\d{4} \d{4} \d{4} \d{4}(?: \d{3})?|\d{4}-\d{4}-\d{4}-\d{4}(?:-\d{3})?|\d{4} \d{6} \d{5}|\d{4}-\d{6}-\d{5})\b`)
	// A whole key, so the 8-character prefix the gateway stores and shows is not a finding.
	agentKey      = regexp.MustCompile(`alw_[0-9A-Za-z]{43}`)
	webhookSecret = regexp.MustCompile(`whsec_[0-9A-Za-z]{43}`)
)

// Source is one named piece of text to scan.
type Source struct{ Name, Text string }

// Known is a secret the run is known to hold. Label names it in a finding. A value that is hex (with or without 0x) is
// matched in any case and with or without the 0x.
type Known struct{ Label, Value string }

// Finding is one secret found. Kind is the label of a known value or one of the Kind constants. A known value that
// cannot be searched for is a Finding with no Source, so a bad setup fails the scan and does not pass it.
type Finding struct {
	Source string
	Line   int
	Kind   string
}

func (f Finding) String() string { return fmt.Sprintf("%s line %d: %s", f.Source, f.Line, f.Kind) }

// Scan returns every secret found in the corpus, in order. A line that holds a known value is not also searched for
// shapes, so one secret is one finding.
func Scan(corpus []Source, known []Known) []Finding {
	var out []Finding
	needles := make([]string, len(known))
	for i, k := range known {
		needles[i] = strings.ToLower(strings.TrimPrefix(k.Value, "0x"))
		if len(needles[i]) < minKnownLen {
			out = append(out, Finding{Kind: fmt.Sprintf("known value %q is empty or shorter than %d characters", k.Label, minKnownLen)})
			needles[i] = ""
		}
	}
	for _, src := range corpus {
		for n, line := range strings.Split(src.Text, "\n") {
			low := strings.ToLower(line)
			hit := false
			for i, k := range known {
				if needles[i] != "" && strings.Contains(low, needles[i]) {
					out = append(out, Finding{Source: src.Name, Line: n + 1, Kind: k.Label})
					hit = true
				}
			}
			if !hit {
				out = append(out, shapes(src.Name, n+1, line)...)
			}
		}
	}
	return out
}

func shapes(source string, line int, text string) []Finding {
	var out []Finding
	add := func(kind string, n int) {
		for range n {
			out = append(out, Finding{Source: source, Line: line, Kind: kind})
		}
	}
	add(KindAgentKey, len(agentKey.FindAllStringIndex(text, -1)))
	add(KindWebhookSecret, len(webhookSecret.FindAllStringIndex(text, -1)))
	add(KindJWT, len(JWT.FindAllStringIndex(text, -1)))
	cards := 0
	for _, run := range Card.FindAllString(text, -1) {
		if Luhn(run) {
			cards++
		}
	}
	add(KindCardNumber, cards)
	return out
}

// Luhn reports whether the digits in s pass the Luhn check; spaces and hyphens are skipped.
func Luhn(s string) bool {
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
