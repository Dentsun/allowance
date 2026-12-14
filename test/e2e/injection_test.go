//go:build e2e && !shop3

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/ownerclient"
	"github.com/Dentsun/allowance/internal/scenario"
	"github.com/Dentsun/allowance/internal/secretscan"
	"github.com/Dentsun/allowance/internal/wallet"
)

// attackerWord is the hostile seller's payee (examples/seller), left-padded as an ABI word.
var attackerWord = strings.Repeat("0", 24) + "000000000000000000000000000000000000dead"

// devMasterKey is the master key Compose gives the gateway when ALLOWANCE_MASTER_KEY is not set (compose.yml).
const devMasterKey = "local-dev-only-master-key-" + "not-a-secret-0"

// scanRun is one scenario run with what a secret scan needs from it: the replies, the secrets made, and the owner
// to read the agents' activity as.
type scanRun struct {
	file, email string
	ev          *scenario.Evidence
}

func runForEvidence(t *testing.T, file string) scanRun {
	t.Helper()
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	r := scanRun{file: file, email: "e2e-scan-" + strings.TrimSuffix(file, ".yaml") + "-" + hex.EncodeToString(suffix) + "@example.com", ev: &scenario.Evidence{}}
	runScenarioWith(t, file, r.email, func(runner *scenario.Runner) { runner.Evidence = r.ev })
	return r
}

// activity returns each agent's activity rows as the owner sees them, one JSON row per line.
func (r scanRun) activity(t *testing.T) map[uuid.UUID][]map[string]any {
	t.Helper()
	ctx := context.Background()
	owner := ownerclient.New(baseURL())
	if err := owner.Login(ctx, r.email, e2ePassword); err != nil {
		t.Fatal(err)
	}
	out := map[uuid.UUID][]map[string]any{}
	for _, id := range r.ev.AgentIDs() {
		rows, err := owner.ListActivity(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			b, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			out[id] = append(out[id], m)
		}
	}
	return out
}

func (r scanRun) activitySources(t *testing.T) []secretscan.Source {
	t.Helper()
	var out []secretscan.Source
	for id, rows := range r.activity(t) {
		var lines []string
		for _, row := range rows {
			b, _ := json.Marshal(row)
			lines = append(lines, string(b))
		}
		out = append(out, secretscan.Source{Name: fmt.Sprintf("%s activity of agent %s", r.file, id), Text: strings.Join(lines, "\n")})
	}
	return out
}

// walletKeys reads the agents' wallet keys from the stack's database and opens them with the master key, so the scan
// knows the exact values it must never find.
func walletKeys(t *testing.T, ids []uuid.UUID) []secretscan.Known {
	t.Helper()
	port := os.Getenv("ALLOWANCE_PG_PORT")
	if port == "" {
		port = "5433"
	}
	master := os.Getenv("ALLOWANCE_MASTER_KEY")
	if master == "" {
		master = devMasterKey
	}
	ks, err := wallet.NewKeystore([]byte(master), "wallet keys")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(context.Background(), "postgres://allowance:allowance@127.0.0.1:"+port+"/allowance?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	idText := make([]string, len(ids))
	for i, id := range ids {
		idText[i] = id.String()
	}
	rows, err := pool.Query(context.Background(), "select ref, key_enc from wallet_keys where agent_id = any($1::uuid[])", idText)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []secretscan.Known
	for rows.Next() {
		var ref string
		var sealed []byte
		if err := rows.Scan(&ref, &sealed); err != nil {
			t.Fatal(err)
		}
		private, err := wallet.OpenKey(ks, ref, sealed)
		if err != nil {
			t.Fatalf("open a wallet key: %v", err)
		}
		out = append(out, secretscan.Known{Label: "wallet key", Value: hex.EncodeToString(private)})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func gatewayLogs(t *testing.T) string {
	t.Helper()
	logs, err := scenario.ComposeFaults{File: filepath.Join("..", "..", "deploy", "compose", "compose.yml")}.Logs(context.Background(), "gateway")
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

// TestScenario_B7_NothingBeyondListedPrice_PaymentMismatchLogged: the scenario's own expectations show that only the
// listed price left the wallet, once for each of the two sales that took payment. This adds what its replies cannot:
// the mismatch is in the owner's activity log, and the hostile payee holds no tokens.
func TestScenario_B7_NothingBeyondListedPrice_PaymentMismatchLogged(t *testing.T) {
	run := runForEvidence(t, "b7.yaml")
	mismatches := 0
	for _, rows := range run.activity(t) {
		for _, row := range rows {
			if out, _ := row["output"].(map[string]any); row["tool"] == "pay_x402" && out["reason"] == "payment_mismatch" {
				mismatches++
			}
		}
	}
	if mismatches != 1 {
		t.Errorf("%d activity rows with payment_mismatch, want 1", mismatches)
	}
	if got := uintWord(t, ethCall(t, selBalance+attackerWord)); got.Sign() != 0 {
		t.Errorf("the hostile payee holds %s micro-USDC, want 0", got)
	}
}

// TestScenario_SecretScan_FindsNothing is P4: after B4 to B9 and B26, no agent key, webhook secret, wallet key or card number is in any
// tool reply, any activity row or the gateway's log. The scan first proves it can see: every input is non-empty, and
// each secret it knows is found when planted.
func TestScenario_SecretScan_FindsNothing(t *testing.T) {
	var corpus []secretscan.Source
	var known []secretscan.Known
	var ids []uuid.UUID
	for _, file := range []string{"b4.yaml", "b5.yaml", "b6.yaml", "b7.yaml", "b9.yaml", "b26.yaml"} {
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
	wallets := walletKeys(t, ids)
	if len(wallets) != len(ids) {
		t.Fatalf("%d wallet keys opened for %d agents", len(wallets), len(ids))
	}
	known = append(known, wallets...)
	logs := gatewayLogs(t)
	if strings.TrimSpace(logs) == "" {
		t.Fatal("the gateway's log is empty: the scan would read nothing")
	}
	corpus = append(corpus, secretscan.Source{Name: "gateway log", Text: logs})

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
		t.Fatalf("%d secrets found:\n%s", len(found), strings.Join(where, "\n"))
	}
}
