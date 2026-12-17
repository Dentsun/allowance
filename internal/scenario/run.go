package scenario

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/mcpclient"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/ownerclient"
)

// callTimeout is longer than the pay flow's 75-second wait, so a slow payment is the gateway's answer, not ours.
const callTimeout = 150 * time.Second

const unpauseTimeout = 30 * time.Second

// Runner runs scenarios against one gateway. It signs the owner up (or logs in), creates each scenario agent,
// mints its funds, and then calls the gateway's MCP tools with the agent's own key.
type Runner struct {
	Gateway       string
	OwnerEmail    string
	OwnerPassword string
	// RPCURL and Token say where agent wallets are funded (see devchain).
	RPCURL, Token string
	// Hosted is ALLOWANCE_HOSTED: the gateway is a public demo with no operator money, so a scenario may not mint (ADR 0053).
	Hosted bool
	// Faults runs `fault` steps; it may be nil for a scenario that has none.
	Faults Faults
	// Shop is Shop3 as this process reaches it, such as http://127.0.0.1:8082, for the sessions pay_checkout steps name.
	Shop string
	// ShopAdminKey is the bearer key of Shop3's ship and refund routes, for a shop step. Shop3's Compose file sets a
	// development key; it is not a secret.
	ShopAdminKey string
	// Issuer drives the card issuer for a scenario with an issuer setup; it may be nil for one without.
	Issuer IssuerDriver
	// Evidence, when set, collects the tool replies and secrets of the run for a secret scan; it may be nil.
	Evidence *Evidence
	// Logs reads the sample seller's log for a delivery step; it may be nil for a scenario that has none.
	Logs LogReader
	Out  io.Writer
}

// run is the state of one scenario run.
type run struct {
	Runner
	sc       *Scenario
	owner    *ownerclient.Client
	agents   map[string]uuid.UUID // scenario agent ID to gateway agent ID
	sessions map[string]*sdk.ClientSession
	paused   map[string]bool
	issuer   IssuerOwner
	shop     map[string]string // session name to checkout session ID
	// allocated is what the owner moved to each connected agent's card, in micros, for the cleared check.
	allocated map[string]int64
	// traces is the trace ID of each agent's last tool call, for the trace check.
	traces map[string]string
	// dayStatus is the batch status the last day close ended in.
	dayStatus string
	// orders maps a session name to the order its pay_checkout made.
	orders map[string]string
	// purchases maps an agent and the request ID it used to the purchase its pay result named.
	purchases map[purchaseKey]uuid.UUID
	// webhookSecret is the secret of the webhook the last owner webhook step set.
	webhookSecret string
	// ownerKeys is the throwaway key of each owner-held agent, which never leaves this process; wallets is the wallet
	// address the gateway gave each agent.
	ownerKeys map[string]*ecdsa.PrivateKey
	wallets   map[string]string
}

// errSmokeOnly marks a check only the real issuer can answer, which is not run against the fake (ADR 0007).
var errSmokeOnly = errors.New("smoke only, not run against the fake issuer")

type bearer struct{ key string }

