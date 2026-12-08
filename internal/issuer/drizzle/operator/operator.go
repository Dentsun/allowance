// Package operator acts on a running Drizzle the way its operator and a customer would: sign up, make and revoke API
// clients, read the account and its sub-accounts, PATCH a sub-account, fund an account with drizzlectl, and read the ledger's
// invariant metrics. The smoke suite of the Drizzle adapter and the scenario runner share it. It is test tooling: the
// gateway never imports it. Its errors name the route and the status, never a reply body, a password or a secret.
package operator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Operator reaches one Drizzle: its accounts API and the drizzlectl binary, which reads DRIZZLE_LEDGER_TARGET from
// the environment it inherits.
type Operator struct {
	accountsURL string
	drizzlectl  string
	http        *http.Client
}

// New returns an Operator for the accounts API at accountsURL (such as http://127.0.0.1:8090) and the drizzlectl
// binary at drizzlectl, a path with its extension on Windows.
func New(accountsURL, drizzlectl string) *Operator {
	return &Operator{accountsURL: strings.TrimRight(accountsURL, "/"), drizzlectl: drizzlectl, http: &http.Client{Timeout: 30 * time.Second}}
}

// Customer is a Drizzle customer with one account. It logs in when it first needs a token and again on a 401.
type Customer struct {
	op              *Operator
	email, password string
	// ID is the customer's ID and AccountID its one account's.
	ID, AccountID string

	mu    sync.Mutex
	token string
}

// Account is an account's balance in cents.
type Account struct {
	PostedMinor    int64 `json:"posted_minor"`
	HeldMinor      int64 `json:"held_minor"`
	AvailableMinor int64 `json:"available_minor"`
}

// SubAccount is a sub-account as Drizzle reports it, its balance in cents. Its reference is the gateway's agent ID.
type SubAccount struct {
	ID               string     `json:"id"`
	Reference        string     `json:"reference"`
	Status           string     `json:"status"`
	PerTxnLimitMinor int64      `json:"per_txn_limit_minor"`
	DailyLimitMinor  int64      `json:"daily_limit_minor"`
	ExpiresAt        *time.Time `json:"expires_at"`
	Balance          Account    `json:"balance"`
}

// SignUp creates a customer and its account.
func (o *Operator) SignUp(ctx context.Context, email, password string) (*Customer, error) {
	var out struct {
		CustomerID string `json:"customer_id"`
		AccountID  string `json:"account_id"`
	}
	in := map[string]string{"email": email, "password": password}
	if err := o.send(ctx, http.MethodPost, "/v1/customers", "", uuid.NewString(), in, &out, http.StatusCreated); err != nil {
		return nil, err
	}
	return &Customer{op: o, email: email, password: password, ID: out.CustomerID, AccountID: out.AccountID}, nil
}

// NewAPIClient creates an API client with the sub-accounts scope and returns its ID and its secret, which Drizzle shows
// only in this reply.
func (c *Customer) NewAPIClient(ctx context.Context, name string) (id, secret string, err error) {
	var out struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	in := map[string]any{"name": name, "scopes": []string{"sub-accounts"}}
	if err := c.do(ctx, http.MethodPost, "/v1/api-clients", uuid.NewString(), in, &out, http.StatusCreated); err != nil {
		return "", "", err
	}
	if out.ID == "" || out.Secret == "" {
		return "", "", errors.New("drizzle: POST /v1/api-clients sent no client ID or secret")
	}
	return out.ID, out.Secret, nil
}

// RevokeAPIClient revokes the client. A token it already holds keeps working until it expires.
func (c *Customer) RevokeAPIClient(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/api-clients/"+url.PathEscape(id), "", nil, nil, http.StatusOK)
}

// Account reads the customer's account.
func (c *Customer) Account(ctx context.Context) (Account, error) {
	var out Account
	return out, c.do(ctx, http.MethodGet, "/v1/accounts/"+url.PathEscape(c.AccountID), "", nil, &out, http.StatusOK)
}

// SubAccount reads one sub-account with its balance.
func (c *Customer) SubAccount(ctx context.Context, id string) (SubAccount, error) {
	var out SubAccount
	return out, c.do(ctx, http.MethodGet, "/v1/sub-accounts/"+url.PathEscape(id), "", nil, &out, http.StatusOK)
}

