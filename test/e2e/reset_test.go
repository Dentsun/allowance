//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReset_E2E_RefusesWhileGatewayRuns runs cmd/resetdemo against make up's own database, with its confirmation
// given, while the stack's gateway is up (ADR 0060). It refuses at /readyz before it connects, so an owner made before
// the run still logs in. This test never stops the gateway, so it never rebuilds the stack.
func TestReset_E2E_RefusesWhileGatewayRuns(t *testing.T) {
	email := fmt.Sprintf("e2e-reset-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": "an e2e test password"} //nolint:gosec // test value
	if status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds); status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	port := os.Getenv("ALLOWANCE_PG_PORT")
	if port == "" {
		port = "5433"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/resetdemo")
	cmd.Dir = root
	// Later entries win, so these replace any the caller's environment holds.
	cmd.Env = append(os.Environ(),
		"ALLOWANCE_DATABASE_URL=postgres://allowance:allowance@127.0.0.1:"+port+"/allowance?sslmode=disable",
		"ALLOWANCE_RESET_CONFIRM=allowance", "ALLOWANCE_GATEWAY_URL="+baseURL())
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the reset ran while the gateway answered:\n%s", out)
	}
	if !strings.Contains(string(out), "the gateway answers /readyz") {
		t.Fatalf("the reset failed for another reason than the live gateway:\n%s", out)
	}

	if status, body := send(t, http.MethodPost, "/v1/sessions", "", "", creds); status != http.StatusOK {
		t.Fatalf("log-in after the refused reset = %d %s, want the owner made before it", status, body)
	}
}
