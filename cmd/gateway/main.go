// Command gateway is the Allowance spending gateway.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"

	"github.com/Dentsun/allowance/db/migrations"
	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/mcp"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/ratelimit"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/telemetry"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
	"github.com/Dentsun/allowance/internal/web"
)

// linkSyncInterval is how often the links of agents whose issuer lags behind are brought up to date.
const linkSyncInterval = 30 * time.Second

// webhookSendInterval is how often events due for delivery are sent to the owners' webhooks.
const webhookSendInterval = 5 * time.Second

// issuerKind is one card issuer adapter the gateway has. Label is the name pages show and Test says the issuer is a
// test service, not one that moves real money.
type issuerKind struct {
	New   func(clock.Clock) issuer.Issuer
	Label string
	Test  bool
}

// issuerKinds is the table of adapters, keyed by the name in ALLOWANCE_ISSUER_<NAME>_URL. The gateway's start-up code
// names an adapter only here.
var issuerKinds = map[string]issuerKind{
	drizzle.Name: {New: func(c clock.Clock) issuer.Issuer { return drizzle.New(c) }, Label: "Drizzle", Test: true},
}

// offeredIssuer returns the issuer the configuration turns on, or "" when there is none. A name with no adapter is an
// error, so a mistyped variable stops the gateway instead of silently leaving cards off.
func offeredIssuer(cfg config.Config, kinds map[string]issuerKind) (string, issuerKind, error) {
	for name := range cfg.Issuers {
		kind, ok := kinds[name]
		if !ok {
			return "", issuerKind{}, fmt.Errorf("config: the issuer %q has no adapter in this gateway", name)
		}
		return name, kind, nil
	}
	return "", issuerKind{}, nil
}

// checkCardMoney holds the offered issuer to ALLOWANCE_REAL_MONEY (ADR 0087): one that moves real money needs "card"
// named, and "card" named with no such issuer is a mistake.
func checkCardMoney(cfg config.Config, name string, kind issuerKind) error {
	live := name != "" && !kind.Test
	switch {
	case live && !cfg.RealMoney["card"]:
		return fmt.Errorf("config: the issuer %q moves real money; set ALLOWANCE_REAL_MONEY=card to allow it", name)
	case !live && cfg.RealMoney["card"]:
		return errors.New("config: ALLOWANCE_REAL_MONEY names card but no issuer that moves real money is configured; remove card")
	}
	return nil
}

// chainChecker is the part of a wallet.Chain that checks the node's chain ID.
type chainChecker interface {
	CheckChainID(context.Context) error
}