// SubAccountByRef finds the account's sub-account with that reference (the gateway's agent ID) and reads it.
func (c *Customer) SubAccountByRef(ctx context.Context, ref string) (SubAccount, error) {
	cursor := ""
	for {
		var page struct {
			SubAccounts []SubAccount `json:"subaccounts"`
			NextCursor  string       `json:"next_cursor"`
		}
		path := "/v1/accounts/" + url.PathEscape(c.AccountID) + "/sub-accounts?limit=100"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		if err := c.do(ctx, http.MethodGet, path, "", nil, &page, http.StatusOK); err != nil {
			return SubAccount{}, err
		}
		for _, a := range page.SubAccounts {
			if a.Reference == ref {
				return c.SubAccount(ctx, a.ID)
			}
		}
		if page.NextCursor == "" {
			return SubAccount{}, fmt.Errorf("drizzle: no sub-account with reference %s", ref)
		}
		cursor = page.NextCursor
	}
}

// PatchSubAccount changes the sub-account's rules or status as the customer, out of the gateway's sight.
func (c *Customer) PatchSubAccount(ctx context.Context, id string, body any) error {
	return c.do(ctx, http.MethodPatch, "/v1/sub-accounts/"+url.PathEscape(id), "", body, nil, http.StatusOK)
}

// Fund credits the account with an operator adjustment through drizzlectl, once per key.
func (o *Operator) Fund(ctx context.Context, accountID string, cents int64, key string) error {
	if cents <= 0 {
		return errors.New("drizzle: a funding amount must be above zero")
	}
	amount := fmt.Sprintf("%d.%02d", cents/100, cents%100)
	//nolint:gosec // the binary is the operator's own setting (DRIZZLECTL), and every argument is built here
	cmd := exec.CommandContext(ctx, o.drizzlectl, "fund", "--account", accountID, "--amount", amount, "--key", key)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("drizzlectl fund %s: %w", amount, err)
	}
	return nil
}

// LedgerInvariantOK reads the ledger's invariant metrics: true when the last check found every invariant intact and
// no check has ever found a broken one. It is an error until a first check has run.
func LedgerInvariantOK(ctx context.Context, metricsURL string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, http.NoBody)
	if err != nil {
		return false, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // the metrics URL is the test's own setting
	if err != nil {
		return false, fmt.Errorf("ledger metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("ledger metrics answered %d", resp.StatusCode)
	}
	values := map[string]int64{}
	scan := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for scan.Scan() {
		name, value, ok := strings.Cut(scan.Text(), " ")
		if n, err := strconv.ParseInt(value, 10, 64); ok && err == nil && !strings.HasPrefix(name, "#") {
			values[name] = n
		}
	}
	intact, checked := values["ledger_invariant_ok"]
	if !checked {
		return false, errors.New("ledger metrics: no invariant check has run yet")
	}
	return intact == 1 && values["ledger_invariant_failures_total"] == 0, nil
}

// do sends a request as the customer, logging in first and once more on a 401.
func (c *Customer) do(ctx context.Context, method, path, key string, in, out any, ok int) error {
	for attempt := 0; ; attempt++ {
		token, err := c.session(ctx, attempt > 0)
		if err != nil {
			return err
		}
		err = c.op.send(ctx, method, path, token, key, in, out, ok)
		var s statusError
		if attempt == 0 && errors.As(err, &s) && s.status == http.StatusUnauthorized {
			continue
		}
		return err
	}
}

// session returns the customer's token, logging in when there is none or when renew is set. Drizzle's sessions last
// 15 minutes.
func (c *Customer) session(ctx context.Context, renew bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && !renew {
		return c.token, nil
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	in := map[string]string{"email": c.email, "password": c.password}
	if err := c.op.send(ctx, http.MethodPost, "/v1/sessions", "", "", in, &out, http.StatusOK); err != nil {
		return "", err
	}
	c.token = out.AccessToken
	return c.token, nil
}

type statusError struct {
	method, path string
	status       int
}

func (e statusError) Error() string {
	return fmt.Sprintf("drizzle: %s %s answered %d", e.method, e.path, e.status)
}

// send makes one call to the accounts API. Its errors never hold the reply.
func (o *Operator) send(ctx context.Context, method, path, token, key string, in, out any, ok int) error {
	body := io.Reader(http.NoBody)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.accountsURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := o.http.Do(req) //nolint:gosec // the accounts URL is the test's own setting
	if err != nil {
		return fmt.Errorf("drizzle: %s %s did not answer", method, req.URL.Path)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != ok {
		return statusError{method, req.URL.Path, resp.StatusCode}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("drizzle: %s %s sent a reply that is not valid", method, req.URL.Path)
	}
	return nil
}
