package scenario

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/devchain"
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
	// Faults runs `fault` steps; it may be nil for a scenario that has none.
	Faults Faults
	Out    io.Writer
}

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// Run provisions the scenario's agents and runs its steps in order. It stops at the first step that does not
// match and always resumes any service it paused.
func (r Runner) Run(ctx context.Context, sc *Scenario) (err error) {
	sessions, err := r.provision(ctx, sc)
	defer func() {
		for _, s := range sessions {
			_ = s.Close()
		}
	}()
	if err != nil {
		return err
	}
	paused := map[string]bool{}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpauseTimeout) // a hung docker call must not hang a Ctrl-C
		defer cancel()
		for service := range paused {
			if uerr := r.Faults.Unpause(uctx, service); uerr != nil {
				err = errors.Join(err, uerr)
			}
		}
	}()
	for i, s := range sc.Steps {
		if err := r.step(ctx, sc, sessions, paused, s); err != nil {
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
	}
	if id, ok := s.Args["request_id"]; ok {
		return fmt.Sprintf("%s %v", s.Tool, id)
	}
	return s.Tool
}

// provision returns the sessions it opened even when it fails, so the caller can close them.
func (r Runner) provision(ctx context.Context, sc *Scenario) (map[string]*sdk.ClientSession, error) {
	owner := ownerclient.New(r.Gateway)
	if err := owner.SignUp(ctx, r.OwnerEmail, r.OwnerPassword); err != nil && !ownerclient.IsStatus(err, http.StatusConflict) {
		return nil, fmt.Errorf("sign up: %w", err)
	}
	if err := owner.Login(ctx, r.OwnerEmail, r.OwnerPassword); err != nil {
		return nil, fmt.Errorf("log in: %w", err)
	}
	sessions := map[string]*sdk.ClientSession{}
	for _, a := range sc.Agents {
		key, err := r.createAgent(ctx, owner, sc.Name, a)
		if err != nil {
			return sessions, fmt.Errorf("agent %s: %w", a.ID, err)
		}
		transport := &sdk.StreamableClientTransport{
			Endpoint: r.Gateway + "/mcp", HTTPClient: &http.Client{Transport: bearer{key}, Timeout: callTimeout}, DisableStandaloneSSE: true,
		}
		s, err := sdk.NewClient(&sdk.Implementation{Name: "allowance-runner", Version: "v0"}, nil).Connect(ctx, transport, nil)
		if err != nil {
			return sessions, fmt.Errorf("agent %s: connect to /mcp: %w", a.ID, err)
		}
		sessions[a.ID] = s
	}
	return sessions, nil
}

// createAgent makes one scenario agent and returns its key, which never leaves this process.
func (r Runner) createAgent(ctx context.Context, owner *ownerclient.Client, scenario string, a Agent) (string, error) {
	in := api.AgentCreate{Name: scenario + " " + a.ID, Rules: api.RulesInput{PerPurchase: a.Rules.PerPurchase, Daily: a.Rules.Daily}}
	if a.Rules.AnySeller {
		in.Rules.AnySeller = &a.Rules.AnySeller
	}
	if len(a.Rules.AllowedSellers) > 0 {
		in.Rules.AllowedSellers = &a.Rules.AllowedSellers
	}
	if a.ExpiresIn != "" {
		d, _ := time.ParseDuration(a.ExpiresIn) // Parse checked it
		at := time.Now().Add(d)
		in.ExpiresAt = &at
	}
	agent, err := owner.CreateAgent(ctx, in)
	if err != nil {
		return "", err
	}
	if a.Fund != "" {
		micros, err := money.Parse(a.Fund)
		if err != nil {
			return "", fmt.Errorf("fund %q: %w", a.Fund, err)
		}
		if err := devchain.Mint(ctx, r.RPCURL, r.Token, agent.WalletAddress, micros); err != nil {
			return "", err
		}
	}
	if a.Frozen {
		frozen := true
		if _, err := owner.PatchAgent(ctx, agent.Id, api.AgentUpdate{Frozen: &frozen}); err != nil {
			return "", err
		}
	}
	return agent.Key, nil
}

func (r Runner) step(ctx context.Context, sc *Scenario, sessions map[string]*sdk.ClientSession, paused map[string]bool, s Step) error {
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
		if r.Faults == nil {
			return errors.New("the scenario has a fault step and the runner has no way to inject faults")
		}
		if s.Fault.Pause != "" {
			paused[s.Fault.Pause] = true
			return r.Faults.Pause(ctx, s.Fault.Pause)
		}
		err := r.Faults.Unpause(ctx, s.Fault.Unpause)
		if err == nil {
			delete(paused, s.Fault.Unpause) // a failed unpause stays marked so the exit cleanup retries it
		}
		return err
	}
	agent := s.Agent
	if agent == "" {
		agent = sc.Agents[0].ID
	}
	return r.call(ctx, sessions[agent], s)
}

// call makes the step's tool call Times times and checks every reply.
func (r Runner) call(ctx context.Context, session *sdk.ClientSession, s Step) error {
	times := max(s.Times, 1)
	replies := make([]any, times)
	errs := make([]error, times)
	one := func(i int) { replies[i], errs[i] = callTool(ctx, session, s.Tool, s.Args) }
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
			return fmt.Errorf("call %d: %w", i+1, errs[i])
		}
		if err := match(s.Expect, replies[i], ""); err != nil {
			return fmt.Errorf("call %d: %w", i+1, err)
		}
		if show(replies[i]) != show(replies[0]) {
			return fmt.Errorf("call %d answered differently from call 1: %s against %s", i+1, show(replies[i]), show(replies[0]))
		}
	}
	return nil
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
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				text += tc.Text
			}
		}
		return map[string]any{"is_error": true, "text": text}, nil
	}
	return res.StructuredContent, nil
}
