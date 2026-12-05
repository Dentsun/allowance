//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestStackIsReady(t *testing.T) {
	port := os.Getenv("ALLOWANCE_HTTP_PORT")
	if port == "" {
		port = "8081"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, path := range []string{"/healthz", "/readyz"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%s%s", port, path), nil) //nolint:gosec // the port comes from the test environment and the host is fixed
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req) //nolint:gosec // same request as above
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}
}
