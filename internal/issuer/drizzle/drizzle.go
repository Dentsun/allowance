// Package drizzle is the gateway's issuer adapter for Drizzle and Pour's accounts API: the client-credentials token
// (cached until a minute before it expires), the connection check, and the agent calls of issuer.Issuer (agents.go),
// which Drizzle serves as sub-accounts (ADR 0047).
// Every error is one of the issuer package's sentinels with a fixed sentence; nothing from a reply is copied into one.
package drizzle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/telemetry"
)

// Name is the adapter's name in the operator's configuration, in a route and in issuer_connections.issuer. Stored
// client secrets are sealed against it, so it never changes.
const Name = "drizzle"

const (
	subAccountsScope = "sub-accounts"
	// refreshBefore is how long before a token expires that it stops being reused.
	refreshBefore = time.Minute
	callTimeout   = 5 * time.Second
	maxReply      = 1 << 20
	microsPerCent = 10_000
)

var _ issuer.Issuer = (*Client)(nil)

// Client talks to Drizzle for any number of owners. It is safe for concurrent use.
type Client struct {
	http  *http.Client
	clock clock.Clock

	mu     sync.Mutex
	tokens map[tokenKey]token
}

// tokenKey names the pair a token was issued for. The secret is hashed so that a new secret never matches a token
// issued for the old one, and no secret is held as a map key.
type tokenKey struct {
	baseURL, clientID string
	secret            [sha256.Size]byte
}

type token struct {
	value   string
	expires time.Time
}

// New returns a client that follows no redirect and ignores proxy settings in the environment, so the secret goes
// only to the configured URL.
func New(clk clock.Clock) *Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &Client{
		http: &http.Client{
			Transport:     telemetry.Transport(t),
			Timeout:       callTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		clock:  clk,
		tokens: map[tokenKey]token{},
	}
}

// Verify exchanges the pair for a new token, never a cached one, checks that the token's scope has sub-accounts, and
// returns the account behind it with its available balance, read with that same token. A client whose customer has
// no account, or more than one, is refused. conn.AccountID is not used: linking verifies a pair before it is known.
func (c *Client) Verify(ctx context.Context, conn issuer.Connection) (issuer.IssuerAccount, error) {
	tok, err := c.fetchToken(ctx, conn)
	if err != nil {
		return issuer.IssuerAccount{}, err
	}
	var me struct {
		AccountIDs []string `json:"account_ids"`
	}
	if _, err := c.send(ctx, conn, tok.value, http.MethodGet, "/v1/me", "", nil, &me, http.StatusOK); err != nil {
		return issuer.IssuerAccount{}, err
	}
	if len(me.AccountIDs) != 1 || me.AccountIDs[0] == "" {
		return issuer.IssuerAccount{}, issuer.ErrNoSingleAccount
	}
	return c.account(ctx, conn, tok.value, me.AccountIDs[0])
}

// Account reads the owner's account and its available balance, with a cached token.
func (c *Client) Account(ctx context.Context, conn issuer.Connection) (issuer.IssuerAccount, error) {
	tok, err := c.cachedToken(ctx, conn)
	if err != nil {
		return issuer.IssuerAccount{}, err
	}
	return c.account(ctx, conn, tok.value, conn.AccountID)
}

func (c *Client) account(ctx context.Context, conn issuer.Connection, bearer, id string) (issuer.IssuerAccount, error) {
	var acct struct {
		ID             string `json:"id"`
		AvailableMinor int64  `json:"available_minor"`
	}
	if _, err := c.send(ctx, conn, bearer, http.MethodGet, "/v1/accounts/"+url.PathEscape(id), "", nil, &acct, http.StatusOK); err != nil {
		return issuer.IssuerAccount{}, err
	}
	return issuer.IssuerAccount{ID: acct.ID, AvailableMicros: acct.AvailableMinor * microsPerCent}, nil
}

func keyOf(conn issuer.Connection) tokenKey {
	return tokenKey{baseURL: conn.BaseURL, clientID: conn.ClientID, secret: sha256.Sum256([]byte(conn.Secret))}
}

func (c *Client) forget(conn issuer.Connection) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tokens, keyOf(conn))
}

// cachedToken returns the token for conn, asking Drizzle for a new one when there is none or it expires within a minute.
func (c *Client) cachedToken(ctx context.Context, conn issuer.Connection) (token, error) {
	key := keyOf(conn)
	c.mu.Lock()
	t, ok := c.tokens[key]
	c.mu.Unlock()
	if ok && c.clock.Now().Add(refreshBefore).Before(t.expires) {
		return t, nil
	}
	return c.fetchToken(ctx, conn)
}

