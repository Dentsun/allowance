//go:build e2e && !shop3

package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/Dentsun/allowance/internal/scenario"
	"github.com/Dentsun/allowance/internal/secretscan"
)

// B27 and B28 need the stack up with deploy/compose/compose.custody.yml, which `make test-e2e` does: the gateway's CDP
// settings and the fake CDP the sample seller serves. On a plain `make up` stack B28 fails at creating its agent, with
// the gateway's 409 custody_not_offered.

// TestB27_OwnerHeldWalletPaysOnlyWithTheOwnersSignature: a wallet the gateway holds no key for waits for the owner, is
// refused with no signature and with another key's, pays once with the owner's, and cannot be withdrawn from.
func TestB27_OwnerHeldWalletPaysOnlyWithTheOwnersSignature(t *testing.T) { runScenario(t, "b27.yaml") }

// TestB28_ProviderHeldWalletPaysUnattendedAndSignsOnce: a wallet at the custody provider pays with no confirm; the
// provider signs once, and the same request again signs nothing.
func TestB28_ProviderHeldWalletPaysUnattendedAndSignsOnce(t *testing.T) { runScenario(t, "b28.yaml") }

// cdpSecrets are the CDP key and wallet secrets the gateway runs with on this stack, read from the Compose override
// that gives them to it: the scan must find neither in anything the run produced.
func cdpSecrets(t *testing.T) []secretscan.Known {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "compose", "compose.custody.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Fake map[string]string `yaml:"x-fake-cdp"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var out []secretscan.Known
	for _, name := range []string{"key-secret", "wallet-secret"} {
		out = append(out, secretscan.Known{Label: "cdp " + name, Value: doc.Fake[name]})
	}
	return out
}

// TestCustody_SecretScan_FindsNothing is P4 for the two custody kinds: after B27 and B28, the owner's test key and each
// signature it made, the wrong key, and the CDP secrets are in no tool reply, no activity row, and neither the gateway's
// log nor the seller's (which serves the fake CDP). It first proves it can see: every input is non-empty and each known
// secret is found when planted. A separate test from the one for B4 to B9 because these agents have no wallet key row.
func TestCustody_SecretScan_FindsNothing(t *testing.T) {
	var corpus []secretscan.Source
	known := cdpSecrets(t)
	var ids []uuid.UUID
	for _, file := range []string{"b27.yaml", "b28.yaml"} {
		run := runForEvidence(t, file)
		replies := run.ev.Replies()
		activity := run.activitySources(t)
		if len(replies) == 0 || len(activity) != len(run.ev.AgentIDs()) {
			t.Fatalf("%s: %d replies and %d agents' activity for %d agents: the scan would read nothing", file, len(replies), len(activity), len(run.ev.AgentIDs()))
		}
		for _, s := range replies {
			corpus = append(corpus, secretscan.Source{Name: file + " " + s.Name, Text: s.Text})
		}
		corpus = append(corpus, activity...)
		known = append(known, run.ev.Known()...)
		ids = append(ids, run.ev.AgentIDs()...)
	}
	// B27 makes the owner's key, the wrong key and two signatures; the agent keys come with every agent.
	if labels := strings.Join(knownLabels(known), ","); !strings.Contains(labels, "owner test key") || !strings.Contains(labels, "other test key") || strings.Count(labels, "owner signature") != 2 {
		t.Fatalf("the run made %s: the scan would not know the test keys and signatures", labels)
	}
	compose := scenario.ComposeFaults{File: filepath.Join("..", "..", "deploy", "compose", "compose.yml")}
	sellerLog, err := compose.Logs(context.Background(), "seller")
	if err != nil || !strings.Contains(sellerLog, "cdp fake signed") {
		t.Fatalf("the seller's log (%v) has no signature line from the fake CDP: the scan would read nothing of it", err)
	}
	logs := gatewayLogs(t)
	if strings.TrimSpace(logs) == "" {
		t.Fatal("the gateway's log is empty: the scan would read nothing")
	}
	corpus = append(corpus, secretscan.Source{Name: "gateway log", Text: logs}, secretscan.Source{Name: "seller log", Text: sellerLog})

	for _, k := range known {
		if len(secretscan.Scan([]secretscan.Source{{Name: "planted", Text: "x " + k.Value}}, known)) == 0 {
			t.Fatalf("the scan does not see a planted %s", k.Label)
		}
	}
	if found := secretscan.Scan(corpus, known); len(found) > 0 {
		var where []string
		for _, f := range found {
			where = append(where, f.String())
		}
		t.Fatalf("%d secrets found among %d agents' output:\n%s", len(found), len(ids), strings.Join(where, "\n"))
	}
}

func knownLabels(known []secretscan.Known) []string {
	out := make([]string, len(known))
	for i, k := range known {
		out[i] = k.Label
	}
	return out
}
