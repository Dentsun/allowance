// Command allowancectl manages agents from a terminal through the gateway's owner API. It logs in on every run
// with ALLOWANCE_OWNER_EMAIL and ALLOWANCE_OWNER_PASSWORD, so it keeps no token on disk.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/ownerclient"
)

const usage = `usage: allowancectl <command>

  signup                                     create the owner account
  agent create --name N --per-purchase 1.50 --daily 10.00 [--seller host[,host]] [--any-seller] [--expires-in 24h]
                     [--confirm never|always|above [--confirm-above 5.00]] [--custody provider | --custody owner --wallet-address 0x...]
  agent list
  agent freeze <id> | unfreeze <id>
  agent allow-seller <id> <host>
  agent withdraw <id> <to-address> <amount> [--key K]   withdraw USDC from the agent's wallet
  agent withdrawals <id>
  purchase confirm <id> | reject <id>        answer a purchase that waits for you
  purchase payment <id>                      print the payment your own wallet signs (an owner-held wallet)
  purchase confirm <id> --valid-before N --signature 0x...   confirm it with your wallet's signature
  webhook set <url>                          send purchase events to this URL; the signing secret is shown once
  webhook show | remove
  events list [--after N]                    purchase events numbered above N (default 0), oldest first
  fund <wallet-address> <amount>             mint mock USDC on the local chain (demo only)
  quickstart                                 make an owner and a funded test agent, print the connect command (demo only)

environment: ALLOWANCE_GATEWAY_URL (default http://127.0.0.1:8081), ALLOWANCE_OWNER_EMAIL, ALLOWANCE_OWNER_PASSWORD
quickstart reads ALLOWANCE_CHAIN_RPC_URL and ALLOWANCE_PUBLIC_URL instead of the owner's email and password`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "allowancectl:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "fund" {
		return fund(ctx, args[1:], getenv, out)
	}
	gateway := getenv("ALLOWANCE_GATEWAY_URL")
	if gateway == "" {
		gateway = "http://127.0.0.1:8081"
	}
	if args[0] == "quickstart" {
		return quickstart(ctx, gateway, getenv, out)
	}
	email, password := getenv("ALLOWANCE_OWNER_EMAIL"), getenv("ALLOWANCE_OWNER_PASSWORD")
	if email == "" || password == "" {
		return errors.New("set ALLOWANCE_OWNER_EMAIL and ALLOWANCE_OWNER_PASSWORD")
	}
	c := ownerclient.New(gateway)
	switch {
	case args[0] == "signup":
		if err := c.SignUp(ctx, email, password); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, "signed up", email)
		return nil
	case args[0] == "webhook" && len(args) > 1:
		if err := c.Login(ctx, email, password); err != nil {
			return err
		}
		return webhookCommand(ctx, c, args[1], args[2:], out)
	case args[0] == "events" && len(args) > 1 && args[1] == "list":
		if err := c.Login(ctx, email, password); err != nil {
			return err
		}
		return listEvents(ctx, c, args[2:], out)
	case args[0] == "purchase" && len(args) >= 3:
		if err := c.Login(ctx, email, password); err != nil {
			return err
		}
		return purchaseCommand(ctx, c, args[1:], out)
	case args[0] == "agent" && len(args) > 1:
		if err := c.Login(ctx, email, password); err != nil {
			return err
		}
		return agentCommand(ctx, c, args[1], args[2:], out)
	}
	return errors.New(usage)
}

// purchaseCommand answers a waiting purchase, or prints the payment an owner-held wallet signs for it. A confirm takes
// --valid-before and --signature together, for an owner-held wallet's payment (ADR 0100), or neither.
func purchaseCommand(ctx context.Context, c *ownerclient.Client, args []string, out io.Writer) error {
	verb, arg := args[0], args[1] //nolint:gosec // run passes at least two arguments
	fs := flag.NewFlagSet("purchase "+verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	validBefore := fs.Int64("valid-before", 0, "the validBefore the payment was signed with")
	signature := fs.String("signature", "", "your wallet's signature of the payment, 0x and 130 hex digits")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 { //nolint:gosec // run passes at least two arguments
		return errors.New(usage)
	}
	flags := 0
	fs.Visit(func(*flag.Flag) { flags++ })
	if (verb != "confirm" && flags != 0) || flags == 1 {
		return errors.New(usage)
	}
	id, err := uuid.Parse(arg)
	if err != nil {
		return err
	}
	var p api.Purchase
	switch {
	case verb == "payment":
		raw, err := c.PurchasePayment(ctx, id)
		if err != nil {
			return err
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, raw, "", "  "); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, pretty.String())
		return nil
	case verb == "confirm" && flags == 2:
		p, err = c.ConfirmSignedPurchase(ctx, id, api.OwnerSignature{ValidBefore: *validBefore, Signature: *signature})
	case verb == "confirm":
		p, err = c.ConfirmPurchase(ctx, id)
	case verb == "reject":
		p, err = c.RejectPurchase(ctx, id)
	default:
		return errors.New(usage)
	}
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "%s is %s\n", p.Id, p.Status)
	return nil
}

