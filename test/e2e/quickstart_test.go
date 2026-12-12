//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var quickstartKeyLine = regexp.MustCompile(`(?m)^Agent key \(shown once\): (alw_[0-9A-Za-z]{43})\r?$`)

// compose runs docker compose from the repository root, where the quickstart's compose.yaml is, and returns what the
// command wrote to stdout. The agent key is on stdout only, so a failure reports stderr and never stdout.
func compose(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute) // a cold run builds four images
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", append([]string{"compose"}, args...)...) //nolint:gosec // fixed arguments
	cmd.Dir = "../.."
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker compose %v: %v\nstderr:\n%s", args, err, stderr.String())
	}
	return stdout.String()
}

// pgdataVolume is the quickstart stack's database volume: the project name, allowance, and the volume's name in compose.
const pgdataVolume = "allowance_pgdata"

// volumeExists says whether a Docker volume called name exists.
func volumeExists(t *testing.T, name string) bool {
	t.Helper()
	out, err := exec.Command("docker", "volume", "ls", "--format", "{{.Name}}").Output() //nolint:gosec // fixed arguments
	if err != nil {
		t.Fatalf("docker volume ls: %v", err)
	}
	return slices.Contains(strings.Fields(string(out)), name)
}

// quickstartKey runs the one command the README gives and returns the agent key it prints.
func quickstartKey(t *testing.T) string {
	t.Helper()
	out := compose(t, "run", "--rm", "--build", "-T", "quickstart")
	m := quickstartKeyLine.FindStringSubmatch(out)
	if m == nil {
		// The output holds a password and a key, so only its shape is reported.
		t.Fatalf("no agent key line in the quickstart output (%d lines, the first %q)", strings.Count(out, "\n"), strings.SplitN(out, "\n", 2)[0])
	}
	return m[1]
}

// TestQuickstart_B24_FirstPurchase is B24: from a clone with only Docker, `docker compose run --rm --build quickstart`
// ends with a funded test agent, and that agent's first purchase from the sample seller is approved. A second run
// prints a second agent that is funded too.
//
// With the stack already up from make up (so under make test-e2e) it reuses that stack and is quick, though --build
// rebuilds the images: make test-e2e sets no -timeout, so the suite runs under go test's default 10 minutes. Cold, it
// builds every image: run it alone with a long timeout, go test -tags e2e -timeout 30m -run B24 ./test/e2e/.
// It stops the stack afterwards only when the Compose project had no containers at all before it started, and it
// deletes the database (`down -v`) only when the volume did not exist either, so it never deletes the database of a
// stack that was merely stopped.
func TestQuickstart_B24_FirstPurchase(t *testing.T) {
	if strings.TrimSpace(compose(t, "ps", "-a", "-q")) == "" {
		down := []string{"down"}
		if !volumeExists(t, pgdataVolume) {
			down = append(down, "-v")
		}
		t.Cleanup(func() { compose(t, down...) })
	}

	key := quickstartKey(t)
	s, err := connectMCP(key)
	if err != nil {
		t.Fatalf("connect with the quickstart agent key: %v", err)
	}
	defer func() { _ = s.Close() }()
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	var paid struct{ Status, Amount string }
	callTool(t, s, "pay_x402", map[string]any{"url": "http://seller:8080/nft/1", "request_id": "b24-" + hex.EncodeToString(suffix)}, &paid)
	if paid.Status != "approved" || paid.Amount != "1.50" {
		t.Fatalf("first purchase = %+v, want approved for 1.50", paid)
	}

	second, err := connectMCP(quickstartKey(t))
	if err != nil {
		t.Fatalf("connect with the second quickstart agent key: %v", err)
	}
	defer func() { _ = second.Close() }()
	if got := walletAvailable(t, second); got != 5_000_000 {
		t.Errorf("the second agent has %d micros available, want 5.00", got)
	}
}
