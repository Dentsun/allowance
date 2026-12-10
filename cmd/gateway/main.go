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
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"

	"github.com/Dentsun/allowance/db/migrations"
	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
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
	"github.com/Dentsun/allowance/internal/web"
)

// linkSyncInterval is how often the links of agents whose issuer lags behind are brought up to date.
const linkSyncInterval = 30 * time.Second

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
	signer := wallet.NewSoftwareSigner(wallets, func(ctx context.Context, ref string) ([]byte, error) {
		return db.New(pool).GetWalletKey(ctx, ref)
	})
	chain := wallet.NewChain(eth, cfg.ChainID, cfg.TokenAddress, clock.System{}, signer)

	// Without ALLOWANCE_ISSUER_DRIZZLE_URL no issuer is offered: linking and the agent issuer routes answer 404, no check
	// runs and no agent has a card to pay with. A connection saved earlier stays readable and removable.
	var issuers map[string]api.IssuerTarget
	verifiers := map[string]issuer.Verifier{}
	cardIssuers := map[string]issuer.Issuer{}
	if cfg.IssuerDrizzleURL != "" {
		client := drizzle.New(clock.System{})
		issuers = map[string]api.IssuerTarget{issuer.Drizzle: {Verifier: client, BaseURL: cfg.IssuerDrizzleURL}}
		verifiers[issuer.Drizzle] = client
		cardIssuers[issuer.Drizzle] = client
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
	settings := purchases.Settings{ChainID: cfg.ChainID, Token: cfg.TokenAddress, HTTPHosts: cfg.SellerHTTPHosts, PaymentProviders: cfg.PaymentProviders, Cards: agentLinks, Relayer: relayer}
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
	// One agent limiter serves /mcp and the runner routes, so an agent has one allowance across both.
	agentLimit := ratelimit.New(rate.Limit(cfg.AgentRPS), cfg.AgentBurst, clock.System{})
	signupLimit := ratelimit.New(rate.Every(time.Hour/time.Duration(cfg.SignupPerHour)), cfg.SignupPerHour, clock.System{})
	loginEvery := rate.Every(time.Hour / time.Duration(cfg.LoginPerHour))
	loginAddressLimit := ratelimit.New(loginEvery, cfg.LoginPerHour, clock.System{})
	loginEmailLimit := ratelimit.New(loginEvery, cfg.LoginPerHour, clock.System{})
	router := api.NewRouter(api.Deps{Ready: pool, Pool: pool, Tokens: tokens, FingerprintKey: fpKey, Replies: replies, Wallets: wallets,
		Issuers: issuers, IssuerSecrets: issuerSecrets, Links: agentLinks, Tasks: taskSvc, Balances: balances, Done: ctx.Done(), Withdrawals: pay, Faucet: faucet,
		SignupLimit: signupLimit, AgentLimit: agentLimit, TrustedProxies: cfg.TrustedProxies,
		LoginAddressLimit: loginAddressLimit, LoginEmailLimit: loginEmailLimit,
		MCP: mcp.NewHandler(mcp.Deps{Pool: pool, Pay: pay, Reader: balances, Tasks: taskSvc, Limit: agentLimit})})
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.HTTPHost, strconv.Itoa(cfg.HTTPPort)),
		Handler:           web.New(web.Deps{API: router, Tokens: tokens, Hosted: cfg.Hosted, BaseURL: cfg.BaseURL(), ShopURL: cfg.ShopURL}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// The background jobs write to the pool, so they must have stopped before the deferred pool.Close runs.
	jobsCtx, stopJobs := context.WithCancel(ctx)
	var jobs sync.WaitGroup
	jobs.Go(func() { purchases.NewReconciler(pay).Run(jobsCtx) })
	jobs.Go(func() { purchases.NewReconciler(pay).RunRefunds(jobsCtx, cfg.RefundCheckInterval) })
	jobs.Go(func() { api.RunIdempotencySweep(jobsCtx, pool, clock.System{}, time.Hour) })
	jobs.Go(func() { tasks.RunSweep(jobsCtx, pool, taskSvc, time.Minute) })
	jobs.Go(func() {
		connections.NewChecker(pool, issuerSecrets, verifiers, clock.System{}, cfg.IssuerCheckInterval).Run(jobsCtx)
	})
	jobs.Go(func() { agentLinks.Run(jobsCtx, linkSyncInterval) })
	jobs.Go(func() { agentLinks.RunRecovery(jobsCtx, time.Minute) })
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
