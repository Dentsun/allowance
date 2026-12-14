// Command runner is an agent brain for tests and demos. With --brain=script it creates the agents a scenario
// file describes, funds them on the local chain (never when ALLOWANCE_HOSTED is set), and makes the file's MCP tool
// calls against the gateway, failing when a result is not the one the file expects. With --brain=llm it claims the
// task the owner queued for one agent and lets a language model drive it (ADR 0042); that brain runs only on a local
// machine, never in CI and never against a hosted gateway (ADR 0053).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"

	"github.com/Dentsun/allowance/internal/brain"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/scenario"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "runner:", err)
		os.Exit(1)
	}
}

// newModel builds the real provider. A test replaces it to point the provider at an httptest server.
var newModel = func(key brain.Secret, model string, maxTokens int64) brain.Model {
	return brain.NewAnthropic(key, model, maxTokens)
}

var sellerName = regexp.MustCompile("^[a-z0-9-]{1,20}$")

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	or := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	brainName := fs.String("brain", "script", "script runs a scenario file; llm drives the agent's queued task with a language model")
	file := fs.String("scenario", "", "the scenario file to run")
	gateway := fs.String("gateway", or("ALLOWANCE_GATEWAY_URL", "http://127.0.0.1:8081"), "the gateway's base URL")
	compose := fs.String("compose-file", "deploy/compose/compose.yml", "the Compose file whose services a fault step pauses")
	rpc := fs.String("chain-rpc", or("ALLOWANCE_CHAIN_RPC_URL", devchain.LocalRPCURL), "the chain RPC URL agents are funded on")
	token := fs.String("token", or("ALLOWANCE_TOKEN_ADDRESS", devchain.LocalMockUSDC), "the token contract agents are funded in")
	model := fs.String("model", or("ALLOWANCE_MODEL_NAME", brain.DefaultModel), "the model the llm brain uses")
	var sellers []brain.Server
	fs.Func("seller-mcp", "name=url of a seller MCP server the llm brain may use; repeatable", func(v string) error {
		name, url, ok := strings.Cut(v, "=")
		if !ok || !sellerName.MatchString(name) || name == brain.GatewayServer || (!strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://")) {
			return errors.New("--seller-mcp must be name=url with a lowercase name and an http or https URL")
		}
		sellers = append(sellers, brain.Server{Name: name, URL: url})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case *brainName == "llm":
		return runLLM(ctx, getenv, out, *gateway, *model, sellers)
	case *brainName != "script":
		return fmt.Errorf("unknown brain %q: use script or llm", *brainName)
	case *file == "":
		return errors.New("--scenario is required")
	}
	data, err := os.ReadFile(*file) //nolint:gosec // the operator names the scenario file
	if err != nil {
		return err
	}
	sc, err := scenario.Parse(data)
	if err != nil {
		return err
	}
	hosted, err := config.ParseHosted(getenv("ALLOWANCE_HOSTED"))
	if err != nil {
		return err
	}
	email, password := getenv("ALLOWANCE_OWNER_EMAIL"), getenv("ALLOWANCE_OWNER_PASSWORD")
	if email == "" || password == "" {
		// A throwaway owner for this run: nobody needs to log in as it afterwards.
		email, password = "runner-"+randomHex(8)+"@example.com", randomHex(16)
	}
	faults := scenario.ComposeFaults{File: *compose} // pauses services for fault steps and reads the seller's log for delivery steps
	return scenario.Runner{
		Gateway: *gateway, OwnerEmail: email, OwnerPassword: password, RPCURL: *rpc, Token: *token, Hosted: hosted,
		Faults: faults, Logs: faults, Out: out,
	}.Run(ctx, sc)
}

// runLLM checks that the LLM brain may run here, in this order so each refusal names one condition: a hosted gateway
// (an unparseable flag refuses too), then CI, then a non-local environment, then the two keys, then the model's price.
// Only then is a provider built.
func runLLM(ctx context.Context, getenv func(string) string, out io.Writer, gateway, model string, sellers []brain.Server) error {
	hosted, hostedErr := config.ParseHosted(getenv("ALLOWANCE_HOSTED"))
	switch {
	case hosted || hostedErr != nil:
		return errors.New("--brain=llm is off on a hosted gateway (ALLOWANCE_HOSTED): visitors drive agents with their own MCP clients")
	case getenv("CI") != "":
		return errors.New("--brain=llm is off when CI is set")
	case getenv("ALLOWANCE_ENV") != "local":
		return errors.New("--brain=llm runs only when ALLOWANCE_ENV is local")
	case getenv("ALLOWANCE_MODEL_API_KEY") == "":
		return errors.New("--brain=llm needs the model API key in ALLOWANCE_MODEL_API_KEY")
	case getenv("ALLOWANCE_AGENT_KEY") == "":
		return errors.New("--brain=llm needs the agent's key in ALLOWANCE_AGENT_KEY")
	}
	price, err := brain.PriceOf(model)
	if err != nil {
		return fmt.Errorf("--model: %w", err)
	}
	const maxTokens = brain.DefaultMaxTokens // one value for the provider's limit and the cost-cap worst case
	return brain.Run(ctx, brain.Config{
		Gateway: gateway, Key: brain.Secret(getenv("ALLOWANCE_AGENT_KEY")), Sellers: sellers,
		Model: newModel(brain.Secret(getenv("ALLOWANCE_MODEL_API_KEY")), model, maxTokens), Price: price,
		MaxTokens: maxTokens, Out: out,
	})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails on the platforms Go supports
	return hex.EncodeToString(b)
}
