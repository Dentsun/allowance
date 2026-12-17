// Package scenario reads scenario files and runs them as an agent would: provision agents, then make MCP tool
// calls and compare each result with what the file expects. The end-to-end suite and `make demo` share it.
package scenario

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/money"
)

// Tools a step may call.
var tools = []string{"get_budget", "pay_x402", "pay_checkout", "list_purchases"}

// The issuer-side rules an issuer step can set, and the fake issuer's card outcomes an agent can start with.
var (
	issuerRules  = []string{"merchant_not_allowed", "over_cap", "frozen"}
	fakeOutcomes = []string{"approved", "insufficient_funds", "over_limit", "not_permitted", "restricted", "timeout"}
	// confirmModes are the owner's confirm settings, and eventTypes the webhook events a delivery step may wait for (ADR 0091).
	confirmModes = []string{string(api.Never), string(api.Always), string(api.Above)}
	// custodyKinds are who may hold an agent's wallet key (ADR 0099).
	custodyKinds = []string{string(api.WalletCustodyGateway), string(api.WalletCustodyOwner), string(api.WalletCustodyProvider)}
	eventTypes   = []string{events.TypeAwaitingConfirmation, events.TypeApproved, events.TypeDeclined, events.TypeExpired, events.TypePaidNoDelivery, events.TypeRefunded}
)

// Scenario is one scenario file.
type Scenario struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// Issuer gives the owner an account at the card issuer, funded and linked, before the agents are made. Nil means
	// the owner has no issuer.
	Issuer *IssuerSetup `yaml:"issuer"`
	Agents []Agent      `yaml:"agents"`
	Steps  []Step       `yaml:"steps"`
}

// IssuerSetup is the owner's account at the issuer. Fund is its main balance in USD.
type IssuerSetup struct {
	Fund string `yaml:"fund"`
}

// Agent is an agent the harness creates before the first step. Amounts are strings, which the YAML library keeps
// as written; in a free-form map (args, expectations) it would turn an unquoted 1.50 into a float, so Parse refuses one.
type Agent struct {
	ID    string `yaml:"id"`
	Rules Rules  `yaml:"rules"`
	// Fund is minted to the agent's wallet. Empty means an empty wallet.
	Fund   string `yaml:"fund"`
	Frozen bool   `yaml:"frozen"`
	// Custody is who holds the wallet's key: gateway (the default), owner or provider. For owner the harness makes a
	// throwaway key and gives the gateway its address; for provider the stack's custody provider makes the account.
	Custody string `yaml:"custody"`
	// ExpiresIn sets the agent's expiry that long after it is created (a Go duration such as 3s).
	ExpiresIn string `yaml:"expires_in"`
	// Card is applied once the agent is connected to the issuer.
	Card *AgentCard `yaml:"card"`
}

// AgentCard picks the fake issuer's card for the agent, which decides how Shop3's mock acquirer answers it. The real
// issuer ignores it: there the balance and rules decide.
type AgentCard struct {
	FakeOutcome string `yaml:"fake_outcome"`
}

// Rules are the owner's rules for an agent.
type Rules struct {
	PerPurchase    string   `yaml:"per_purchase"`
	Daily          string   `yaml:"daily"`
	AnySeller      bool     `yaml:"any_seller"`
	AllowedSellers []string `yaml:"allowed_sellers"`
	// Confirm is never, always or above; above takes ConfirmAbove (USD). Empty leaves the gateway's default for a new agent.
	Confirm      string `yaml:"confirm"`
	ConfirmAbove string `yaml:"confirm_above"`
}