// traceKey carries the trace ID a step's tool calls start, which bearer puts on the request as a W3C traceparent.
type traceKey struct{}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	if id, ok := r.Context().Value(traceKey{}).(string); ok {
		var span [8]byte
		_, _ = rand.Read(span[:])
		r.Header.Set("traceparent", "00-"+id+"-"+hex.EncodeToString(span[:])+"-01")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// newTraceID returns a random 128-bit trace ID in hex.
func newTraceID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Run provisions the scenario's agents and runs its steps in order. It stops at the first step that does not
// match and always resumes any service it paused.
func (r Runner) Run(ctx context.Context, sc *Scenario) (err error) {
	if r.Hosted {
		for _, a := range sc.Agents {
			if a.Fund != "" {
				return fmt.Errorf("%s: agent %s has a fund line, and the runner mints nothing when ALLOWANCE_HOSTED is set: a hosted agent is funded by the faucet", sc.Name, a.ID)
			}
		}
	}
	x := &run{Runner: r, sc: sc, owner: ownerclient.New(r.Gateway), agents: map[string]uuid.UUID{},
		sessions: map[string]*sdk.ClientSession{}, paused: map[string]bool{}, shop: map[string]string{},
		allocated: map[string]int64{}, traces: map[string]string{}, orders: map[string]string{}, purchases: map[purchaseKey]uuid.UUID{},
		ownerKeys: map[string]*ecdsa.PrivateKey{}, wallets: map[string]string{}}
	err = x.provision(ctx)
	defer func() {
		for _, s := range x.sessions {
			_ = s.Close()
		}
	}()
	if err != nil {
		return err
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpauseTimeout) // a hung docker call must not hang a Ctrl-C
		defer cancel()
		for service := range x.paused {
			if uerr := r.Faults.Unpause(uctx, service); uerr != nil {
				err = errors.Join(err, uerr)
			}
		}
	}()
	for i, s := range sc.Steps {
		err := x.step(ctx, s)
		if errors.Is(err, errSmokeOnly) {
			_, _ = fmt.Fprintf(r.Out, "skip %s step %d: %s: %v\n", sc.Name, i+1, s.describe(), err)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: step %d: %w", sc.Name, i+1, err)
		}
		_, _ = fmt.Fprintf(r.Out, "ok   %s step %d: %s\n", sc.Name, i+1, s.describe())
	}
	return nil
}

func (s Step) describe() string {
	switch {
	case s.Fault != nil && s.Fault.Pause != "":
		return "pause " + s.Fault.Pause
	case s.Fault != nil:
		return "unpause " + s.Fault.Unpause
	case s.Wait != "":
		return "wait " + s.Wait
	case s.Owner != nil && s.Owner.Confirm != "":
		return "owner confirms " + s.Owner.Confirm
	case s.Owner != nil && s.Owner.Reject != "":
		return "owner rejects " + s.Owner.Reject
	case s.Owner != nil && s.Owner.SignConfirm != "":
		return "owner signs and confirms " + s.Owner.SignConfirm
	case s.Owner != nil && s.Owner.Withdraw != "":
		return "owner withdraws " + s.Owner.Withdraw
	case s.Provider != nil:
		return "provider signatures of " + s.Agent
	case s.Owner != nil && s.Owner.Webhook != "":
		return "owner sets the webhook" // not its URL: it is a secret
	case s.Delivery != nil:
		return "delivery of " + s.Delivery.Event + " for " + s.Delivery.Request
	case s.Owner != nil && s.Owner.Connect != "":
		return "connect " + s.Owner.Connect + " with " + s.Owner.Allocation
	case s.Owner != nil && s.Owner.Disconnect != "":
		return "disconnect " + s.Owner.Disconnect
	case s.Owner != nil:
		return "link a new key pair"
	case s.Issuer != nil && s.Issuer.Revoke:
		return "revoke the key pair at the issuer"
	case s.Issuer != nil && s.Issuer.CloseDay:
		return "close the issuer's business day"
	case s.Issuer != nil:
		return "issuer rule " + s.Issuer.Rule + " for " + s.Agent
	case s.Check != nil:
		return strings.TrimSpace("check " + s.Agent + " " + show(s.Check))
	case s.Shop != nil && s.Shop.Ship != "":
		return "shop ships the order of " + s.Shop.Ship
	case s.Shop != nil:
		return "shop refunds the order of " + s.Shop.Refund
	case s.Session != "":
		return s.Tool + " session " + s.Session
	}
	if id, ok := s.Args["request_id"]; ok {
		return fmt.Sprintf("%s %v", s.Tool, id)
	}
	return s.Tool
}