// checkNodeChain asks the node once, bounded at five seconds, which chain it is on. A node on another chain than
// ALLOWANCE_CHAIN_ID stops the gateway; one that cannot be reached only warns, so a brief RPC outage does not stop it.
func checkNodeChain(ctx context.Context, c chainChecker) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := c.CheckChainID(ctx)
	switch {
	case errors.Is(err, wallet.ErrWrongChain):
		return fmt.Errorf("the chain RPC does not match ALLOWANCE_CHAIN_ID: %w", err)
	case err != nil:
		slog.Warn("the chain RPC could not be reached at start-up; the chain ID is checked again at the first payment", "error", err)
	}
	return nil
}

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	// Before any configuration, so an image answers it with no environment (the arm64 image check runs it).
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("gateway", version, runtime.GOOS+"/"+runtime.GOARCH)
		return
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	offeredName, kind, err := offeredIssuer(cfg, issuerKinds)
	if err != nil {
		return err
	}
	if err := checkCardMoney(cfg, offeredName, kind); err != nil {
		return err
	}
	tokens, err := owners.NewTokens(cfg.JWTKey, clock.System{})
	if err != nil {
		return err
	}
	replies, err := wallet.NewKeystore(cfg.MasterKey, "idempotency replies")
	if err != nil {
		return err
	}
	wallets, err := wallet.NewKeystore(cfg.MasterKey, "wallet keys")
	if err != nil {
		return err
	}
	signedPayments, err := wallet.NewKeystore(cfg.MasterKey, "signed payments")
	if err != nil {
		return err
	}
	issuerSecrets, err := wallet.NewKeystore(cfg.MasterKey, "issuer secrets")
	if err != nil {
		return err
	}
	issuerCards, err := wallet.NewKeystore(cfg.MasterKey, "issuer cards")
	if err != nil {
		return err
	}
	// Hosted, webhooks are off (ADR 0091): no keystore, so the routes answer 503 and no job runs.
	var webhookSecrets wallet.Keystore
	if !cfg.Hosted {
		if webhookSecrets, err = wallet.NewKeystore(cfg.MasterKey, "webhook secrets"); err != nil {
			return err
		}
	}
	owners.WarmUp()
	// Before any outbound client is built: they read the tracer provider and propagator as they are made (ADR 0043).
	shutdownTraces, err := telemetry.Setup(context.Background(), "allowance-gateway")
	if err != nil {
		return fmt.Errorf("set up tracing: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdownTraces(ctx)
	}()
	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	defer pool.Close()
	// The pool connects lazily, so this is the first call that needs the database: the gateway exits if it
	// cannot reach or migrate it, and `make up` then fails.
	migrateCtx, cancelMigrate := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelMigrate()
	if err := migrations.Up(migrateCtx, pool); err != nil {
		return err
	}

	// The dial does not connect, so a wrong URL shows up at the first payment. Its error repeats the URL, which may
	// hold a provider key, so it is replaced.
	rpcClient, err := rpc.DialOptions(context.Background(), cfg.ChainRPCURL, rpc.WithHTTPClient(&http.Client{Transport: telemetry.RPCTransport(http.DefaultTransport)}))
	if err != nil {
		return errors.New("dial the chain RPC: ALLOWANCE_CHAIN_RPC_URL is not usable")
	}
	eth := ethclient.NewClient(rpcClient)
	defer eth.Close()
	// Only a configured provider gets an entry: assigning a nil *cdp.Client to custody would make a non-nil interface.
	providers := map[string]wallet.Signer{}
	var custody api.ProviderCustody
	if cfg.CustodyCDP != nil {
		client := cdp.New(cdp.Settings{KeyID: cfg.CustodyCDP.KeyID, Key: cfg.CustodyCDP.Key, WalletKey: cfg.CustodyCDP.WalletKey, URL: cfg.CustodyCDP.URL}, clock.System{})
		providers[cdp.Name] = client
		custody = client
		slog.Info("custody provider on", "provider", cdp.Name)
	}
	// cdp:<address> goes to the CDP adapter, an owner-held wallet's empty reference is refused, and any other reference
	// is a sealed gateway key (ADRs 0099 and 0102).
	signer := wallet.NewRoutingSigner(wallet.NewSoftwareSigner(wallets, func(ctx context.Context, ref string) ([]byte, error) {
		return db.New(pool).GetWalletKey(ctx, ref)
	}), providers)
	chain := wallet.NewChain(eth, cfg.ChainID, cfg.TokenAddress, clock.System{}, signer)
	// Before the mode line: "test money only" is false when the node is on a chain that holds real money.
	if err := checkNodeChain(context.Background(), chain); err != nil {
		return err
	}
	methods := cfg.RealMoneyMethods()
	if len(methods) > 0 {
		slog.Warn("real money on", "methods", methods)
	} else {
		slog.Info("test money only")
	}

	// With no ALLOWANCE_ISSUER_<NAME>_URL no issuer is offered: linking and the agent issuer routes answer 404, no check
	// runs, no agent pays by card and there is no pay_checkout tool. A connection saved earlier stays readable, and removable
	// when no agent holds a card through it; to disconnect agents, turn the issuer back on first.
	issuers := map[string]api.IssuerTarget{}
	verifiers := map[string]issuer.Verifier{}
	cardIssuers := map[string]issuer.Issuer{}
	if offeredName != "" {
		client := kind.New(clock.System{})
		issuers[offeredName] = api.IssuerTarget{Verifier: client, BaseURL: cfg.Issuers[offeredName]}
		verifiers[offeredName] = client
		cardIssuers[offeredName] = client
	}
	knownIssuers := map[string]bool{}
	for name := range issuerKinds {
		knownIssuers[name] = true
	}
	// A link intent commits on a pool of its own while its request holds a connection of the main pool, so a burst of
	// connects cannot starve it (ADR 0070).
	intentsCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("parse the database URL: %w", err)
	}
	intentsCfg.MaxConns = 2
	intents, err := pgxpool.NewWithConfig(context.Background(), intentsCfg)
	if err != nil {
		return fmt.Errorf("open the link intents pool: %w", err)
	}
	defer intents.Close()
	agentLinks := links.New(pool, intents, clock.System{}, cardIssuers, issuerSecrets, issuerCards)
	// Never log the key or its address: the mode is enough to tell which relayer runs.
	relayer := wallet.NewRelayer(eth, cfg.ChainID, cfg.TokenAddress, cfg.RelayerKey)
	if relayer == nil {
		slog.Info("withdrawals off: no relayer key and the chain is not Anvil")
	} else {
		slog.Info("withdrawals on", "relayer_mode", relayer.Mode())
	}
	settings := purchases.Settings{ChainID: cfg.ChainID, Token: cfg.TokenAddress, HTTPHosts: cfg.SellerHTTPHosts, Local: cfg.Env == "local", PrivateHosts: cfg.SellerPrivateHosts, PaymentProviders: cfg.PaymentProviders, Cards: agentLinks, Relayer: relayer, ConfirmWait: cfg.ConfirmWait}
	// Never log the pool key or its address (ADR 0055). Off, the reconciler fails any grant left pending with pool_empty.
	var faucet *api.Faucet
	if cfg.FaucetOn() {
		if relayer == nil {
			return errors.New("the faucet sends through the withdrawal relayer: set ALLOWANCE_RELAYER_KEY, or unset ALLOWANCE_FAUCET_KEY")
		}
		settings.Faucet = wallet.NewChain(eth, cfg.ChainID, cfg.TokenAddress, clock.System{}, wallet.NewKeySigner(cfg.FaucetKey))
		settings.FaucetPool = crypto.PubkeyToAddress(cfg.FaucetKey.PublicKey)
		faucet = &api.Faucet{GrantMicro: cfg.FaucetGrantMicro, PerDay: cfg.FaucetPerDay}
		slog.Info("faucet on", "grant_micro", cfg.FaucetGrantMicro, "per_day", cfg.FaucetPerDay)
	} else {
		slog.Info("faucet off")
	}
	fpKey := api.DeriveFingerprintKey(cfg.JWTKey)
	pay := purchases.NewService(pool, clock.System{}, budget.NewService(pool, clock.System{}, chain), chain, signedPayments, fpKey, settings)

	balances := budget.NewReader(pool, chain, agentLinks)
	taskSvc := tasks.New(clock.System{}, tasks.Limits{Steps: cfg.TaskMaxSteps, Duration: cfg.TaskMaxDuration, CostMicro: cfg.TaskMaxCostMicro})

	// Before the router, so the activity streams end on shutdown instead of holding srv.Shutdown to its deadline.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The background jobs write to the pool, so they must have stopped before the deferred pool.Close runs. A confirmed
	// purchase's payment is one of them, and none starts once shutdown has begun (ADR 0090).
	jobsCtx, stopJobs := context.WithCancel(ctx)
	jobs := &jobTracker{}
	// One agent limiter serves /mcp and the runner routes, so an agent has one allowance across both.
	agentLimit := ratelimit.New(rate.Limit(cfg.AgentRPS), cfg.AgentBurst, clock.System{})
	signupLimit := ratelimit.New(rate.Every(time.Hour/time.Duration(cfg.SignupPerHour)), cfg.SignupPerHour, clock.System{})
	loginEvery := rate.Every(time.Hour / time.Duration(cfg.LoginPerHour))
	loginAddressLimit := ratelimit.New(loginEvery, cfg.LoginPerHour, clock.System{})
	loginEmailLimit := ratelimit.New(loginEvery, cfg.LoginPerHour, clock.System{})
	router := api.NewRouter(api.Deps{Ready: pool, Pool: pool, Tokens: tokens, FingerprintKey: fpKey, Replies: replies, Wallets: wallets,
		Issuers: issuers, KnownIssuers: knownIssuers, IssuerSecrets: issuerSecrets, Links: agentLinks, Tasks: taskSvc, Balances: balances, Done: ctx.Done(), Withdrawals: pay, Faucet: faucet,
		Webhooks: webhookSecrets, WebhooksHTTP: cfg.Env == "local", RealMoney: len(methods) > 0, Custody: custody,
		ResumePayment: func(id uuid.UUID) bool {
			return jobsCtx.Err() == nil && jobs.Go(func() {
				if err := pay.Resume(jobsCtx, id); err != nil {
					slog.Error("resume confirmed payment", "purchase_id", id, "error", err)
				}
			})
		},
		SignupLimit: signupLimit, AgentLimit: agentLimit, TrustedProxies: cfg.TrustedProxies,
		LoginAddressLimit: loginAddressLimit, LoginEmailLimit: loginEmailLimit,
		MCP: mcp.NewHandler(mcp.Deps{Pool: pool, Pay: pay, Reader: balances, Tasks: taskSvc, Limit: agentLimit, Cards: offeredName != ""})})
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.HTTPHost, strconv.Itoa(cfg.HTTPPort)),
		Handler:           web.New(web.Deps{API: router, Tokens: tokens, Hosted: cfg.Hosted, BaseURL: cfg.BaseURL(), ShopURL: cfg.ShopURL, Issuer: offeredName, IssuerLabel: kind.Label, RealMoney: methods, ProviderCustody: cfg.CustodyCDP != nil}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	jobs.Go(func() { purchases.NewReconciler(pay).Run(jobsCtx) })
	jobs.Go(func() { purchases.NewReconciler(pay).RunRefunds(jobsCtx, cfg.RefundCheckInterval) })
	jobs.Go(func() { api.RunIdempotencySweep(jobsCtx, pool, clock.System{}, time.Hour) })
	jobs.Go(func() { tasks.RunSweep(jobsCtx, pool, taskSvc, time.Minute) })
	jobs.Go(func() {
		connections.NewChecker(pool, issuerSecrets, verifiers, clock.System{}, cfg.IssuerCheckInterval).Run(jobsCtx)
	})
	jobs.Go(func() { agentLinks.Run(jobsCtx, linkSyncInterval) })
	jobs.Go(func() { agentLinks.RunRecovery(jobsCtx, time.Minute) })
	if webhookSecrets != nil {
		sender := events.NewDeliverer(pool, clock.System{}, webhookSecrets, events.NewClient(cfg.Env == "local"), cfg.Env == "local")
		jobs.Go(func() { sender.Run(jobsCtx, webhookSendInterval) })
	}
	defer func() {
		stopJobs()
		jobs.Wait()
	}()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("gateway listening", "addr", srv.Addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("gateway shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// jobTracker runs the gateway's background jobs and waits for them. Once Wait has begun it starts no new job, so no job
// can join the wait group after the wait has started.
type jobTracker struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

// Go runs fn in the background and reports false, running nothing, once Wait has begun.
func (t *jobTracker) Go(fn func()) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.wg.Go(fn)
	return true
}

// Wait refuses new jobs and returns when the running ones have ended.
func (t *jobTracker) Wait() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.wg.Wait()
}
