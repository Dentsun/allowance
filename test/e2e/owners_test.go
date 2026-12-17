//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

func baseURL() string {
	port := os.Getenv("ALLOWANCE_HTTP_PORT")
	if port == "" {
		port = "8081"
	}
	return "http://127.0.0.1:" + port
}

// send makes one JSON request to the running gateway and returns the status and body.
func send(t *testing.T, method, path, token, key string, body any) (int, []byte) {
	t.Helper()
	status, out, err := sendCtx(context.Background(), method, path, token, key, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, out
}

// sendCtx is send for a goroutine other than the test's own, which must not call t.Fatal.
func sendCtx(ctx context.Context, method, path, token, key string, body any) (int, []byte, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL()+path, &buf)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // the host is fixed and the port comes from the test environment
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

func TestOwnerSignUpLoginAndProfile(t *testing.T) {
	email := fmt.Sprintf("e2e-%d@example.com", time.Now().UnixNano())
	creds := map[string]string{"email": email, "password": "an e2e test password"} //nolint:gosec // test value

	status, body := send(t, http.MethodPost, "/v1/owners", "", "signup-"+email, creds)
	if status != http.StatusCreated {
		t.Fatalf("sign-up = %d %s", status, body)
	}

	status, body = send(t, http.MethodPost, "/v1/sessions", "", "", creds)
	if status != http.StatusOK {
		t.Fatalf("login = %d %s", status, body)
	}
	var session struct{ Token string }
	if err := json.Unmarshal(body, &session); err != nil || session.Token == "" {
		t.Fatalf("login body %s: %v", body, err)
	}

	status, body = send(t, http.MethodGet, "/v1/owners/me", session.Token, "", nil)
	var owner struct{ Email string }
	if err := json.Unmarshal(body, &owner); status != http.StatusOK || err != nil || owner.Email != email {
		t.Fatalf("GET /v1/owners/me = %d %s", status, body)
	}

	patch := map[string]string{"delivery_address": "0x1111111111111111111111111111111111111111"}
	key := "patch-" + email
	status, first := send(t, http.MethodPatch, "/v1/owners/me", session.Token, key, patch)
	if status != http.StatusOK {
		t.Fatalf("PATCH = %d %s", status, first)
	}
	status, second := send(t, http.MethodPatch, "/v1/owners/me", session.Token, key, patch)
	if status != http.StatusOK || !bytes.Equal(first, second) {
		t.Fatalf("repeated PATCH = %d %s, want the first reply %s", status, second, first)
	}
}