// Step is one thing the harness does. Exactly one of Tool, Fault, Wait, Owner, Issuer, Check, Shop, Delivery and Provider is set.
type Step struct {
	// Agent names who makes the call, or whom an issuer step, a check, an owner confirm or reject or a delivery is about. A call, an owner confirm or reject and a delivery default to the first agent.
	Agent string         `yaml:"agent"`
	Tool  string         `yaml:"tool"`
	Args  map[string]any `yaml:"args"`
	// Times repeats the same call, one after the other or, with Parallel, all at once. Every reply must then be
	// the same as the first.
	Times    int            `yaml:"times"`
	Parallel bool           `yaml:"parallel"`
	Expect   map[string]any `yaml:"expect"`
	Fault    *Fault         `yaml:"fault"`
	Wait     string         `yaml:"wait"`
	// Session names a Shop3 checkout session for a pay_checkout step. The first step with a name creates the session
	// and later ones reuse it; its ID goes into the call as checkout_session_id.
	Session string        `yaml:"session"`
	Owner   *OwnerAction  `yaml:"owner"`
	Issuer  *IssuerAction `yaml:"issuer"`
	Check   *IssuerCheck  `yaml:"check"`
	Shop    *ShopAction   `yaml:"shop"`
	// Delivery reads the sample seller's log for a webhook delivery.
	Delivery *Delivery `yaml:"delivery"`
	// Provider counts the custody provider's signatures for the step's agent.
	Provider *ProviderCheck `yaml:"provider"`
}

// ProviderCheck waits until the custody provider's fake has signed exactly Signs times for the step's agent's wallet,
// read from the sample seller's log, which serves the fake. Within (default 30s) bounds the wait for a count that is
// still short; a count above Signs fails at once.
type ProviderCheck struct {
	Signs  *int   `yaml:"signs"`
	Within string `yaml:"within"`
}

// Delivery waits until the sample seller's log shows the delivery of Event about the purchase the step's agent made under the
// request ID Request, to the seller's /hooks/<Hook> path, and checks it as a receiver would: the signature against the
// secret of the owner's webhook step, and the headers against the body. Within (default 30s) bounds the wait.
type Delivery struct {
	Hook    string `yaml:"hook"`
	Event   string `yaml:"event"`
	Request string `yaml:"request"`
	Within  string `yaml:"within"`
}

// ShopAction is an admin step at Shop3 on the order a pay_checkout session made, which the shop's operator would do
// out of the gateway's sight. Exactly one field is set, naming the session.
type ShopAction struct {
	// Ship has the shop capture the order's payment (it also ships by itself after a short delay).
	Ship string `yaml:"ship"`
	// Refund has the shop refund the order: the gateway learns of it from the shop's order, not from this step.
	Refund string `yaml:"refund"`
}

// OwnerAction is one owner call. Exactly one field is set (Allocation goes with Connect).
type OwnerAction struct {
	// Confirm and Reject answer the purchase the step's agent asked for under that request ID, which must be waiting.
	Confirm string `yaml:"confirm"`
	Reject  string `yaml:"reject"`
	// SignConfirm confirms the purchase the same way for an owner-held wallet: it reads the payment, signs it with the
	// agent's test key and sends the signature. WrongKey signs with a fresh key that is not the agent's.
	SignConfirm string `yaml:"sign_confirm"`
	WrongKey    bool   `yaml:"wrong_key"`
	// Withdraw asks the gateway to send that many USD from the step's agent's wallet to a fixed address.
	Withdraw string `yaml:"withdraw"`
	// Refused says the gateway must refuse a Confirm, SignConfirm or Withdraw with that reason code; the step fails if it
	// answers another reason or accepts.
	Refused string `yaml:"refused"`
	// Webhook sets the owner's webhook to this URL, and keeps the secret the gateway answers with for a delivery step.
	Webhook string `yaml:"webhook"`
	// Connect connects the agent to the issuer with Allocation (USD) moved to its card.
	Connect    string `yaml:"connect"`
	Allocation string `yaml:"allocation"`
	Disconnect string `yaml:"disconnect"`
	// NewPair gets a new key pair for the same issuer account and links it again.
	NewPair bool `yaml:"new_pair"`
}

// IssuerAction is done at the issuer, out of the gateway's sight. Rule applies to the step's agent.
type IssuerAction struct {
	// Rule is one of merchant_not_allowed, over_cap and frozen.
	Rule string `yaml:"rule"`
	// Revoke revokes the owner's current key pair.
	Revoke bool `yaml:"revoke"`
	// CloseDay closes the issuer's business day as its operator does (drizzlectl close-day): clearing is cut and netted,
	// and the settlement is sent. Only the real issuer has a day to close, so it needs mode: smoke.
	CloseDay bool   `yaml:"close_day"`
	Mode     string `yaml:"mode"`
}

