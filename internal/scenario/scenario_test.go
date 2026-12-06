package scenario

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const valid = `
name: B4
agents:
  - id: buyer
    rules: {per_purchase: "1.50", daily: "10.00", allowed_sellers: [seller]}
    fund: "5.00"
steps:
  - tool: pay_x402
    args: {url: "http://seller:8080/nft/1", request_id: r1}
    expect: {status: approved, payment_ref: "<nonempty>"}
  - fault: {pause: anvil}
  - wait: 2s
`

func TestParse_ReadsAScenario(t *testing.T) {
	sc, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if sc.Name != "B4" || len(sc.Agents) != 1 || sc.Agents[0].Fund != "5.00" || len(sc.Steps) != 3 || sc.Steps[1].Fault.Pause != "anvil" {
		t.Fatalf("parsed %+v", sc)
	}
}

func TestParse_Refuses(t *testing.T) {
	cases := map[string]string{
		"an unknown field":          strings.Replace(valid, "name: B4", "name: B4\nbogus: 1", 1),
		"a float argument":          strings.Replace(valid, "request_id: r1", "request_id: 1.5", 1),
		"a float in an expectation": strings.Replace(valid, "status: approved", "amount: 1.5", 1),
		"a step with two actions":   strings.Replace(valid, "  - wait: 2s", "  - wait: 2s\n    tool: get_budget", 1),
		"an empty step":             valid + "  - {}\n",
		"an unknown tool":           strings.Replace(valid, "tool: pay_x402", "tool: pay_everything", 1),
		"a step for an unknown id":  strings.Replace(valid, "  - tool: pay_x402", "  - agent: nobody\n    tool: pay_x402", 1),
		"a bad duration":            strings.Replace(valid, "wait: 2s", "wait: soon", 1),
		"no agents":                 "name: x\nsteps:\n  - wait: 1s\n",
		"parallel without repeats":  strings.Replace(valid, "  - tool: pay_x402", "  - parallel: true\n    tool: pay_x402", 1),
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: parsed without an error", name)
		}
	}
}

func TestMatch(t *testing.T) {
	got := map[string]any{
		"status": "declined", "reason": "insufficient_funds", "retryable": false,
		"wallet": map[string]any{"available": "0.50"},
		"purchases": []any{
			map[string]any{"status": "declined", "amount": "1.50"},
			map[string]any{"status": "approved", "amount": "1.50"},
		},
		"payment_ref": "0xabc",
		"h":           "0x" + strings.Repeat("ab", 32),
	}
	cases := []struct {
		name string
		want any
		ok   bool
	}{
		{"a subset of the keys", map[string]any{"status": "declined"}, true},
		{"a false that is present", map[string]any{"retryable": false}, true},
		{"a wrong value", map[string]any{"status": "approved"}, false},
		{"a missing key", map[string]any{"nothing": "x"}, false},
		{"a nested key", map[string]any{"wallet": map[string]any{"available": "0.50"}}, true},
		{"a nested wrong value", map[string]any{"wallet": map[string]any{"available": "1.00"}}, false},
		{"a list of the right length", map[string]any{"purchases": []any{map[string]any{"status": "declined"}, map[string]any{"status": "approved"}}}, true},
		{"a list that is too short", map[string]any{"purchases": []any{map[string]any{"status": "declined"}}}, false},
		{"non-empty on a value", map[string]any{"payment_ref": "<nonempty>"}, true},
		{"hash on a hash", map[string]any{"h": "<txhash>"}, true},
		{"hash on a short value", map[string]any{"payment_ref": "<txhash>"}, false},
		{"non-empty on a missing key", map[string]any{"missing": "<nonempty>"}, false},
		{"absent on a missing key", map[string]any{"missing": "<absent>"}, true},
		{"absent on a present key", map[string]any{"status": "<absent>"}, false},
		{"a number against a number", map[string]any{"n": 200}, false},
	}
	for _, c := range cases {
		if err := match(c.want, got, ""); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	if err := match(map[string]any{"s": 200}, map[string]any{"s": float64(200)}, ""); err != nil {
		t.Errorf("an int in the file against a JSON number: %v", err)
	}
}

func TestShippedScenariosParse(t *testing.T) {
	for _, name := range []string{"b4", "b5", "b6", "b9", "nft"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", name+".yaml")) //nolint:gosec // fixed names
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParse_KeepsAmountsInTypedFieldsAsWritten(t *testing.T) {
	doc := strings.Replace(strings.Replace(valid, `fund: "5.00"`, "fund: 5.00", 1), `daily: "10.00"`, "daily: 10.10", 1)
	sc, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if sc.Agents[0].Fund != "5.00" || sc.Agents[0].Rules.Daily != "10.10" {
		t.Errorf("fund %q, daily %q: an unquoted amount must keep its digits, not go through a float", sc.Agents[0].Fund, sc.Agents[0].Rules.Daily)
	}
}
