package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/money"
)

const (
	// checkWithin is how long a check polls by default: long enough for a gateway loop to catch up.
	checkWithin = 30 * time.Second
	checkEvery  = time.Second
)

// linkIssuer makes the owner's issuer account and links its pair, before any agent exists.
func (x *run) linkIssuer(ctx context.Context) error {
	if x.Issuer == nil {
		return errors.New("the scenario links an issuer and the runner has no issuer driver")
	}
	micros, _ := money.Parse(x.sc.Issuer.Fund) // Parse checked it
	o, err := x.Issuer.NewOwner(ctx, micros)
	if err != nil {
		return err
	}
	x.issuer = o
	return x.linkPair(ctx)
}

func (x *run) linkPair(ctx context.Context) error {
	id, secret := x.issuer.Pair()
	x.Evidence.secret("issuer secret", secret)
	_, err := x.owner.PutIssuerConnection(ctx, drizzle.Name, api.IssuerConnectionPut{ClientId: id, ClientSecret: secret})
	return err
}

func (x *run) ownerStep(ctx context.Context, o OwnerAction) error {
	switch {
	case o.Webhook != "":
		return x.setWebhook(ctx, o.Webhook)
	case o.Connect != "":
		id := x.agents[o.Connect]
		allocation := o.Allocation
		if allocation == "" {
			allocation = "0.00"
		}
		if _, err := x.owner.ConnectAgentIssuer(ctx, id, api.AgentIssuerCreate{OpeningAllocation: allocation}); err != nil {
			return err
		}
		micros, _ := money.Parse(allocation) // Parse checked it
		x.allocated[o.Connect] += micros
		for _, a := range x.sc.Agents {
			if a.ID == o.Connect && a.Card != nil {
				newCard, err := x.issuer.SetCard(ctx, id.String(), a.Card.FakeOutcome)
				return x.replaceCard(ctx, id, newCard, err)
			}
		}
		return nil
	case o.Disconnect != "":
		_, err := x.owner.DisconnectAgentIssuer(ctx, x.agents[o.Disconnect])
		return err
	}
	if err := x.issuer.NewPair(ctx); err != nil {
		return err
	}
	return x.linkPair(ctx)
}

func (x *run) issuerStep(ctx context.Context, agent string, a IssuerAction) error {
	if a.CloseDay {
		if !x.Issuer.Smoke() {
			return errSmokeOnly
		}
		status, err := x.Issuer.CloseDay(ctx)
		x.dayStatus = status
		return err
	}
	if a.Revoke {
		return x.issuer.Revoke(ctx)
	}
	id := x.agents[agent]
	newCard, err := x.issuer.SetRule(ctx, id.String(), a.Rule)
	return x.replaceCard(ctx, id, newCard, err)
}

// replaceCard has the gateway fetch the agent's new card when the issuer change rides on the card.
func (x *run) replaceCard(ctx context.Context, id uuid.UUID, newCard bool, err error) error {
	if err != nil || !newCard {
		return err
	}
	_, err = x.owner.ReplaceAgentIssuerCard(ctx, id)
	return err
}

// check polls until every fact the check names holds, then checks the trial balance once if it names one.
func (x *run) check(ctx context.Context, agent string, c IssuerCheck) error {
	if c.Mode == "smoke" && !x.Issuer.Smoke() {
		return errSmokeOnly
	}
	within := checkWithin
	if c.Within != "" {
		within, _ = time.ParseDuration(c.Within) // Parse checked it
	}
	deadline := time.Now().Add(within)
	for {
		err := x.facts(ctx, agent, c)
		if err == nil && c.TrialBalance != "" {
			return x.Issuer.TrialBalance(ctx)
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(checkEvery):
		}
	}
}

