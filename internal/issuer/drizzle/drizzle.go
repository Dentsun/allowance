// Package drizzle is the gateway's client for Drizzle and Pour's accounts API. It holds what linking an owner
// needs: the client-credentials token (cached until a minute before it expires) and the connection check. The
// agent calls (onboard, allocate, rules, card) are added with the rest of the adapter.
package drizzle

import (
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
)

const (
	agentsScope = "agents"
	// refreshBefore is how long before a token expires that it stops being reused.
	refreshBefore = time.Minute
	callTimeout   = 5 * time.Second
	maxReply      = 1 << 20
	microsPerCent = 10_000
)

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
			Transport:     t,
			Timeout:       callTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		clock:  clk,
		tokens: map[tokenKey]token{},
	}
}

// Verify exchanges the pair for a new token, never a cached one, checks that the token's scope has agents, and
// returns the account behind it. A client whose customer has no account, or more than one, is refused.
func (c *Client) Verify(ctx context.Context, conn issuer.Connection) (issuer.IssuerAccount, error) {
	tok, err := c.fetchToken(ctx, conn)
	if err != nil {
		return issuer.IssuerAccount{}, err
	}
	var me struct {
		AccountIDs []string `json:"account_ids"`
	}
	if err := c.get(ctx, conn, tok.value, "/v1/me", &me); err != nil {
		return issuer.IssuerAccount{}, err
	}
	if len(me.AccountIDs) != 1 || me.AccountIDs[0] == "" {
		return issuer.IssuerAccount{}, issuer.ErrNoSingleAccount
	}
	return issuer.IssuerAccount{ID: me.AccountIDs[0]}, nil
}

// Account reads the owner's account and its available balance, with a cached token.
func (c *Client) Account(ctx context.Context, conn issuer.Connection) (issuer.IssuerAccount, error) {
	tok, err := c.cachedToken(ctx, conn)
	if err != nil {
		return issuer.IssuerAccount{}, err
	}
	var acct struct {
		ID             string `json:"id"`
		AvailableMinor int64  `json:"available_minor"`
	}
	if err := c.get(ctx, conn, tok.value, "/v1/accounts/"+url.PathEscape(conn.AccountID), &acct); err != nil {
		if errors.Is(err, issuer.ErrBroken) {
			c.forget(conn)
		}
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
	if err := c.do(req, &reply); err != nil {
		return token{}, err
	}
	if !slices.Contains(strings.Fields(reply.Scope), agentsScope) {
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

func (c *Client) get(ctx context.Context, conn issuer.Connection, bearer, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, conn.BaseURL+path, http.NoBody)
	if err != nil {
		return fmt.Errorf("%w: the request could not be built", issuer.ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	return c.do(req, out)
}

// do sends req and decodes a 200 reply into out. The errors are the package's sentinels with a fixed sentence: a
// reply body or a header is never copied into one.
func (c *Client) do(req *http.Request, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s %s did not answer", issuer.ErrUnavailable, req.Method, req.URL.Path)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized:
		return issuer.ErrBroken
	case resp.StatusCode == http.StatusForbidden:
		return issuer.ErrMissingScope
	default:
		return fmt.Errorf("%w: %s %s answered %d", issuer.ErrUnavailable, req.Method, req.URL.Path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil || json.Unmarshal(body, out) != nil {
		return fmt.Errorf("%w: %s %s sent a reply that is not valid", issuer.ErrUnavailable, req.Method, req.URL.Path)
	}
	return nil
}
