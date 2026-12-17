package scenario

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	for _, name := range []string{"b4", "b5", "b6", "b7", "b8", "b9", "demo", "nft", "b10", "b11", "b12", "b13", "b14", "b15", "b16", "b17", "b18", "b19", "b20", "b21", "b25", "b26", "b27", "b28"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", name+".yaml")) //nolint:gosec // fixed names
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Shop3's catalog replaced the stamp NFTs with cats (cat-01 to cat-32), so a scenario that buys from the shop names a cat.
func TestShippedScenarios_BuyOnlyCatsFromTheShop(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "scenarios", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("scenarios: %v, %d files", err, len(files))
	}
	nft := regexp.MustCompile(`/v1/nfts/([^/"\s]+)/purchase`)
	cat := regexp.MustCompile(`^cat-(0[1-9]|[12][0-9]|3[0-2])$`)
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // globbed from the repo's scenarios
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range nft.FindAllStringSubmatch(string(data), -1) {
			if !cat.MatchString(m[1]) {
				t.Errorf("%s buys %q: not a Shop3 cat", filepath.Base(f), m[1])
			}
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

const issuerDoc = `
name: B-issuer
issuer: {fund: "100.00"}
agents:
  - id: a
    rules: {per_purchase: "50.00", daily: "100.00", allowed_sellers: [shop]}
  - id: b
    rules: {per_purchase: "50.00", daily: "100.00", allowed_sellers: [shop]}
    card: {fake_outcome: insufficient_funds}
steps:
  - check: {main_balance: "100.00", connection: active}
  - owner: {connect: a, allocation: "50.00"}
  - owner: {connect: b, allocation: "20.00"}
  - {agent: a, check: {available: "50.00"}}
  - {agent: a, check: {held: "0.00", mode: smoke}}
  - check: {trial_balance: ok, mode: smoke}
  - {agent: a, issuer: {rule: over_cap}}
  - issuer: {revoke: true}
  - check: {connection: broken, within: 10s}
  - owner: {new_pair: true}
  - {agent: a, tool: pay_checkout, session: s1, args: {shop_url: "http://shop:8082"}, expect: {status: approved}}
  - owner: {disconnect: b}
  - {agent: b, check: {link: closed, within: 150s}}
`

func TestParse_IssuerSetupStepsAndChecks(t *testing.T) {
	sc, err := Parse([]byte(issuerDoc))
	if err != nil {
		t.Fatal(err)
	}
	st := sc.Steps
	if sc.Issuer == nil || sc.Issuer.Fund != "100.00" || sc.Agents[1].Card == nil || sc.Agents[1].Card.FakeOutcome != "insufficient_funds" {
		t.Fatalf("setup = %+v, agents %+v", sc.Issuer, sc.Agents)
	}
	if st[0].Check.MainBalance != "100.00" || st[0].Check.Connection != "active" || st[1].Owner.Connect != "a" || st[1].Owner.Allocation != "50.00" {
		t.Errorf("first steps = %+v %+v", st[0].Check, st[1].Owner)
	}
	if st[4].Check.Held != "0.00" || st[4].Check.Mode != "smoke" || st[5].Check.TrialBalance != "ok" {
		t.Errorf("smoke checks = %+v %+v", st[4].Check, st[5].Check)
	}
	if st[6].Issuer.Rule != "over_cap" || !st[7].Issuer.Revoke || !st[9].Owner.NewPair || st[10].Session != "s1" || st[11].Owner.Disconnect != "b" ||
		st[12].Check.Link != "closed" || st[12].Check.Within != "150s" {
		t.Errorf("later steps = %+v", st[6:])
	}
}

func TestParse_PayCheckoutIsATool(t *testing.T) {
	doc := strings.Replace(valid, "tool: pay_x402", "tool: pay_checkout\n    session: s1", 1)
	if _, err := Parse([]byte(doc)); err != nil {
		t.Fatal(err)
	}
}

func TestParse_RejectsAStepWithTwoKinds(t *testing.T) {
	cases := map[string]string{
		"a tool and a check":              "  - {tool: get_budget, check: {main_balance: \"1.00\"}}\n",
		"an owner action and a wait":      "  - {wait: 1s, owner: {new_pair: true}}\n",
		"an issuer action and a check":    "  - {agent: a, issuer: {revoke: true}, check: {connection: active}}\n",
		"two owner actions":               "  - owner: {connect: a, allocation: \"1.00\", disconnect: a}\n",
		"two issuer actions":              "  - {agent: a, issuer: {rule: frozen, revoke: true}}\n",
		"an empty check":                  "  - check: {}\n",
		"connect an unknown agent":        "  - owner: {connect: nobody, allocation: \"1.00\"}\n",
		"an allocation that is no amount": "  - owner: {connect: a, allocation: lots}\n",
		"an unknown rule":                 "  - {agent: a, issuer: {rule: be_nice}}\n",
		"a rule without an agent":         "  - issuer: {rule: frozen}\n",
		"held outside smoke mode":         "  - {agent: a, check: {held: \"0.00\"}}\n",
		"trial balance outside smoke":     "  - check: {trial_balance: ok}\n",
		"a link check without agent":      "  - check: {link: closed}\n",
		"an unknown connection status":    "  - check: {connection: sleepy}\n",
		"an unknown mode":                 "  - check: {connection: active, mode: fast}\n",
		"a bad within":                    "  - check: {connection: active, within: soon}\n",
		"a session on another tool":       "  - {tool: get_budget, session: s1}\n",
		"an unknown fake outcome":         "",
	}
	for name, step := range cases {
		doc := issuerDoc + step
		if name == "an unknown fake outcome" {
			doc = strings.Replace(issuerDoc, "fake_outcome: insufficient_funds", "fake_outcome: lucky", 1)
		}
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	noIssuer := strings.Replace(issuerDoc, "issuer: {fund: \"100.00\"}\n", "", 1)
	if _, err := Parse([]byte(noIssuer)); err == nil {
		t.Error("owner and issuer steps without an issuer setup: parsed")
	}
}

const smokeHead = "name: x\nissuer: {fund: \"10.00\"}\nagents:\n  - {id: a, rules: {per_purchase: \"5.00\", daily: \"9.00\"}}\nsteps:\n"

// The check kinds and the day close that only the real issuer can answer are refused unless the step says mode: smoke
// (ADR 0007), so a gateway-only run never skips one by surprise.
func TestScenarioCheck_SmokeKindsRefusedOutsideSmoke(t *testing.T) {
	for name, step := range map[string]string{
		"cleared":             "  - {agent: a, check: {cleared: \"1.00\"}}\n",
		"settled":             "  - check: {settled: ok}\n",
		"trace":               "  - {agent: a, check: {trace: [shop3]}}\n",
		"close_day":           "  - issuer: {close_day: true}\n",
		"cleared with others": "  - {agent: a, check: {available: \"1.00\", cleared: \"1.00\"}}\n",
	} {
		if _, err := Parse([]byte(smokeHead + step)); err == nil || !strings.Contains(err.Error(), "smoke") {
			t.Errorf("%s without mode: smoke: error = %v, want one that says smoke", name, err)
		}
	}
}

func TestParse_SmokeKindsAndTheDayClose(t *testing.T) {
	first := "  - {issuer: {close_day: true, mode: smoke}}\n"
	doc := smokeHead + first +
		"  - {agent: a, check: {cleared: \"1.00\", mode: smoke}}\n" +
		"  - {check: {settled: ok, mode: smoke, within: 5s}}\n" +
		"  - {agent: a, check: {trace: [allowance-gateway, shop3], mode: smoke}}\n"
	sc, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	st := sc.Steps
	if !st[0].Issuer.CloseDay || st[1].Check.Cleared != "1.00" || st[2].Check.Settled != "ok" || len(st[3].Check.Trace) != 2 {
		t.Errorf("steps = %+v %+v %+v %+v", st[0].Issuer, st[1].Check, st[2].Check, st[3].Check)
	}
	for name, step := range map[string]string{
		"settled that is not ok":    "  - {check: {settled: yes, mode: smoke}}\n",
		"cleared without an agent":  "  - {check: {cleared: \"1.00\", mode: smoke}}\n",
		"trace without an agent":    "  - {check: {trace: [shop3], mode: smoke}}\n",
		"cleared that is no amount": "  - {agent: a, check: {cleared: lots, mode: smoke}}\n",
		"an empty trace entry":      "  - {agent: a, check: {trace: [\"\"], mode: smoke}}\n",
		"close_day with a rule":     "  - {agent: a, issuer: {close_day: true, rule: over_cap, mode: smoke}}\n",
	} {
		if _, err := Parse([]byte(strings.Replace(doc, first, step, 1))); err == nil {
			t.Errorf("%s parsed without an error", name)
		}
	}
}

// The demo runs on a hosted gateway, where the runner cannot mint: no agent in it may ask for funds, and it needs no issuer.
func TestDemoScenario_NeedsNoFundsAndNoIssuer(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range sc.Agents {
		if a.Fund != "" {
			t.Errorf("agent %s has fund %q", a.ID, a.Fund)
		}
	}
	if sc.Issuer != nil {
		t.Error("the demo has an issuer setup")
	}
}

const confirmHead = "name: x\nagents:\n  - {id: a, rules: {per_purchase: \"5.00\", daily: \"9.00\", %s}}\nsteps:\n  - wait: 1s\n"

func TestParse_ConfirmRules(t *testing.T) {
	for _, rule := range []string{"confirm: always", "confirm: never", "confirm: above, confirm_above: \"2.00\""} {
		sc, err := Parse([]byte(fmt.Sprintf(confirmHead, rule)))
		if err != nil || sc.Agents[0].Rules.Confirm == "" {
			t.Errorf("%s: %+v, %v", rule, sc, err)
		}
	}
	for name, rule := range map[string]string{
		"an unknown mode":              "confirm: sometimes",
		"above without an amount":      "confirm: above",
		"an amount with always":        "confirm: always, confirm_above: \"2.00\"",
		"an amount with no mode":       "confirm_above: \"2.00\"",
		"an amount that is not amount": "confirm: above, confirm_above: lots",
	} {
		if _, err := Parse([]byte(fmt.Sprintf(confirmHead, rule))); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

const webhookHead = "name: x\nagents:\n  - {id: a, rules: {per_purchase: \"5.00\", daily: \"9.00\"}}\nsteps:\n"

func TestParse_PurchaseOwnerStepsAndDeliveryNeedNoIssuer(t *testing.T) {
	sc, err := Parse([]byte(webhookHead + `  - owner: {confirm: r1}
  - owner: {reject: r2}
  - owner: {webhook: "http://seller:8080/hooks/x"}
  - delivery: {hook: x, event: purchase.approved, request: r1, within: 20s}
`))
	if err != nil {
		t.Fatal(err)
	}
	st := sc.Steps
	if st[0].Owner.Confirm != "r1" || st[1].Owner.Reject != "r2" || st[2].Owner.Webhook != "http://seller:8080/hooks/x" || st[3].Delivery.Request != "r1" {
		t.Errorf("steps = %+v %+v %+v %+v", st[0].Owner, st[1].Owner, st[2].Owner, st[3].Delivery)
	}
}

func TestParse_RefusesBadPurchaseOwnerStepsAndDeliveries(t *testing.T) {
	for name, step := range map[string]string{
		"confirm and reject":          "  - owner: {confirm: r1, reject: r1}\n",
		"confirm and a webhook":       "  - owner: {confirm: r1, webhook: \"http://x/y\"}\n",
		"a webhook that is no URL":    "  - owner: {webhook: seller}\n",
		"an allocation with confirm":  "  - owner: {confirm: r1, allocation: \"1.00\"}\n",
		"a delivery with an action":   "  - {wait: 1s, delivery: {hook: x, event: purchase.approved, request: r1}}\n",
		"a delivery without a hook":   "  - delivery: {event: purchase.approved, request: r1}\n",
		"a delivery without request":  "  - delivery: {hook: x, event: purchase.approved}\n",
		"a delivery of an odd event":  "  - delivery: {hook: x, event: purchase.lost, request: r1}\n",
		"a delivery with a bad wait":  "  - delivery: {hook: x, event: purchase.approved, request: r1, within: soon}\n",
		"a connect without an issuer": "  - owner: {connect: a}\n",
	} {
		if _, err := Parse([]byte(webhookHead + step)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestVerifyDelivery(t *testing.T) {
	body := `{"id":"evt_1","type":"purchase.approved","data":{"purchase":{"id":"p1"}}}`
	mac := hmac.New(sha256.New, []byte("whsec_abc"))
	mac.Write([]byte("1700000000." + body))
	good := delivery{Signature: "t=1700000000,v1=" + hex.EncodeToString(mac.Sum(nil)), EventID: "evt_1", EventType: "purchase.approved", Body: body}
	if err := verifyDelivery("whsec_abc", good); err != nil {
		t.Fatalf("a good delivery: %v", err)
	}
	for name, mutate := range map[string]func(*delivery){
		"a changed time":        func(d *delivery) { d.Signature = "t=1700000001" + d.Signature[len("t=1700000000"):] },
		"a changed body":        func(d *delivery) { d.Body += " " },
		"no signature":          func(d *delivery) { d.Signature = "" },
		"a signature with no t": func(d *delivery) { d.Signature = d.Signature[len("t=1700000000,"):] },
		"a different event ID":  func(d *delivery) { d.EventID = "evt_2" },
		"a different type":      func(d *delivery) { d.EventType = "purchase.declined" },
		"a body with no ID":     func(d *delivery) { d.Body = `{"type":"purchase.approved"}` },
	} {
		d := good
		mutate(&d)
		if err := verifyDelivery("whsec_abc", d); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	if err := verifyDelivery("whsec_other", good); err == nil {
		t.Error("another secret: verified")
	}
}
