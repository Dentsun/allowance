package tasks

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRedact_KeepsTxHashWalletAddressAndIDs(t *testing.T) {
	in := map[string]any{
		"payment_ref":  "0x" + strings.Repeat("4242", 16),
		"address":      "0x4242424242424242424242424242424242424242",
		"purchase_id":  "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
		"digits_uuid":  "42424242-4242-4242-4242-424242424242",
		"amount":       "1234.50",
		"amount_micro": 4242424242424242,
		"hex":          "ab4242424242424242cd",
	}
	raw, _ := json.Marshal(in)
	if got := Redact(raw); string(got) != string(raw) {
		t.Errorf("Redact changed safe values:\n got %s\nwant %s", got, raw)
	}
}

func TestRedact_RemovesSecrets(t *testing.T) {
	key := "alw_" + strings.Repeat("A1b2", 10) + "xyz"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl"
	in := map[string]any{
		"body":          `{"client_secret":"s3cret","note":"key ` + key + `"}`,
		"header":        "Authorization: Bearer tok3n",
		"card":          "pay with 4242 4242 4242 4242 now",
		"card_hyphens":  "4242-4242-4242-4242",
		"card_plain":    "4242424242424242",
		"jwt":           jwt,
		"nested":        []any{map[string]any{"Password": "hunter2", "cvv": 123}},
		"Authorization": "Basic abc",
	}
	raw, _ := json.Marshal(in)
	got := string(Redact(raw))
	for _, secret := range []string{key, jwt, "s3cret", "tok3n", "4242 4242", "4242-4242", "4242424242424242", "hunter2", "123", "Basic abc"} {
		if strings.Contains(got, secret) {
			t.Errorf("%q survived: %s", secret, got)
		}
	}
	if !strings.Contains(got, `"note`) {
		t.Errorf("redaction dropped plain text: %s", got)
	}
}

func TestRedact_LuhnInvalidRunIsKept(t *testing.T) {
	raw := []byte(`{"order":"4242424242424241"}`)
	if got := Redact(raw); string(got) != string(raw) {
		t.Errorf("a run that fails the Luhn check was redacted: %s", got)
	}
}

// ADR 0074: a tool result that carries a checkout profile keeps only the city, the region and the country. Address
// lines, postal code, phone and email are dropped, as an object and inside JSON that travels as a string; a wallet
// address and a product name stay.
func TestRedact_RemovesProfileFields(t *testing.T) {
	profile := map[string]any{
		"buyer": map[string]any{"full_name": "Ada Lovelace", "email": "ada@example.com", "phone_number": "+15551234567"},
		"fulfillment_details": map[string]any{"address": map[string]any{
			"name": "Ada Lovelace", "line_one": "1 Test Street", "line_two": "Apt 2", "city": "Springfield", "state": "OR",
			"postal_code": "97477", "country": "US",
		}},
		"profile": map[string]any{"phone": "+15550000000", "region": "OR"},
	}
	asString, _ := json.Marshal(profile)
	in := map[string]any{
		"object":  profile,
		"body":    string(asString),
		"address": "0x4242424242424242424242424242424242424242",
		"item":    map[string]any{"name": "Black tee, size M"},
	}
	raw, _ := json.Marshal(in)
	got := string(Redact(raw))
	for _, personal := range []string{"ada@example.com", "+15551234567", "+15550000000", "1 Test Street", "Apt 2", "97477"} {
		if strings.Contains(got, personal) {
			t.Errorf("%q survived: %s", personal, got)
		}
	}
	for _, kept := range []string{"Springfield", `"OR"`, `\"OR\"`, `"US"`, `\"US\"`, "0x4242424242424242424242424242424242424242", "Black tee, size M"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%s was removed: %s", kept, got)
		}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatal(err)
	}
	address := out["object"].(map[string]any)["fulfillment_details"].(map[string]any)["address"].(map[string]any)
	for _, k := range []string{"line_one", "line_two", "postal_code"} {
		if address[k] != redacted {
			t.Errorf("address %s = %v, want %s", k, address[k], redacted)
		}
	}
	if buyer := out["object"].(map[string]any)["buyer"].(map[string]any); buyer["email"] != redacted || buyer["phone_number"] != redacted {
		t.Errorf("buyer %v", buyer)
	}
}