func (x *run) facts(ctx context.Context, agent string, c IssuerCheck) error {
	if c.MainBalance != "" {
		got, err := x.issuer.MainBalance(ctx)
		if err != nil {
			return err
		}
		if err := sameAmount("the main balance", c.MainBalance, got); err != nil {
			return err
		}
	}
	if c.Available != "" || c.Held != "" {
		got, err := x.issuer.Agent(ctx, x.agents[agent].String())
		if err != nil {
			return err
		}
		if err := sameAmount(agent+"'s available funds", c.Available, got.AvailableMicros); err != nil {
			return err
		}
		if err := sameAmount(agent+"'s held funds", c.Held, got.HeldMicros); err != nil {
			return err
		}
	}
	if c.Cleared != "" {
		got, err := x.issuer.Agent(ctx, x.agents[agent].String())
		if err != nil {
			return err
		}
		if err := sameAmount(agent+"'s cleared funds", c.Cleared, x.allocated[agent]-got.PostedMicros); err != nil {
			return err
		}
	}
	if c.Settled != "" && x.dayStatus != "settled" {
		return fmt.Errorf("the last day close ended %q, want settled", x.dayStatus)
	}
	if len(c.Trace) > 0 {
		if err := x.traceFacts(ctx, agent, c.Trace); err != nil {
			return err
		}
	}
	if c.Connection != "" {
		conn, err := x.owner.GetIssuerConnection(ctx, drizzle.Name)
		if err != nil {
			return err
		}
		if string(conn.Status) != c.Connection {
			return fmt.Errorf("the connection is %s, want %s", conn.Status, c.Connection)
		}
	}
	if c.Link != "" {
		// Repeating a disconnect changes nothing and returns the link; it also has the gateway ask the issuer again.
		link, err := x.owner.DisconnectAgentIssuer(ctx, x.agents[agent])
		if err != nil {
			return err
		}
		if string(link.Status) != c.Link {
			return fmt.Errorf("%s's link is %s, want %s", agent, link.Status, c.Link)
		}
	}
	return nil
}

// traceFacts reads the trace of the agent's last tool call and wants a span from every named service.
func (x *run) traceFacts(ctx context.Context, agent string, want []string) error {
	id, ok := x.traces[agent]
	if !ok {
		return fmt.Errorf("%s has made no tool call to trace", agent)
	}
	got, err := x.Issuer.TraceServices(ctx, id)
	if err != nil {
		return err
	}
	for _, service := range want {
		if !slices.Contains(got, service) {
			return fmt.Errorf("trace %s has spans from %v, none from %s", id, got, service)
		}
	}
	return nil
}

func sameAmount(what, want string, gotMicros int64) error {
	if want == "" {
		return nil
	}
	if micros, _ := money.Parse(want); micros != gotMicros { // Parse checked it
		return fmt.Errorf("%s is %s, want %s", what, money.Format(gotMicros), want)
	}
	return nil
}

// shopSession returns the checkout session the name stands for, creating it on first use.
func (x *run) shopSession(ctx context.Context, name string) (string, error) {
	if id, ok := x.shop[name]; ok {
		return id, nil
	}
	if x.Shop == "" {
		return "", errors.New("a pay_checkout session needs the runner's Shop URL")
	}
	id, err := newShopSession(ctx, x.Shop)
	if err != nil {
		return "", err
	}
	x.shop[name] = id
	return id, nil
}

// newShopSession opens a Shop3 checkout session for one tee-black-m ($35.00) over its REST routes and returns its ID.
func newShopSession(ctx context.Context, shop string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, shop+"/checkout_sessions", bytes.NewReader([]byte(`{"line_items":[{"id":"tee-black-m"}]}`)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("API-Version", "2026-04-17")
	req.Header.Set("Idempotency-Key", "scenario-"+uuid.NewString())
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // the shop URL is the test's own setting
	if err != nil {
		return "", fmt.Errorf("create a checkout session: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var session struct{ ID string }
	if err := json.Unmarshal(body, &session); resp.StatusCode != http.StatusCreated || err != nil || session.ID == "" {
		return "", fmt.Errorf("create a checkout session: Shop3 answered %d", resp.StatusCode)
	}
	return session.ID, nil
}
