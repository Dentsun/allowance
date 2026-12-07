//go:build integration

package purchases_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/links"
)

// The card half of get_budget reads the agent's balance through its link: against the fake issuer here, which the
// issuer suite holds to the same contract as Drizzle.
func TestLinksCardBalance_ReadsTheIssuerThroughTheLink(t *testing.T) {
	c := newCheckoutRig(t)
	ctx := context.Background()

	lone := c.agent(agentOpts{})
	if _, err := c.links.CardBalance(ctx, lone.ID); !errors.Is(err, links.ErrNotLinked) {
		t.Fatalf("an agent with no link: err = %v, want ErrNotLinked", err)
	}

	a := c.cardAgent(agentOpts{})
	link, err := c.q.GetAgentIssuerLink(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.links.Move(ctx, c.connRow, link, 20*unit, "fund-1", true); err != nil {
		t.Fatal(err)
	}
	if link.CardLast4 == "" {
		t.Fatal("the linked card has no last four to carry")
	}
	got, err := c.links.CardBalance(ctx, a.ID)
	if err != nil || got != (links.CardView{Status: links.StatusActive, Last4: link.CardLast4, AvailableMicros: 20 * unit}) {
		t.Fatalf("active link: %+v, %v", got, err)
	}

	c.issuer.SetUnavailable(true)
	got, err = c.links.CardBalance(ctx, a.ID)
	if !errors.Is(err, issuer.ErrUnavailable) || got.Status != links.StatusActive {
		t.Fatalf("issuer down: %+v, %v; want ErrUnavailable with the link's status", got, err)
	}
	c.issuer.SetUnavailable(false)

	// A broken connection is not a card that can pay (pay_checkout refuses it), and its key pair is not sent again.
	b := c.agent(agentOpts{})
	c.onboard(b)
	linkB, err := c.q.GetAgentIssuerLink(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.issuer.SetUnavailable(true)
	if err := c.q.MarkIssuerConnectionBroken(ctx, db.MarkIssuerConnectionBrokenParams{ID: c.connRow.ID, SecretEnc: c.connRow.SecretEnc}); err != nil {
		t.Fatal(err)
	}
	got, err = c.links.CardBalance(ctx, b.ID)
	if err != nil || got != (links.CardView{Status: "broken", Last4: linkB.CardLast4}) {
		t.Fatalf("broken connection: %+v, %v", got, err)
	}

	if _, err := c.q.StartOffboarding(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	c.issuer.SetUnavailable(true) // a closing link is not asked
	got, err = c.links.CardBalance(ctx, a.ID)
	if err != nil || got != (links.CardView{Status: links.StatusClosing, Last4: link.CardLast4}) {
		t.Fatalf("closing link: %+v, %v", got, err)
	}
}
