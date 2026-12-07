//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// After B5 the owner's page for the over-cap agent says which rule declined the payment and shows the numbers it compared.
func TestAgentPage_B5DeclineShowsRuleAndValues(t *testing.T) {
	email := fmt.Sprintf("e2e-page-%d@example.com", time.Now().UnixNano())
	runScenarioAs(t, "b5.yaml", email)

	status, body := send(t, http.MethodPost, "/v1/sessions", "", "", map[string]string{"email": email, "password": e2ePassword})
	var session struct {
		Token string `json:"token"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &session) != nil {
		t.Fatalf("log-in: %d %s", status, body)
	}
	status, body = send(t, http.MethodGet, "/v1/agents", session.Token, "", nil)
	var agents []struct {
		ID, Name string
	}
	if status != http.StatusOK || json.Unmarshal(body, &agents) != nil {
		t.Fatalf("agents: %d %s", status, body)
	}
	id := ""
	for _, a := range agents {
		if a.Name == "B5 over-cap" {
			id = a.ID
		}
	}
	if id == "" {
		t.Fatalf("no B5 over-cap agent among %d agents", len(agents))
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL()+"/agents/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "allowance_session", Value: session.Token}) //nolint:gosec // a request cookie in a test
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)                //nolint:gosec // the host is fixed and the port comes from the test environment
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	page, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"over the per-purchase cap of 1.00", "amount 1.50", "declined"} {
		if res.StatusCode != http.StatusOK || !strings.Contains(string(page), want) {
			t.Errorf("the page (%d) lacks %q", res.StatusCode, want)
		}
	}
}