// provision signs the owner up, links the issuer when the scenario has one, and creates the agents. The sessions it
// opened stay in x.sessions even when it fails, so the caller can close them.
func (x *run) provision(ctx context.Context) error {
	if err := x.owner.SignUp(ctx, x.OwnerEmail, x.OwnerPassword); err != nil && !ownerclient.IsStatus(err, http.StatusConflict) {
		return fmt.Errorf("sign up: %w", err)
	}
	if err := x.owner.Login(ctx, x.OwnerEmail, x.OwnerPassword); err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	// A made-up checkout profile, so card checkouts can buy goods (ADR 0074).
	if err := x.owner.PutProfile(ctx, api.ProfileInput{
		Name: "Scenario Owner", Email: x.OwnerEmail, LineOne: "1 Test Street", City: "Springfield", Region: "OR", PostalCode: "97477", Country: "US",
	}); err != nil {
		return fmt.Errorf("profile: %w", err)
	}
	if x.sc.Issuer != nil {
		if err := x.linkIssuer(ctx); err != nil {
			return fmt.Errorf("issuer setup: %w", err)
		}
	}
	for _, a := range x.sc.Agents {
		agent, ownerKey, err := x.createAgent(ctx, x.owner, x.sc.Name, a)
		if err != nil {
			return fmt.Errorf("agent %s: %w", a.ID, err)
		}
		x.agents[a.ID], x.wallets[a.ID] = agent.Id, agent.WalletAddress
		if ownerKey != nil {
			x.ownerKeys[a.ID] = ownerKey
		}
		x.Evidence.agent(agent.Id, agent.Key)
		s, err := mcpclient.ConnectClient(ctx, x.Gateway+"/mcp", &http.Client{Transport: bearer{agent.Key}, Timeout: callTimeout})
		if err != nil {
			return fmt.Errorf("agent %s: connect to /mcp: %w", a.ID, err)
		}
		x.sessions[a.ID] = s
	}
	return nil
}

// createAgent makes one scenario agent and returns it with its key, which never leaves this process. For an owner-held
// agent it also returns the throwaway key whose address is the agent's wallet.
func (r Runner) createAgent(ctx context.Context, owner *ownerclient.Client, scenario string, a Agent) (api.AgentWithKey, *ecdsa.PrivateKey, error) {
	in := api.AgentCreate{Name: scenario + " " + a.ID, Rules: api.RulesInput{PerPurchase: a.Rules.PerPurchase, Daily: a.Rules.Daily}}
	if a.Rules.AnySeller {
		in.Rules.AnySeller = &a.Rules.AnySeller
	}
	if len(a.Rules.AllowedSellers) > 0 {
		in.Rules.AllowedSellers = &a.Rules.AllowedSellers
	}
	if a.Rules.Confirm != "" {
		mode := api.ConfirmMode(a.Rules.Confirm)
		in.Rules.Confirm = &mode
	}
	if a.Rules.ConfirmAbove != "" {
		in.Rules.ConfirmAbove = &a.Rules.ConfirmAbove
	}
	if a.ExpiresIn != "" {
		d, _ := time.ParseDuration(a.ExpiresIn) // Parse checked it
		at := time.Now().Add(d)
		in.ExpiresAt = &at
	}
	var ownerKey *ecdsa.PrivateKey
	switch a.Custody {
	case string(api.WalletCustodyOwner):
		var err error
		if ownerKey, err = crypto.GenerateKey(); err != nil {
			return api.AgentWithKey{}, nil, err
		}
		address := crypto.PubkeyToAddress(ownerKey.PublicKey).Hex()
		in.Wallet = &api.WalletInput{Custody: api.WalletCustodyOwner, Address: &address}
		r.Evidence.secret("owner test key", hex.EncodeToString(crypto.FromECDSA(ownerKey)))
	case string(api.WalletCustodyProvider):
		in.Wallet = &api.WalletInput{Custody: api.WalletCustodyProvider}
	}
	agent, err := owner.CreateAgent(ctx, in)
	if err != nil {
		return api.AgentWithKey{}, nil, err
	}
	if a.Fund != "" {
		micros, err := money.Parse(a.Fund)
		if err != nil {
			return api.AgentWithKey{}, nil, fmt.Errorf("fund %q: %w", a.Fund, err)
		}
		if err := devchain.Mint(ctx, r.RPCURL, r.Token, agent.WalletAddress, micros); err != nil {
			return api.AgentWithKey{}, nil, err
		}
	}
	if a.Frozen {
		frozen := true
		if _, err := owner.PatchAgent(ctx, agent.Id, api.AgentUpdate{Frozen: &frozen}); err != nil {
			return api.AgentWithKey{}, nil, err
		}
	}
	return agent, ownerKey, nil
}

