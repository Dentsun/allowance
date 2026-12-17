// Command resetdemo clears the hosted demo each night (ADR 0060). It sweeps every agent wallet's USDC to the faucet
// pool, then drops and recreates the schema and migrates it. It never deletes or truncates a row, so the activity log's
// insert-only trigger (ADR 0041) stays as it is and comes back with the rebuilt table.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/db/migrations"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/wallet"
)

const (
	// sweepDeadline bounds the wait for the sweep's transfers: a withdrawal's window (ADR 0045).
	sweepDeadline  = 5 * time.Minute
	sweepPollEvery = 2 * time.Second
	gatewayTimeout = 5 * time.Second
	migrateTimeout = 30 * time.Second
)

// options are what a test replaces; the zero value is the real job.
type options struct {
	dial      pgconn.DialFunc // nil: pgx's own
	relayer   wallet.Relayer  // nil: the relayer the configuration names
	deadline  time.Duration   // zero: sweepDeadline
	pollEvery time.Duration   // zero: sweepPollEvery
}

// summary is the job's one result line: counts and micros only, never an address or a key.
type summary struct {
	Swept, WrittenOff           int
	SweptMicro, WrittenOffMicro int64
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	s, err := run(ctx, options{})
	stop()
	if err != nil {
		slog.Error("reset stopped", "error", err)
		os.Exit(1)
	}
	slog.Info("reset done", "agents_swept", s.Swept, "swept_micro", s.SweptMicro, "agents_written_off", s.WrittenOff, "written_off_micro", s.WrittenOffMicro)
}

// run refuses before it opens any connection unless the confirmation names the target database and the gateway is
// down, then sweeps and rebuilds.
func run(ctx context.Context, o options) (summary, error) {
	pgCfg, err := confirmedDatabase(os.Getenv("ALLOWANCE_DATABASE_URL"), os.Getenv("ALLOWANCE_RESET_CONFIRM"))
	if err != nil {
		return summary{}, err
	}
	if err := refuseWhileGatewayAnswers(ctx, os.Getenv("ALLOWANCE_GATEWAY_URL")); err != nil {
		return summary{}, err
	}
	cfg, err := config.Load()
	if err != nil {
		return summary{}, err
	}
	if o.dial != nil {
		pgCfg.ConnConfig.DialFunc = o.dial
	}
	if o.deadline == 0 {
		o.deadline = sweepDeadline
	}
	if o.pollEvery == 0 {
		o.pollEvery = sweepPollEvery
	}
	// The confirmed config itself is used, never the URL parsed again, so the database rebuilt is the one confirmed.
	pool, err := pgxpool.NewWithConfig(ctx, pgCfg)
	if err != nil {
		return summary{}, errors.New("resetdemo: open the database pool")
	}
	defer pool.Close()
	// Its error repeats the URL, which may hold a provider key.
	rpcClient, err := rpc.DialContext(ctx, cfg.ChainRPCURL)
	if err != nil {
		return summary{}, errors.New("resetdemo: dial the chain RPC: ALLOWANCE_CHAIN_RPC_URL is not usable")
	}
	eth := ethclient.NewClient(rpcClient)
	defer eth.Close()
	wallets, err := wallet.NewKeystore(cfg.MasterKey, "wallet keys")
	if err != nil {
		return summary{}, err
	}
	q := db.New(pool)
	chain := wallet.NewChain(eth, cfg.ChainID, cfg.TokenAddress, clock.System{}, wallet.NewSoftwareSigner(wallets, q.GetWalletKey))
	sw := sweeper{chain: chain, relayer: o.relayer, pollEvery: o.pollEvery}
	if sw.relayer == nil {
		sw.relayer = wallet.NewRelayer(eth, cfg.ChainID, cfg.TokenAddress, cfg.RelayerKey)
	}
	// Never log the pool key or its address (ADR 0055).
	if cfg.FaucetKey != nil {
		to := crypto.PubkeyToAddress(cfg.FaucetKey.PublicKey)
		sw.to = &to
	}
	s, err := sw.sweep(ctx, q, time.Now().Add(o.deadline).Truncate(time.Second))
	if err != nil {
		return s, err
	}
	return s, rebuild(ctx, pool)
}

