package scenario

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const custodyHead = "name: x\nagents:\n  - {id: a, custody: owner, rules: {per_purchase: \"5.00\", daily: \"9.00\"}, fund: \"5.00\"}\nsteps:\n"

func TestParse_CustodyKindsAndTheirSteps(t *testing.T) {
	sc, err := Parse([]byte(strings.Replace(custodyHead, "owner", "provider", 1) + `  - owner: {confirm: r1, refused: signature_required}
  - owner: {sign_confirm: r1, wrong_key: true, refused: signature_invalid}
  - owner: {sign_confirm: r1}
  - owner: {withdraw: "1.00", refused: wallet_not_gateway_held}
  - provider: {signs: 1, within: 5s}
  - {agent: a, provider: {signs: 0}}
`))
	if err != nil {
		t.Fatal(err)
	}
	st := sc.Steps
	if sc.Agents[0].Custody != "provider" || st[0].Owner.Refused != "signature_required" || !st[1].Owner.WrongKey || st[2].Owner.SignConfirm != "r1" ||
		st[3].Owner.Withdraw != "1.00" || *st[4].Provider.Signs != 1 || *st[5].Provider.Signs != 0 {
		t.Errorf("parsed %+v", st)
	}
}

func TestParse_RefusesBadCustodySteps(t *testing.T) {
	for name, doc := range map[string]string{
		"an unknown custody":            strings.Replace(custodyHead, "custody: owner", "custody: escrow", 1) + "  - wait: 1s\n",
		"sign_confirm and confirm":      custodyHead + "  - owner: {sign_confirm: r1, confirm: r1}\n",
		"wrong_key without a signature": custodyHead + "  - owner: {confirm: r1, wrong_key: true}\n",
		"refused on a reject":           custodyHead + "  - owner: {reject: r1, refused: x}\n",
		"refused on a webhook":          custodyHead + "  - owner: {webhook: \"http://x/y\", refused: x}\n",
		"a withdraw that is no amount":  custodyHead + "  - owner: {withdraw: lots}\n",
		"a provider step with no count": custodyHead + "  - provider: {within: 1s}\n",
		"a negative count":              custodyHead + "  - provider: {signs: -1}\n",
		"a provider step and a tool":    custodyHead + "  - {tool: get_budget, provider: {signs: 1}}\n",
		"a bad wait":                    custodyHead + "  - provider: {signs: 1, within: soon}\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestWithdrawTo_IsAChecksummedAddress(t *testing.T) {
	if got := common.HexToAddress(withdrawTo).Hex(); got != withdrawTo {
		t.Errorf("withdrawTo %s is not in EIP-55 form %s: the gateway refuses it", withdrawTo, got)
	}
}

const ownerDoc = `name: owner
agents:
  - {id: a, custody: owner, rules: {per_purchase: "1.50", daily: "10.00"}, fund: "5.00"}
steps:
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: wait-1}, expect: {status: awaiting_confirmation}}
  - owner: {confirm: wait-1, refused: signature_required}
  - owner: {sign_confirm: wait-1, wrong_key: true, refused: signature_invalid}
  - owner: {withdraw: "1.00", refused: wallet_not_gateway_held}
  - owner: {sign_confirm: wait-1}
`

func TestRun_OwnerHeld_RefusalsThenARightSignature(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(ownerDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, nil)
	r.Evidence = &Evidence{}
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Wallet struct{ Custody, Address string }
		Rules  struct{ Confirm *string }
	}
	if err := json.Unmarshal([]byte(g.agentBodies[0]), &body); err != nil || body.Wallet.Custody != "owner" || !common.IsHexAddress(body.Wallet.Address) {
		t.Fatalf("agent body %s (%v): want an owner-held wallet at an address the harness made", g.agentBodies[0], err)
	}
	if body.Rules.Confirm != nil {
		t.Errorf("agent body %s sets confirm, which the gateway defaults to always for an owner-held wallet", g.agentBodies[0])
	}
	// The fake gateway accepts only a signature that recovers to the agent's address over the typed data it served, and
	// with the expiry in that data: it saw the empty confirm, a wrong key, and the right signature, in that order.
	if got := len(g.purchaseCalls); got != 3 || !strings.HasPrefix(g.confirmResults[0], "422 signature_required") || !strings.HasPrefix(g.confirmResults[1], "422 signature_invalid") || g.confirmResults[2] != "202" {
		t.Errorf("confirm results %v", g.confirmResults)
	}
	if len(g.withdrawals) != 1 || !strings.Contains(g.withdrawals[0], `"to_address":"`+withdrawTo+`"`) {
		t.Errorf("withdrawals %v", g.withdrawals)
	}
	var known []string
	for _, k := range r.Evidence.Known() {
		known = append(known, k.Label)
	}
	if got := strings.Join(known, ","); strings.Count(got, "owner test key") != 1 || strings.Count(got, "owner signature") != 2 || !strings.Contains(got, "other test key") {
		t.Errorf("secrets for the scan: %s, want the owner key, the wrong key and both signatures", got)
	}
}