func webhookCommand(ctx context.Context, c *ownerclient.Client, verb string, args []string, out io.Writer) error {
	if verb == "set" && len(args) != 1 {
		return errors.New(usage)
	}
	switch {
	case verb == "set":
		w, err := c.PutWebhook(ctx, args[0])
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "webhook  %s\nsecret   %s\n(the secret is not shown again; set the webhook again to get a new one)\n", w.Url, w.Secret)
	case verb == "show" && len(args) == 0:
		w, err := c.GetWebhook(ctx)
		if ownerclient.IsStatus(err, http.StatusNotFound) {
			_, _ = fmt.Fprintln(out, "no webhook is set")
			return nil
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "webhook  %s\nset      %s\n", w.Url, w.CreatedAt.Format(time.RFC3339))
	case verb == "remove" && len(args) == 0:
		if err := c.DeleteWebhook(ctx); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, "webhook removed")
	default:
		return errors.New(usage)
	}
	return nil
}

// listEvents prints a page of the owner's events and the --after that reads the next page.
func listEvents(ctx context.Context, c *ownerclient.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("events list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	after := fs.Int64("after", 0, "read the events numbered above this")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *after < 0 {
		return errors.New(usage)
	}
	page, err := c.ListEvents(ctx, *after)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SEQ\tTYPE\tPURCHASE\tAMOUNT\tAT")
	for _, ev := range page.Events {
		p, _ := ev.Data.Purchase.(map[string]any)
		_, _ = fmt.Fprintf(w, "%d\t%s\t%v\t%v %v\t%s\n", ev.Seq, ev.Type, p["id"], p["amount"], p["currency"], ev.CreatedAt.Format(time.RFC3339))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "next: allowancectl events list --after %d\n", page.NextAfter)
	return nil
}

func agentCommand(ctx context.Context, c *ownerclient.Client, verb string, args []string, out io.Writer) error {
	switch verb {
	case "create":
		return create(ctx, c, args, out)
	case "list":
		agents, err := c.ListAgents(ctx)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tNAME\tSTATUS\tWALLET\tKEY\tPER PURCHASE\tDAILY")
		for _, a := range agents {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s…\t%s\t%s\n", a.Id, a.Name, a.Status, a.WalletAddress, a.KeyPrefix, a.Rules.PerPurchase, a.Rules.Daily)
		}
		return w.Flush()
	case "freeze", "unfreeze":
		if len(args) != 1 {
			return errors.New(usage)
		}
		id, err := uuid.Parse(args[0])
		if err != nil {
			return err
		}
		frozen := verb == "freeze"
		a, err := c.PatchAgent(ctx, id, api.AgentUpdate{Frozen: &frozen})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%s is %s\n", a.Id, a.Status)
		return nil
	case "allow-seller":
		if len(args) != 2 {
			return errors.New(usage)
		}
		id, err := uuid.Parse(args[0])
		if err != nil {
			return err
		}
		a, err := allowSeller(ctx, c, id, args[1])
		if ownerclient.IsStatus(err, http.StatusPreconditionFailed) {
			a, err = allowSeller(ctx, c, id, args[1]) // another edit landed between the read and the write
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "%s may pay: %s\n", a.Id, strings.Join(a.Rules.AllowedSellers, ", "))
		return nil
	case "withdraw":
		return withdraw(ctx, c, args, out)
	case "withdrawals":
		if len(args) != 1 {
			return errors.New(usage)
		}
		id, err := uuid.Parse(args[0])
		if err != nil {
			return err
		}
		list, err := c.ListWithdrawals(ctx, id)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tSTATUS\tAMOUNT\tTO\tTX")
		for _, x := range list {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", x.Id, x.Status, x.Amount, x.ToAddress, x.TxHash)
		}
		return w.Flush()
	}
	return errors.New(usage)
}

// allowSeller reads the agent's allowed-seller list and writes it back with host added, on the condition that the list
// has not changed in between (ADR 0071).
func allowSeller(ctx context.Context, c *ownerclient.Client, id uuid.UUID, host string) (api.Agent, error) {
	a, etag, err := c.GetAgent(ctx, id)
	if err != nil {
		return api.Agent{}, err
	}
	sellers := append(slices.Clone(a.Rules.AllowedSellers), host)
	return c.PatchAgentIfMatch(ctx, id, etag, api.AgentUpdate{Rules: &api.RulesPatch{AllowedSellers: &sellers}})
}

// withdraw sends one withdrawal; --key may come anywhere among the arguments. Without it a fresh key is made and
// printed before the request, so a reply lost on the way back can be retried without a second withdrawal.
func withdraw(ctx context.Context, c *ownerclient.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent withdraw", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "the Idempotency-Key")
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(positional) != 3 {
		return errors.New(usage)
	}
	id, err := uuid.Parse(positional[0])
	if err != nil {
		return err
	}
	if *key == "" {
		*key = uuid.NewString()
		_, _ = fmt.Fprintf(out, "key         %s (repeat with --key %s to retry safely)\n", *key, *key)
	}
	w, err := c.Withdraw(ctx, id, *key, api.WithdrawalCreate{ToAddress: positional[1], Amount: positional[2]})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "withdrawal  %s\nstatus      %s\namount      %s USDC\nto          %s\n", w.Id, w.Status, w.Amount, w.ToAddress)
	return nil
}