// IssuerCheck reads what the gateway's replies do not show. Every fact set must hold, and the check polls until they
// do or Within (default 30s) passes. Available, Held and Link are about the step's agent.
type IssuerCheck struct {
	// MainBalance, Available and Held are USD amounts at the issuer.
	MainBalance string `yaml:"main_balance"`
	Available   string `yaml:"available"`
	Held        string `yaml:"held"`
	// Link is the agent's link status in the gateway; only closed is checked.
	Link string `yaml:"link"`
	// Connection is the owner's issuer connection status in the gateway: active or broken.
	Connection string `yaml:"connection"`
	// TrialBalance ok means the issuer's books balance.
	TrialBalance string `yaml:"trial_balance"`
	// Cleared is the USD of the agent's allocations that have cleared: what the issuer posted against its sub-account, as
	// the allocations less its posted balance. It shows after the issuer's day close.
	Cleared string `yaml:"cleared"`
	// Settled ok means the last day close ended with the day's settlement confirmed.
	Settled string `yaml:"settled"`
	// Trace lists the services that must have spans in the trace of the agent's last tool call, read from the issuer's
	// trace store by trace ID (ADR 0043).
	Trace []string `yaml:"trace"`
	// Mode smoke marks a check only the real issuer can answer (held money, the trial balance, a cleared capture, a
	// settlement, a trace). Against the fake it is logged and not run (ADR 0007).
	Mode   string `yaml:"mode"`
	Within string `yaml:"within"`
}

// Fault pauses or resumes a Compose service, which stands in for an outage.
type Fault struct {
	Pause   string `yaml:"pause"`
	Unpause string `yaml:"unpause"`
}

// Parse reads and checks a scenario file.
func Parse(data []byte) (*Scenario, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var sc Scenario
	if err := dec.Decode(&sc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("scenario: %w", err)
	}
	if len(sc.Agents) == 0 {
		return nil, errors.New("scenario: at least one agent is needed")
	}
	ids := map[string]bool{}
	for _, a := range sc.Agents {
		if a.ID == "" || ids[a.ID] {
			return nil, fmt.Errorf("scenario: agent id %q is empty or repeated", a.ID)
		}
		ids[a.ID] = true
		if a.ExpiresIn != "" {
			if _, err := time.ParseDuration(a.ExpiresIn); err != nil {
				return nil, fmt.Errorf("scenario: agent %s: expires_in: %w", a.ID, err)
			}
		}
	}
	if sc.Issuer != nil {
		if _, err := money.Parse(sc.Issuer.Fund); err != nil {
			return nil, fmt.Errorf("scenario: issuer fund: %w", err)
		}
	}
	for _, a := range sc.Agents {
		if a.Card != nil && !slices.Contains(fakeOutcomes, a.Card.FakeOutcome) {
			return nil, fmt.Errorf("scenario: agent %s: unknown fake_outcome %q", a.ID, a.Card.FakeOutcome)
		}
		if err := a.Rules.checkConfirm(); err != nil {
			return nil, fmt.Errorf("scenario: agent %s: %w", a.ID, err)
		}
		if a.Custody != "" && !slices.Contains(custodyKinds, a.Custody) {
			return nil, fmt.Errorf("scenario: agent %s: custody is one of %v", a.ID, custodyKinds)
		}
	}
	for i, s := range sc.Steps {
		if err := s.check(ids, sc.Issuer != nil); err != nil {
			return nil, fmt.Errorf("scenario: step %d: %w", i+1, err)
		}
	}
	return &sc, nil
}

func (r Rules) checkConfirm() error {
	switch {
	case r.Confirm == "" && r.ConfirmAbove == "":
		return nil
	case !slices.Contains(confirmModes, r.Confirm):
		return fmt.Errorf("confirm is one of %v", confirmModes)
	case (r.Confirm == "above") != (r.ConfirmAbove != ""):
		return errors.New("confirm_above goes with confirm: above, and only with it")
	case r.ConfirmAbove != "":
		if _, err := money.Parse(r.ConfirmAbove); err != nil {
			return fmt.Errorf("confirm_above: %w", err)
		}
	}
	return nil
}