func (x *run) step(ctx context.Context, s Step) error {
	switch {
	case s.Wait != "":
		d, _ := time.ParseDuration(s.Wait)
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	case s.Fault != nil:
		if x.Faults == nil {
			return errors.New("the scenario has a fault step and the runner has no way to inject faults")
		}
		if s.Fault.Pause != "" {
			x.paused[s.Fault.Pause] = true
			return x.Faults.Pause(ctx, s.Fault.Pause)
		}
		err := x.Faults.Unpause(ctx, s.Fault.Unpause)
		if err == nil {
			delete(x.paused, s.Fault.Unpause) // a failed unpause stays marked so the exit cleanup retries it
		}
		return err
	case s.Owner != nil && (s.Owner.Confirm != "" || s.Owner.Reject != "" || s.Owner.SignConfirm != ""):
		return x.answerPurchase(ctx, x.agentOrFirst(s.Agent), *s.Owner)
	case s.Owner != nil && s.Owner.Withdraw != "":
		return x.withdraw(ctx, x.agentOrFirst(s.Agent), *s.Owner)
	case s.Provider != nil:
		return x.providerStep(ctx, x.agentOrFirst(s.Agent), *s.Provider)
	case s.Owner != nil:
		return x.ownerStep(ctx, *s.Owner)
	case s.Issuer != nil:
		return x.issuerStep(ctx, s.Agent, *s.Issuer)
	case s.Check != nil:
		return x.check(ctx, s.Agent, *s.Check)
	case s.Shop != nil:
		return x.shopStep(ctx, *s.Shop)
	case s.Delivery != nil:
		return x.deliveryStep(ctx, x.agentOrFirst(s.Agent), *s.Delivery)
	}
	agent := x.agentOrFirst(s.Agent)
	if s.Session != "" {
		id, err := x.shopSession(ctx, s.Session)
		if err != nil {
			return err
		}
		s.Args = maps.Clone(s.Args)
		if s.Args == nil {
			s.Args = map[string]any{}
		}
		s.Args["checkout_session_id"] = id
	}
	id := newTraceID()
	x.traces[agent] = id
	reply, err := x.call(context.WithValue(ctx, traceKey{}, id), x.sessions[agent], s)
	if err == nil && s.Session != "" {
		x.rememberOrder(s.Session, reply)
	}
	if err == nil {
		x.rememberPurchase(agent, s.Args, reply)
	}
	return err
}

// call makes the step's tool call Times times and checks every reply. It returns the first reply.
func (r Runner) call(ctx context.Context, session *sdk.ClientSession, s Step) (any, error) {
	times := max(s.Times, 1)
	replies := make([]any, times)
	errs := make([]error, times)
	one := func(i int) {
		replies[i], errs[i] = callTool(ctx, session, s.Tool, s.Args)
		if errs[i] == nil {
			r.Evidence.reply(s.describe(), replies[i])
		}
	}
	if s.Parallel {
		var wg sync.WaitGroup
		for i := range times {
			wg.Add(1)
			go func() { defer wg.Done(); one(i) }()
		}
		wg.Wait()
	} else {
		for i := range times {
			if one(i); errs[i] != nil {
				break
			}
		}
	}
	for i := range times {
		if errs[i] != nil {
			return nil, fmt.Errorf("call %d: %w", i+1, errs[i])
		}
		if err := match(s.Expect, replies[i], ""); err != nil {
			return nil, fmt.Errorf("call %d: %w", i+1, err)
		}
		if show(replies[i]) != show(replies[0]) {
			return nil, fmt.Errorf("call %d answered differently from call 1: %s against %s", i+1, show(replies[i]), show(replies[0]))
		}
	}
	return replies[0], nil
}

// callTool returns the tool's structured result. A tool error comes back as {"is_error": true, "text": ...} so
// a scenario can expect it.
func callTool(ctx context.Context, s *sdk.ClientSession, tool string, args map[string]any) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := s.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return map[string]any{"is_error": true, "text": mcpclient.Text(res)}, nil
	}
	return res.StructuredContent, nil
}
