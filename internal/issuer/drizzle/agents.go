package drizzle

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/issuer"
)

type agentReply struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Allocation struct {
		Status string `json:"status"`
	} `json:"allocation"`
	Balance struct {
		AvailableMinor int64 `json:"available_minor"`
		HeldMinor      int64 `json:"held_minor"`
	} `json:"balance"`
}

type cardReply struct {
	Number string `json:"number"`
	Last4  string `json:"last4"`
	Expiry string `json:"expiry"`
}

// limits is the part of an agent create or PATCH body the gateway sends. The merchant and MCC lists are never sent:
// Drizzle replaces a list with what it is given, so an empty one would wipe a rule the owner set there.
type limits struct {
	PerTxnLimitMinor int64      `json:"per_txn_limit_minor"`
	DailyLimitMinor  int64      `json:"daily_limit_minor"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
}

func limitsOf(r issuer.Rules) limits {
	return limits{PerTxnLimitMinor: r.PerPurchaseCapCents(), DailyLimitMinor: r.DailyLimitCents(), ExpiresAt: r.ExpiresAt}
}

func agentPath(id string) string { return "/v1/agents/" + url.PathEscape(id) }

// Onboard creates the agent, keyed by external_ref (Drizzle ignores an Idempotency-Key here). A 200 is a repeat of a
// finished agent and carries no card number, so Card is nil and the caller asks for a new card.
func (c *Client) Onboard(ctx context.Context, conn issuer.Connection, a issuer.AgentSpec) (issuer.IssuerAgent, error) {
	opening, err := issuer.ExactCents(a.OpeningAllocationMicros)
	if err != nil {
		return issuer.IssuerAgent{}, err
	}
	body := struct {
		Name        string `json:"name"`
		ExternalRef string `json:"external_ref"`
		limits
		OpeningAllocationMinor int64 `json:"opening_allocation_minor"`
	}{Name: a.Name, ExternalRef: a.ID, limits: limitsOf(a.Rules), OpeningAllocationMinor: opening}
	var reply struct {
		Agent agentReply `json:"agent"`
		Card  *cardReply `json:"card"`
	}
	path := "/v1/accounts/" + url.PathEscape(conn.AccountID) + "/agents"
	if _, err := c.call(ctx, conn, http.MethodPost, path, "", body, &reply, http.StatusCreated, http.StatusOK); err != nil {
		return issuer.IssuerAgent{}, err
	}
	out := issuer.IssuerAgent{ID: reply.Agent.ID, Status: reply.Agent.Status, Allocation: issuer.AllocationStatus(reply.Agent.Allocation.Status)}
	if reply.Card != nil && reply.Card.Number != "" {
		out.Card = &issuer.Card{Number: reply.Card.Number, Last4: reply.Card.Last4, Expiry: reply.Card.Expiry}
	}
	return out, nil
}

// Balance reads the agent's sub-account and status.
func (c *Client) Balance(ctx context.Context, conn issuer.Connection, issuerAgentID string) (issuer.Balance, error) {
	var a agentReply
	if _, err := c.call(ctx, conn, http.MethodGet, agentPath(issuerAgentID), "", nil, &a, http.StatusOK); err != nil {
		return issuer.Balance{}, err
	}
	return issuer.Balance{
		AvailableMicros: a.Balance.AvailableMinor * microsPerCent, HeldMicros: a.Balance.HeldMinor * microsPerCent, Status: a.Status,
	}, nil
}

// Allocate moves money from the main balance to the agent, under the caller's key.
func (c *Client) Allocate(ctx context.Context, conn issuer.Connection, issuerAgentID string, micros int64, key string) error {
	return c.move(ctx, conn, issuerAgentID, "/allocations", micros, key)
}

// Return moves money from the agent back to the main balance, under the caller's key.
func (c *Client) Return(ctx context.Context, conn issuer.Connection, issuerAgentID string, micros int64, key string) error {
	return c.move(ctx, conn, issuerAgentID, "/returns", micros, key)
}

// move refuses an amount that is not a positive whole number of cents before it sends anything.
func (c *Client) move(ctx context.Context, conn issuer.Connection, id, route string, micros int64, key string) error {
	cents, err := issuer.ExactCents(micros)
	if err != nil {
		return err
	}
	if cents == 0 {
		return fmt.Errorf("%w: the amount must be above zero", issuer.ErrInvalidRequest)
	}
	body := struct {
		AmountMinor int64 `json:"amount_minor"`
	}{cents}
	_, err = c.call(ctx, conn, http.MethodPost, agentPath(id)+route, key, body, nil, http.StatusCreated)
	return err
}

// SyncRules sends the cap and the daily limit, and the expiry only when there is one.
func (c *Client) SyncRules(ctx context.Context, conn issuer.Connection, issuerAgentID string, r issuer.Rules) error {
	_, err := c.call(ctx, conn, http.MethodPatch, agentPath(issuerAgentID), "", limitsOf(r), nil, http.StatusOK)
	return err
}

// Freeze freezes or unfreezes the agent.
func (c *Client) Freeze(ctx context.Context, conn issuer.Connection, issuerAgentID string, frozen bool) error {
	body := struct {
		Status string `json:"status"`
	}{issuer.StatusActive}
	if frozen {
		body.Status = issuer.StatusFrozen
	}
	_, err := c.call(ctx, conn, http.MethodPatch, agentPath(issuerAgentID), "", body, nil, http.StatusOK)
	return err
}

// ReplaceCard asks for a new card under a key of its own: Drizzle answers a repeated key without the number (ADR 0035).
func (c *Client) ReplaceCard(ctx context.Context, conn issuer.Connection, issuerAgentID string) (issuer.Card, error) {
	var card cardReply
	path := agentPath(issuerAgentID) + "/card"
	if _, err := c.call(ctx, conn, http.MethodPost, path, uuid.NewString(), nil, &card, http.StatusCreated); err != nil {
		return issuer.Card{}, err
	}
	if card.Number == "" {
		return issuer.Card{}, fmt.Errorf("%w: POST %s sent no card number", issuer.ErrUnavailable, path)
	}
	return issuer.Card{Number: card.Number, Last4: card.Last4, Expiry: card.Expiry}, nil
}

// Offboard starts closing the agent. Drizzle answers 202 to a closing or closed agent too.
func (c *Client) Offboard(ctx context.Context, conn issuer.Connection, issuerAgentID string) error {
	_, err := c.call(ctx, conn, http.MethodDelete, agentPath(issuerAgentID), "", nil, nil, http.StatusAccepted)
	return err
}