func (s Step) check(ids map[string]bool, hasIssuer bool) error {
	if count(s.Tool != "", s.Fault != nil, s.Wait != "", s.Owner != nil, s.Issuer != nil, s.Check != nil, s.Shop != nil, s.Delivery != nil, s.Provider != nil) != 1 {
		return errors.New("set exactly one of tool, fault, wait, owner, issuer, check, shop, delivery and provider")
	}
	if s.Agent != "" && !ids[s.Agent] {
		return fmt.Errorf("agent %q is not declared", s.Agent)
	}
	if ((s.Owner != nil && s.Owner.needsIssuer()) || s.Issuer != nil || s.Check != nil) && !hasIssuer {
		return errors.New("issuer-side owner steps, issuer steps and check steps need the scenario's issuer setup")
	}
	if s.Session != "" && s.Tool != "pay_checkout" {
		return errors.New("session goes only with pay_checkout")
	}
	switch {
	case s.Shop != nil:
		if (s.Shop.Ship == "") == (s.Shop.Refund == "") {
			return errors.New("shop needs exactly one of ship and refund, each naming a session")
		}
	case s.Delivery != nil:
		return s.Delivery.check()
	case s.Provider != nil:
		return s.Provider.check()
	case s.Owner != nil:
		return s.Owner.check(ids)
	case s.Issuer != nil:
		return s.Issuer.check(s.Agent)
	case s.Check != nil:
		return s.Check.check(s.Agent)
	case s.Wait != "":
		if _, err := time.ParseDuration(s.Wait); err != nil {
			return fmt.Errorf("wait: %w", err)
		}
	case s.Fault != nil:
		if (s.Fault.Pause == "") == (s.Fault.Unpause == "") {
			return errors.New("fault needs one of pause and unpause")
		}
	case !slices.Contains(tools, s.Tool):
		return fmt.Errorf("unknown tool %q", s.Tool)
	}
	if s.Parallel && s.Times < 2 {
		return errors.New("parallel needs times of 2 or more")
	}
	// A float anywhere would carry a rounded amount into a payment or an expectation.
	return noFloats(s.Args, s.Expect)
}

func count(conds ...bool) int {
	n := 0
	for _, c := range conds {
		if c {
			n++
		}
	}
	return n
}

// needsIssuer reports whether the action is about the issuer, as against the owner's purchases and webhook.
func (o OwnerAction) needsIssuer() bool { return o.Connect != "" || o.Disconnect != "" || o.NewPair }

func (d Delivery) check() error {
	switch {
	case d.Hook == "" || d.Request == "":
		return errors.New("delivery needs a hook and the request ID of the purchase")
	case !slices.Contains(eventTypes, d.Event):
		return fmt.Errorf("delivery event is one of %v", eventTypes)
	}
	if d.Within != "" {
		if _, err := time.ParseDuration(d.Within); err != nil {
			return fmt.Errorf("within: %w", err)
		}
	}
	return nil
}

func (p ProviderCheck) check() error {
	if p.Signs == nil || *p.Signs < 0 {
		return errors.New("provider needs signs, the number of signatures the agent's wallet has had, 0 or more")
	}
	if p.Within != "" {
		if _, err := time.ParseDuration(p.Within); err != nil {
			return fmt.Errorf("within: %w", err)
		}
	}
	return nil
}