func TestRun_Refused_TheWrongReasonOrNoRefusalFails(t *testing.T) {
	head := strings.Split(ownerDoc, "  - owner:")[0]
	for name, c := range map[string]struct{ step, want string }{
		"another reason":         {"  - owner: {confirm: wait-1, refused: signature_invalid}\n", "signature_required"},
		"accepted, not refused":  {"  - owner: {sign_confirm: wait-1, refused: signature_invalid}\n", "accepted"},
		"a withdrawal let go":    {"  - owner: {withdraw: \"1.00\"}\n  - owner: {withdraw: \"1.00\", refused: wallet_not_gateway_held}\n", "accepted"},
		"a refusal not expected": {"  - owner: {confirm: wait-1}\n", "signature_required"},
	} {
		g := newFakeGateway(t, func(g *fakeGateway) { g.withdrawalsAccepted = name == "a withdrawal let go" })
		sc, err := Parse([]byte(head + c.step))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = runner(g, io.Discard, nil).Run(context.Background(), sc)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one naming %q", name, err, c.want)
		}
	}
}

func TestRun_SignConfirm_NeedsAnOwnerHeldAgent(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(strings.Replace(strings.Split(ownerDoc, "  - owner:")[0], "custody: owner, ", "", 1) + "  - owner: {sign_confirm: wait-1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	err = runner(g, io.Discard, nil).Run(context.Background(), sc)
	if err == nil || !strings.Contains(err.Error(), "owner-held") {
		t.Fatalf("error = %v, want a refusal to sign for a gateway-held agent", err)
	}
}

// signedLines is a seller log with the lines the fake CDP writes for two accounts and an unrelated one.
func signedLines(mine string, mineCount int) string {
	var b strings.Builder
	b.WriteString(`{"msg":"seller listening"}` + "\n")
	for range mineCount {
		b.WriteString(`{"time":"x","level":"INFO","msg":"cdp fake signed","address":"` + mine + `"}` + "\n")
	}
	b.WriteString(`{"time":"x","level":"INFO","msg":"cdp fake signed","address":"0x00000000000000000000000000000000000000AA"}` + "\n")
	return b.String()
}

const providerDoc = `name: provider
agents:
  - {id: a, custody: provider, rules: {per_purchase: "1.50", daily: "10.00"}, fund: "5.00"}
steps:
  - {tool: pay_x402, args: {url: "http://seller:8080/nft/1", request_id: r1}, expect: {status: approved}}
  - provider: {signs: 1, within: 1s}
`

func TestRun_ProviderStep_CountsTheAgentsOwnSignatures(t *testing.T) {
	// The fake gateway's agents all have this wallet address.
	const wallet = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	for name, c := range map[string]struct {
		logs string
		want string // "" means the run passes
	}{
		"one":                   {signedLines(wallet, 1), ""},
		"a lower-case address":  {strings.ToLower(signedLines(wallet, 1)), ""},
		"none yet":              {signedLines(wallet, 0), "0 signatures"},
		"a second one":          {signedLines(wallet, 2), "2 signatures"},
		"another agent's lines": {`{"msg":"cdp fake signed","address":"0x00000000000000000000000000000000000000AA"}` + "\n", "0 signatures"},
	} {
		g := newFakeGateway(t)
		sc, err := Parse([]byte(providerDoc))
		if err != nil {
			t.Fatal(err)
		}
		r := runner(g, io.Discard, nil)
		r.Logs = &logSource{text: c.logs}
		err = r.Run(context.Background(), sc)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: error = %v, want one naming %q", name, err, c.want)
		}
		if body := g.agentBodies[0]; !strings.Contains(body, `"wallet":{"custody":"provider"}`) {
			t.Errorf("%s: agent body %s, want a provider-held wallet and no address", name, body)
		}
	}
}

func TestRun_ProviderStep_NeedsAProviderHeldAgentAndTheLogs(t *testing.T) {
	g := newFakeGateway(t)
	gatewayHeld := strings.Replace(providerDoc, "custody: provider, ", "", 1)
	for name, c := range map[string]struct {
		doc  string
		logs LogReader
		want string
	}{
		"a gateway-held agent": {gatewayHeld, &logSource{}, "provider-held"},
		"no log reader":        {providerDoc, nil, "Logs"},
	} {
		sc, err := Parse([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		r := runner(g, io.Discard, nil)
		r.Logs = c.logs
		if err := r.Run(context.Background(), sc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want one naming %q", name, err, c.want)
		}
	}
}

func TestShippedCustodyScenarios_ParseAndUseTheNewSteps(t *testing.T) {
	for name, want := range map[string]string{"b27": "sign_confirm", "b28": "provider:"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "scenarios", name+".yaml")) //nolint:gosec // fixed names
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !strings.Contains(string(data), want) {
			t.Errorf("%s has no %q step", name, want)
		}
	}
}

// The wrong key's address is not the agent's: the harness must make a fresh key and not reuse the owner's.
func TestRun_WrongKeyIsNotTheOwnersKey(t *testing.T) {
	g := newFakeGateway(t)
	sc, err := Parse([]byte(ownerDoc))
	if err != nil {
		t.Fatal(err)
	}
	r := runner(g, io.Discard, nil)
	r.Evidence = &Evidence{}
	if err := r.Run(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, k := range r.Evidence.Known() {
		if strings.HasSuffix(k.Label, "test key") {
			if seen[k.Value] {
				t.Errorf("%s repeats another key", k.Label)
			}
			seen[k.Value] = true
			if _, err := crypto.HexToECDSA(k.Value); err != nil {
				t.Errorf("%s is not a hex private key: %v", k.Label, err)
			}
		}
	}
	if len(seen) != 2 {
		t.Errorf("%d distinct test keys, want 2", len(seen))
	}
}