func create(ctx context.Context, c *ownerclient.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "the agent's name")
	perPurchase := fs.String("per-purchase", "", "cap on one purchase, such as 1.50")
	daily := fs.String("daily", "", "cap on one day's spending, such as 10.00")
	sellers := fs.String("seller", "", "allowed seller host names, comma separated")
	anySeller := fs.Bool("any-seller", false, "allow any seller")
	expires := fs.Duration("expires-in", 0, "expire the agent after this long")
	confirm := fs.String("confirm", "", "never, always or above: whether a purchase waits for you; the default is always with real money on, else never")
	confirmAbove := fs.String("confirm-above", "", "with --confirm above, the amount over which a purchase waits, such as 5.00")
	custody := fs.String("custody", "", "who holds the wallet's key: gateway (the default), owner or provider; it never changes")
	address := fs.String("wallet-address", "", "with --custody owner, your own wallet's address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *perPurchase == "" || *daily == "" {
		return errors.New("--name, --per-purchase and --daily are required")
	}
	if *address != "" && *custody == "" {
		return errors.New("--wallet-address goes with --custody owner")
	}
	in := api.AgentCreate{Name: *name, Rules: api.RulesInput{PerPurchase: *perPurchase, Daily: *daily}}
	if *sellers != "" {
		list := strings.Split(*sellers, ",")
		in.Rules.AllowedSellers = &list
	}
	if *anySeller {
		in.Rules.AnySeller = anySeller
	}
	if *confirm != "" {
		mode := api.ConfirmMode(*confirm)
		in.Rules.Confirm = &mode
	}
	if *confirmAbove != "" {
		in.Rules.ConfirmAbove = confirmAbove
	}
	if *expires > 0 {
		at := time.Now().Add(*expires)
		in.ExpiresAt = &at
	}
	if *custody != "" {
		in.Wallet = &api.WalletInput{Custody: api.WalletCustody(*custody)}
		if *address != "" {
			in.Wallet.Address = address
		}
	}
	a, err := c.CreateAgent(ctx, in)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "agent   %s\nwallet  %s\nkey     %s\n(the key is not shown again; rotate it to get a new one)\n", a.Id, a.WalletAddress, a.Key)
	return nil
}

func fund(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) != 2 {
		return errors.New(usage)
	}
	micros, err := money.Parse(args[1])
	if err != nil {
		return fmt.Errorf("amount: %w", err)
	}
	if err := mint(ctx, getenv, args[0], micros); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "minted %s to %s\n", money.Format(micros), args[0])
	return nil
}

// mint creates test USDC at to on the local chain, which ALLOWANCE_CHAIN_RPC_URL and ALLOWANCE_TOKEN_ADDRESS may move.
func mint(ctx context.Context, getenv func(string) string, to string, micros int64) error {
	rpc, token := getenv("ALLOWANCE_CHAIN_RPC_URL"), getenv("ALLOWANCE_TOKEN_ADDRESS")
	if rpc == "" {
		rpc = devchain.LocalRPCURL
	}
	if token == "" {
		token = devchain.LocalMockUSDC
	}
	return devchain.Mint(ctx, rpc, token, to, micros)
}

// quickstart makes a new owner and a funded test agent on the local stack and prints how to connect to it. Nothing is
// printed unless every step worked, so a failed run never shows a key. The owner's password is shown so the pages can
// be opened; it protects a local test stack only.
func quickstart(ctx context.Context, gateway string, getenv func(string) string, out io.Writer) error {
	public := strings.TrimRight(getenv("ALLOWANCE_PUBLIC_URL"), "/")
	if public == "" {
		public = gateway
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	email, password := "quickstart-"+hex.EncodeToString(suffix)+"@example.com", rand.Text()[:24]
	c := ownerclient.New(gateway)
	if err := c.SignUp(ctx, email, password); err != nil {
		return err
	}
	if err := c.Login(ctx, email, password); err != nil {
		return err
	}
	sellers := []string{"seller"}
	a, err := c.CreateAgent(ctx, api.AgentCreate{Name: "quickstart", Rules: api.RulesInput{PerPurchase: "1.50", Daily: "10.00", AllowedSellers: &sellers}})
	if err != nil {
		return err
	}
	if err := mint(ctx, getenv, a.WalletAddress, 5_000_000); err != nil {
		return fmt.Errorf("the owner and the agent were created but not funded; run the quickstart again, which makes a new pair and is safe to repeat: %w", err)
	}
	_, _ = fmt.Fprintf(out, `Allowance is running with test money.

Owner pages: %[1]s/login
  email:     %[2]s
  password:  %[3]s

Agent key (shown once): %[4]s

Connect Claude Code:
  %[5]s

Then ask it:
  Use the allowance pay_x402 tool to buy http://seller:8080/nft/1, then tell me what you paid.

Stop and delete everything: docker compose down -v
`, public, email, password, a.Key, agents.ConnectCommand(public+"/mcp", a.Key))
	return nil
}