func (o OwnerAction) check(ids map[string]bool) error {
	if count(o.Connect != "", o.Disconnect != "", o.NewPair, o.Confirm != "", o.Reject != "", o.Webhook != "", o.SignConfirm != "", o.Withdraw != "") != 1 {
		return errors.New("owner needs exactly one of connect, disconnect, new_pair, confirm, reject, webhook, sign_confirm and withdraw")
	}
	switch {
	case o.WrongKey && o.SignConfirm == "":
		return errors.New("wrong_key goes only with sign_confirm")
	case o.Refused != "" && o.Confirm == "" && o.SignConfirm == "" && o.Withdraw == "":
		return errors.New("refused goes only with confirm, sign_confirm and withdraw")
	}
	if o.Withdraw != "" {
		if _, err := money.Parse(o.Withdraw); err != nil {
			return fmt.Errorf("withdraw: %w", err)
		}
	}
	if o.Webhook != "" && !strings.HasPrefix(o.Webhook, "http://") && !strings.HasPrefix(o.Webhook, "https://") {
		return errors.New("webhook is a URL")
	}
	if o.Allocation != "" && o.Connect == "" {
		return errors.New("allocation goes only with connect")
	}
	for _, id := range []string{o.Connect, o.Disconnect} {
		if id != "" && !ids[id] {
			return fmt.Errorf("agent %q is not declared", id)
		}
	}
	if o.Allocation != "" {
		if _, err := money.Parse(o.Allocation); err != nil {
			return fmt.Errorf("allocation: %w", err)
		}
	}
	return nil
}

func (a IssuerAction) check(agent string) error {
	switch {
	case count(a.Rule != "", a.Revoke, a.CloseDay) != 1:
		return errors.New("issuer needs exactly one of rule, revoke and close_day")
	case a.Mode != "" && a.Mode != "smoke":
		return errors.New("mode can only be smoke")
	case a.CloseDay && a.Mode != "smoke":
		return errors.New("close_day is done only at the real issuer: mark the step mode: smoke")
	case a.Rule != "" && !slices.Contains(issuerRules, a.Rule):
		return fmt.Errorf("unknown issuer rule %q", a.Rule)
	case a.Rule != "" && agent == "":
		return errors.New("an issuer rule needs the step's agent")
	}
	return nil
}

func (c IssuerCheck) check(agent string) error {
	if count(c.MainBalance != "", c.Available != "", c.Held != "", c.Link != "", c.Connection != "", c.TrialBalance != "",
		c.Cleared != "", c.Settled != "", len(c.Trace) > 0) == 0 {
		return errors.New("check needs at least one fact")
	}
	for _, amount := range []string{c.MainBalance, c.Available, c.Held, c.Cleared} {
		if amount == "" {
			continue
		}
		if _, err := money.Parse(amount); err != nil {
			return fmt.Errorf("check: %w", err)
		}
	}
	switch {
	case (c.Available != "" || c.Held != "" || c.Link != "" || c.Cleared != "" || len(c.Trace) > 0) && agent == "":
		return errors.New("available, held, link, cleared and trace checks need the step's agent")
	case c.Link != "" && c.Link != "closed":
		return errors.New("link can only be checked for closed")
	case c.Connection != "" && c.Connection != "active" && c.Connection != "broken":
		return errors.New("connection is active or broken")
	case c.TrialBalance != "" && c.TrialBalance != "ok":
		return errors.New("trial_balance can only be ok")
	case c.Mode != "" && c.Mode != "smoke":
		return errors.New("mode can only be smoke")
	case c.Settled != "" && c.Settled != "ok":
		return errors.New("settled can only be ok")
	case slices.Contains(c.Trace, ""):
		return errors.New("trace names services, and none may be empty")
	case (c.Held != "" || c.TrialBalance != "" || c.Cleared != "" || c.Settled != "" || len(c.Trace) > 0) && c.Mode != "smoke":
		return errors.New("held, trial_balance, cleared, settled and trace are seen only by the real issuer: mark the check mode: smoke")
	}
	if c.Within != "" {
		if _, err := time.ParseDuration(c.Within); err != nil {
			return fmt.Errorf("within: %w", err)
		}
	}
	return nil
}

func noFloats(values ...any) error {
	for _, v := range values {
		switch v := v.(type) {
		case float64:
			return errors.New("a number with a decimal point: quote amounts as strings")
		case map[string]any:
			for _, e := range v {
				if err := noFloats(e); err != nil {
					return err
				}
			}
		case []any:
			if err := noFloats(v...); err != nil {
				return err
			}
		}
	}
	return nil
}
