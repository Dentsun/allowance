// Command runner is an agent brain for tests and demos. With --brain=script it creates the agents a scenario
// file describes, funds them on the local chain, and makes the file's MCP tool calls against the gateway,
// failing when a result is not the one the file expects.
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

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	or := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	brain := fs.String("brain", "script", "script runs a scenario file; llm is not built yet")
	file := fs.String("scenario", "", "the scenario file to run")
	gateway := fs.String("gateway", or("ALLOWANCE_GATEWAY_URL", "http://127.0.0.1:8081"), "the gateway's base URL")
	compose := fs.String("compose-file", "deploy/compose/compose.yml", "the Compose file whose services a fault step pauses")
	rpc := fs.String("chain-rpc", or("ALLOWANCE_CHAIN_RPC_URL", devchain.LocalRPCURL), "the chain RPC URL agents are funded on")
	token := fs.String("token", or("ALLOWANCE_TOKEN_ADDRESS", devchain.LocalMockUSDC), "the token contract agents are funded in")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case *brain == "llm":
		return errors.New("--brain=llm is not built yet")
	case *brain != "script":
		return fmt.Errorf("unknown brain %q: use script", *brain)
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
	email, password := getenv("ALLOWANCE_OWNER_EMAIL"), getenv("ALLOWANCE_OWNER_PASSWORD")
	if email == "" || password == "" {
		// A throwaway owner for this run: nobody needs to log in as it afterwards.
		email, password = "runner-"+randomHex(8)+"@example.com", randomHex(16)
	}
	return scenario.Runner{
		Gateway: *gateway, OwnerEmail: email, OwnerPassword: password, RPCURL: *rpc, Token: *token,
		Faults: scenario.ComposeFaults{File: *compose}, Out: out,
	}.Run(ctx, sc)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails on the platforms Go supports
	return hex.EncodeToString(b)
}