// fetchToken runs the client-credentials grant and stores the token. Nothing it returns holds the secret or any
// text from the reply.
func (c *Client) fetchToken(ctx context.Context, conn issuer.Connection) (token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, conn.BaseURL+"/v1/oauth/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return token{}, fmt.Errorf("%w: the token request could not be built", issuer.ErrUnavailable)
	}
	req.SetBasicAuth(conn.ClientID, conn.Secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var reply struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Scope       string `json:"scope"`
	}
	if _, err := c.do(req, &reply, http.StatusOK); err != nil {
		return token{}, err
	}
	if !slices.Contains(strings.Fields(reply.Scope), subAccountsScope) {
		return token{}, issuer.ErrMissingScope
	}
	if reply.AccessToken == "" || reply.ExpiresIn <= 0 {
		return token{}, fmt.Errorf("%w: the token reply is malformed", issuer.ErrUnavailable)
	}
	now := c.clock.Now()
	t := token{value: reply.AccessToken, expires: now.Add(time.Duration(reply.ExpiresIn) * time.Second)}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, old := range c.tokens {
		if !now.Before(old.expires) {
			delete(c.tokens, k)
		}
	}
	c.tokens[keyOf(conn)] = t
	return t, nil
}

// call sends one request with conn's cached token. See send.
func (c *Client) call(ctx context.Context, conn issuer.Connection, method, path, key string, in, out any, ok ...int) (int, error) {
	tok, err := c.cachedToken(ctx, conn)
	if err != nil {
		return 0, err
	}
	return c.send(ctx, conn, tok.value, method, path, key, in, out, ok...)
}

// send sends a JSON request with the bearer token and, when key is set, an Idempotency-Key. A 401 drops conn's cached
// token, so the next call asks for a new one. It returns the status when it was one of ok.
func (c *Client) send(ctx context.Context, conn issuer.Connection, bearer, method, path, key string, in, out any, ok ...int) (int, error) {
	body := io.Reader(http.NoBody)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, fmt.Errorf("%w: %s %s could not be built", issuer.ErrUnavailable, method, path)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, conn.BaseURL+path, body)
	if err != nil {
		return 0, fmt.Errorf("%w: %s %s could not be built", issuer.ErrUnavailable, method, path)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	status, err := c.do(req, out, ok...)
	if errors.Is(err, issuer.ErrBroken) {
		c.forget(conn)
	}
	return status, err
}

// do sends req and, when the status is one of ok, decodes the JSON reply into out (or only checks it is JSON when out
// is nil). Any other answer is a refusal. The errors are the package's sentinels with a fixed sentence: a reply body
// or a header is never copied into one. There is no retry.
func (c *Client) do(req *http.Request, out any, ok ...int) (int, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %s %s did not answer", issuer.ErrUnavailable, req.Method, req.URL.Path)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if !slices.Contains(ok, resp.StatusCode) {
		return 0, refusal(req, resp.StatusCode, body)
	}
	if out == nil {
		out = new(json.RawMessage)
	}
	if readErr != nil || json.Unmarshal(body, out) != nil {
		return 0, fmt.Errorf("%w: %s %s sent a reply that is not valid", issuer.ErrUnavailable, req.Method, req.URL.Path)
	}
	return resp.StatusCode, nil
}

// refusal maps a status and the reply's reason to a sentinel. The reason is compared, never printed.
func refusal(req *http.Request, status int, body []byte) error {
	var reply struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &reply)
	sentinel := issuer.ErrUnavailable
	switch status {
	case http.StatusBadRequest:
		sentinel = issuer.ErrInvalidRequest
	case http.StatusUnauthorized:
		sentinel = issuer.ErrBroken
	case http.StatusForbidden:
		sentinel = issuer.ErrMissingScope
	case http.StatusNotFound:
		sentinel = issuer.ErrNotFound
	case http.StatusConflict:
		sentinel = issuer.ErrInvalidState
		if reply.Reason == "idempotency_conflict" {
			sentinel = issuer.ErrConflict
		}
	case http.StatusUnprocessableEntity:
		sentinel = issuer.ErrInvalidRequest
		if reply.Reason == "insufficient_funds" {
			sentinel = issuer.ErrInsufficientFunds
		}
	}
	return fmt.Errorf("%w: %s %s answered %d", sentinel, req.Method, req.URL.Path, status)
}