// confirmedDatabase parses the database URL without connecting and refuses unless confirm is the name of the database
// it points at. The parser's error can repeat the URL, password included, so it is dropped.
func confirmedDatabase(rawURL, confirm string) (*pgxpool.Config, error) {
	if rawURL == "" {
		return nil, errors.New("resetdemo: ALLOWANCE_DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		return nil, errors.New("resetdemo: ALLOWANCE_DATABASE_URL is not a valid PostgreSQL URL")
	}
	if name := cfg.ConnConfig.Database; confirm == "" || confirm != name {
		return nil, fmt.Errorf("resetdemo: refusing to rebuild database %q: ALLOWANCE_RESET_CONFIRM must be its name", name)
	}
	return cfg, nil
}

// refuseWhileGatewayAnswers stops the reset while anything answers the gateway's /readyz, so a rebuild never pulls the
// tables from under a live server. Any reply counts, a 503 too (up, its database not ready); only a failed connection
// or no reply within the timeout means the gateway is down.
func refuseWhileGatewayAnswers(ctx context.Context, base string) error {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("resetdemo: ALLOWANCE_GATEWAY_URL must be the gateway's http URL; the reset checks that it is stopped")
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/readyz", nil) //nolint:gosec // G704: the operator's own gateway address
	if err != nil {
		return errors.New("resetdemo: ALLOWANCE_GATEWAY_URL is not a usable URL")
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: the same address
	if err != nil {
		return nil
	}
	_ = resp.Body.Close()
	return fmt.Errorf("resetdemo: refusing: the gateway answers /readyz (%d); scale it to zero first", resp.StatusCode)
}

// sweeper moves each agent wallet's whole balance to the faucet pool with the wallet's own EIP-3009 signature and the
// withdrawal relayer (ADR 0045). It writes no withdrawal row: the rebuild drops them, so only the token's answer counts.
type sweeper struct {
	chain     *wallet.Chain
	relayer   wallet.Relayer
	to        *common.Address // nil when no pool key is set
	pollEvery time.Duration
}

type transfer struct {
	from   string
	nonce  [32]byte
	amount int64
}

// sweep signs and relays every positive balance, then reads the token until each transfer has landed or the deadline,
// the transfers' validBefore, has passed. One still unspent then can never land and is written off. With no pool key
// or no relayer nothing can move, and every balance is written off. A wallet that cannot be read or signed for stops
// the reset before the rebuild, which would lose its key, and tomorrow's run tries again.
func (sw sweeper) sweep(ctx context.Context, q *db.Queries, deadline time.Time) (summary, error) {
	var s summary
	agents, err := q.ListAgentWallets(ctx)
	if err != nil {
		return s, err
	}
	var pending []transfer
	for _, a := range agents {
		balance, err := sw.chain.Balance(ctx, a.WalletAddress)
		if err != nil {
			return s, fmt.Errorf("resetdemo: read a wallet balance: %w", err)
		}
		if balance <= 0 {
			continue
		}
		if sw.to == nil || sw.relayer == nil {
			s.WrittenOff++
			s.WrittenOffMicro += balance
			continue
		}
		auth := wallet.Authorization{
			From: common.HexToAddress(a.WalletAddress), To: *sw.to, Value: balance, Nonce: wallet.Nonce(uuid.New()),
			ValidBefore: uint64(deadline.Unix()), //nolint:gosec // a time after 1970
		}
		sig, err := sw.chain.SignAuthorization(ctx, wallet.KeyRef(a.WalletKeyRef), auth)
		if err != nil {
			return s, fmt.Errorf("resetdemo: sign a sweep: %w", err)
		}
		// A relay that fails may still have landed (a lost reply), so the token is read for it like the others.
		if _, err := sw.relayer.Relay(ctx, auth, sig); err != nil {
			slog.WarnContext(ctx, "reset: a sweep's relay failed; the token decides", "error", err)
		}
		pending = append(pending, transfer{from: a.WalletAddress, nonce: auth.Nonce, amount: balance})
	}
	for len(pending) > 0 {
		final := !time.Now().Before(deadline)
		pending = sw.settle(ctx, &s, pending)
		if final || len(pending) == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(min(sw.pollEvery, time.Until(deadline))):
		}
	}
	for _, p := range pending {
		s.WrittenOff++
		s.WrittenOffMicro += p.amount
	}
	return s, nil
}

// settle counts the transfers the token has spent and returns the rest. One that cannot be read waits for the next pass.
func (sw sweeper) settle(ctx context.Context, s *summary, pending []transfer) []transfer {
	var open []transfer
	for _, p := range pending {
		used, err := sw.chain.AuthorizationUsed(ctx, p.from, p.nonce)
		if err != nil {
			slog.WarnContext(ctx, "reset: could not read a sweep's state", "error", err)
		}
		if !used {
			open = append(open, p)
			continue
		}
		s.Swept++
		s.SweptMicro += p.amount
	}
	return open
}

// rebuild drops the schema with every table and recreates it from the embedded migrations, the gateway's own. The
// activity log refuses DELETE and TRUNCATE (ADR 0041), so the reset never issues either; its trigger is rebuilt with it.
func rebuild(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, "drop schema public cascade; create schema public"); err != nil {
		return fmt.Errorf("resetdemo: drop and recreate the schema: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()
	return migrations.Up(ctx, pool)
}
