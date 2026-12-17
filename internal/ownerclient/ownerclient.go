// Package ownerclient is a small client for the owner REST API, used by the CLI and the scripted runner. Every
// mutating call carries an Idempotency-Key: a fresh one, or for a withdrawal the one the caller gives.
package ownerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

// Error is a refusal by the gateway: its status and the reason it gave. The message is left out on purpose.
type Error struct {
	Status int
	Reason string
}

func (e *Error) Error() string { return fmt.Sprintf("gateway answered %d %s", e.Status, e.Reason) }

// IsStatus reports whether err is a gateway refusal with that HTTP status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// Client talks to one gateway as one owner. Call Login before the calls that need a token.
type Client struct {
	base  string
	http  *http.Client
	token string
}

// New returns a Client for the gateway at base, such as http://127.0.0.1:8081.
func New(base string) *Client {
	return &Client{base: base, http: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	key := ""
	if method != http.MethodGet {
		key = uuid.NewString()
	}
	_, err := c.send(ctx, method, path, key, "", in, out)
	return err
}

// send sends one request with key as its Idempotency-Key and ifMatch as its If-Match, leaving off either when empty,
// and returns the reply's ETag.
func (c *Client) send(ctx context.Context, method, path, key, ifMatch string, in, out any) (string, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return "", err
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req) //nolint:gosec // the gateway URL is the operator's own setting
	if err != nil {
		return "", fmt.Errorf("reach the gateway: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		var e api.Error
		_ = json.Unmarshal(raw, &e)
		return "", &Error{Status: resp.StatusCode, Reason: e.Reason}
	}
	etag := resp.Header.Get("ETag")
	if out == nil {
		return etag, nil
	}
	return etag, json.Unmarshal(raw, out)
}

// SignUp creates the owner.
func (c *Client) SignUp(ctx context.Context, email, password string) error {
	return c.do(ctx, http.MethodPost, "/v1/owners", api.Credentials{Email: email, Password: password}, nil)
}

// Login gets a session token and keeps it for the next calls. It lasts 15 minutes.
func (c *Client) Login(ctx context.Context, email, password string) error {
	var s api.Session
	if err := c.do(ctx, http.MethodPost, "/v1/sessions", api.Credentials{Email: email, Password: password}, &s); err != nil {
		return err
	}
	c.token = s.Token
	return nil
}

// SetDeliveryAddress sets where the NFTs agents buy are delivered; empty means each agent's own wallet.
func (c *Client) SetDeliveryAddress(ctx context.Context, address string) error {
	return c.do(ctx, http.MethodPatch, "/v1/owners/me", api.OwnerUpdate{DeliveryAddress: address}, nil)
}

// PutProfile replaces the owner's checkout profile, which the gateway sends to a shop before a card payment.
func (c *Client) PutProfile(ctx context.Context, in api.ProfileInput) error {
	return c.do(ctx, http.MethodPut, "/v1/profile", in, nil)
}

// PutWebhook sets the owner's webhook. The reply holds the secret, which the gateway shows only once, and each call makes a new one.
func (c *Client) PutWebhook(ctx context.Context, url string) (api.WebhookWithSecret, error) {
	var out api.WebhookWithSecret
	return out, c.do(ctx, http.MethodPut, "/v1/webhook", api.WebhookInput{Url: url}, &out)
}

// GetWebhook reads the owner's webhook, without its secret. A 404 means there is none.
func (c *Client) GetWebhook(ctx context.Context) (api.Webhook, error) {
	var out api.Webhook
	return out, c.do(ctx, http.MethodGet, "/v1/webhook", nil, &out)
}

// DeleteWebhook removes the owner's webhook and gives up the events still waiting to be sent.
func (c *Client) DeleteWebhook(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/v1/webhook", nil, nil)
}

// ListEvents reads a page of the owner's purchase events numbered above after. Send the page's NextAfter as the next after.
func (c *Client) ListEvents(ctx context.Context, after int64) (api.EventPage, error) {
	var out api.EventPage
	return out, c.do(ctx, http.MethodGet, "/v1/events?after="+strconv.FormatInt(after, 10), nil, &out)
}

// CreateAgent creates an agent. The reply holds the agent key, which the gateway shows only once.
func (c *Client) CreateAgent(ctx context.Context, in api.AgentCreate) (api.AgentWithKey, error) {
	var out api.AgentWithKey
	return out, c.do(ctx, http.MethodPost, "/v1/agents", in, &out)
}

// ConfirmPurchase says yes to a purchase that waits for the owner. The gateway starts the payment and replies at once, so
// the purchase it returns has not been paid yet.
func (c *Client) ConfirmPurchase(ctx context.Context, id uuid.UUID) (api.Purchase, error) {
	var out api.Purchase
	return out, c.do(ctx, http.MethodPost, "/v1/purchases/"+id.String()+"/confirm", nil, &out)
}

// ConfirmSignedPurchase says yes to a wallet payment from an owner-held wallet, with the owner's signature of the
// payment PurchasePayment returned.
func (c *Client) ConfirmSignedPurchase(ctx context.Context, id uuid.UUID, sig api.OwnerSignature) (api.Purchase, error) {
	var out api.Purchase
	return out, c.do(ctx, http.MethodPost, "/v1/purchases/"+id.String()+"/confirm", sig, &out)
}

// PurchasePayment reads the payment an owner-held wallet signs for a waiting purchase, as EIP-712 typed data.
func (c *Client) PurchasePayment(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
	var out json.RawMessage
	return out, c.do(ctx, http.MethodGet, "/v1/purchases/"+id.String()+"/payment", nil, &out)
}

// RejectPurchase says no to a purchase that waits for the owner: it is declined and nothing is paid.
func (c *Client) RejectPurchase(ctx context.Context, id uuid.UUID) (api.Purchase, error) {
	var out api.Purchase
	return out, c.do(ctx, http.MethodPost, "/v1/purchases/"+id.String()+"/reject", nil, &out)
}

// ListAgents returns the owner's agents.
func (c *Client) ListAgents(ctx context.Context) ([]api.Agent, error) {
	var out []api.Agent
	return out, c.do(ctx, http.MethodGet, "/v1/agents", nil, &out)
}

// GetAgent reads one agent and the ETag of its allowed-seller list.
func (c *Client) GetAgent(ctx context.Context, id uuid.UUID) (api.Agent, string, error) {
	var out api.Agent
	etag, err := c.send(ctx, http.MethodGet, "/v1/agents/"+id.String(), "", "", nil, &out)
	return out, etag, err
}

// PatchAgent changes an agent's rules or freezes it.
func (c *Client) PatchAgent(ctx context.Context, id uuid.UUID, in api.AgentUpdate) (api.Agent, error) {
	return c.PatchAgentIfMatch(ctx, id, "", in)
}

// PatchAgentIfMatch is PatchAgent applied only while the allowed-seller list still has the ETag etag; otherwise the
// gateway refuses with 412 and changes nothing. An empty etag makes it unconditional.
func (c *Client) PatchAgentIfMatch(ctx context.Context, id uuid.UUID, etag string, in api.AgentUpdate) (api.Agent, error) {
	var out api.Agent
	_, err := c.send(ctx, http.MethodPatch, "/v1/agents/"+id.String(), uuid.NewString(), etag, in, &out)
	return out, err
}

// ListActivity returns the agent's newest activity rows, up to the API's limit of 200.
func (c *Client) ListActivity(ctx context.Context, id uuid.UUID) ([]api.Activity, error) {
	var out []api.Activity
	return out, c.do(ctx, http.MethodGet, "/v1/agents/"+id.String()+"/activity?limit=200", nil, &out)
}

// PutIssuerConnection links the owner's account at the issuer with a key pair, or replaces the pair of a link.
func (c *Client) PutIssuerConnection(ctx context.Context, issuerName string, in api.IssuerConnectionPut) (api.IssuerConnection, error) {
	var out api.IssuerConnection
	return out, c.do(ctx, http.MethodPut, "/v1/issuer-connections/"+url.PathEscape(issuerName), in, &out)
}

// GetIssuerConnection reads the owner's connection to the issuer.
func (c *Client) GetIssuerConnection(ctx context.Context, issuerName string) (api.IssuerConnection, error) {
	var out api.IssuerConnection
	return out, c.do(ctx, http.MethodGet, "/v1/issuer-connections/"+url.PathEscape(issuerName), nil, &out)
}

// ConnectAgentIssuer connects the agent to the owner's issuer card with an opening allocation.
func (c *Client) ConnectAgentIssuer(ctx context.Context, id uuid.UUID, in api.AgentIssuerCreate) (api.AgentIssuer, error) {
	var out api.AgentIssuer
	return out, c.do(ctx, http.MethodPost, "/v1/agents/"+id.String()+"/issuer", in, &out)
}

// DisconnectAgentIssuer disconnects the agent from the issuer. Repeating it changes nothing and returns the link.
func (c *Client) DisconnectAgentIssuer(ctx context.Context, id uuid.UUID) (api.AgentIssuer, error) {
	var out api.AgentIssuer
	return out, c.do(ctx, http.MethodDelete, "/v1/agents/"+id.String()+"/issuer", nil, &out)
}

// ReplaceAgentIssuerCard asks the issuer for a new card, which the gateway keeps sealed.
func (c *Client) ReplaceAgentIssuerCard(ctx context.Context, id uuid.UUID) (api.AgentIssuer, error) {
	var out api.AgentIssuer
	return out, c.do(ctx, http.MethodPost, "/v1/agents/"+id.String()+"/issuer/card", nil, &out)
}

// Withdraw asks for a withdrawal from the agent's wallet under key, so repeating it with the same key withdraws once.
func (c *Client) Withdraw(ctx context.Context, agentID uuid.UUID, key string, in api.WithdrawalCreate) (api.Withdrawal, error) {
	var out api.Withdrawal
	_, err := c.send(ctx, http.MethodPost, "/v1/agents/"+agentID.String()+"/wallet/withdrawals", key, "", in, &out)
	return out, err
}

// ListWithdrawals returns the agent's withdrawals, newest first, with their current status.
func (c *Client) ListWithdrawals(ctx context.Context, agentID uuid.UUID) ([]api.Withdrawal, error) {
	var out []api.Withdrawal
	return out, c.do(ctx, http.MethodGet, "/v1/agents/"+agentID.String()+"/wallet/withdrawals", nil, &out)
}
