package api

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/ratelimit"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/wallet"
)

const maxBodyBytes = 1 << 20

// Deps is what the router needs. Pool, Tokens, Replies and Wallets may be nil in tests that never reach them;
// a nil Clock means the system clock.
type Deps struct {
	Ready          Pinger
	Pool           *pgxpool.Pool
	Tokens         *owners.Tokens
	FingerprintKey []byte
	// Replies seals stored idempotency replies, which can hold a key shown once. Wallets seals wallet private keys.
	Replies wallet.Keystore
	Wallets wallet.Keystore
	Clock   clock.Clock
	// Issuers maps the offered issuer's name to its client and base URL; it is empty when none is offered.
	// KnownIssuers holds every adapter name the gateway has, offered or not: a name not in it answers 404 on every
	// issuer route. IssuerSecrets seals the client secrets of issuer connections.
	Issuers       map[string]IssuerTarget
	KnownIssuers  map[string]bool
	IssuerSecrets wallet.Keystore
	// Links connects agents to the issuers it offers. Nil leaves the agent issuer routes answering 404.
	Links *links.Service
	// MCP serves the agent tools at /mcp with its own agent-key auth, outside the owner API. Nil leaves the path unrouted.
	MCP http.Handler
	// Tasks runs the task routes and mounts the runner routes. Nil leaves /runner unrouted.
	Tasks *tasks.Service
	// Balances is the shared wallet and card read behind GET /v1/agents/{id}/balances. Nil leaves the route answering 404.
	Balances *budget.Reader
	// ActivityPoll is how often an activity stream reads new rows; 0 means once a second (ADR 0041).
	ActivityPoll time.Duration
	// Done ends every open activity stream when it closes, so a shutdown does not wait on them. Nil means never.
	Done <-chan struct{}
	// Withdrawals is the purchases service: it runs owner withdrawals from agent wallets, and serves an owner-held
	// wallet's payment read and signed confirm (ADR 0100). Nil makes a withdrawal answer 503 withdrawals_off and those
	// two answer 503 chain_unavailable.
	Withdrawals *purchases.Service
	// SignupLimit limits sign-ups per client address, the address read through TrustedProxies. AgentLimit limits each
	// agent on the runner routes; the gateway gives /mcp the same one. Nil means no limit (ADR 0056).
	SignupLimit *ratelimit.Limiter
	AgentLimit  *ratelimit.Limiter
	// LoginAddressLimit limits log-ins per client address and LoginEmailLimit per normalized email, each in its own
	// map so one cannot crowd out the other. Nil means no limit (ADR 0063).
	LoginAddressLimit *ratelimit.Limiter
	LoginEmailLimit   *ratelimit.Limiter
	TrustedProxies    []netip.Prefix
	// Webhooks seals webhook secrets (ADR 0091). Nil turns webhooks off: the webhook routes answer 503 webhooks_off. WebhooksHTTP
	// allows an http webhook URL, for a local environment.
	Webhooks     wallet.Keystore
	WebhooksHTTP bool
	// Faucet grants each new agent testnet USDC (ADR 0055). Nil means the faucet is off.
	Faucet *Faucet
	// ResumePayment starts the payment of a purchase its owner has just confirmed, in the background, and reports false when
	// it started none because the gateway is shutting down (ADR 0090).
	ResumePayment func(purchase uuid.UUID) bool
	// RealMoney says the gateway moves real money: a new agent then asks its owner to confirm every purchase unless told otherwise (ADR 0087).
	RealMoney bool
	// Custody is the custody provider that makes each provider-held agent's account (ADR 0102). Nil: provider custody is
	// not offered, ADR 0099.
	Custody ProviderCustody
}

// ProviderCustody makes a provider-held agent's wallet at the custody provider (ADR 0102).
type ProviderCustody interface {
	// CreateAccount makes the agent's account, named by its ID, and returns its address and the wallet key reference
	// <provider>:<account>. A second call for the same agent returns the same account. Every failure wraps
	// wallet.ErrProviderUnavailable.
	CreateAccount(ctx context.Context, agentID uuid.UUID) (address, ref string, err error)
}

// NewRouter returns the gateway's routes: /healthz and /readyz, /mcp when given, and the /v1 API behind its middlewares.
func NewRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, reasonNotFound) })
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, reasonMethodNotAllowed)
	})
	r.Get("/healthz", healthz)
	r.Get("/readyz", readyz(d.Ready))

	if d.Clock == nil {
		d.Clock = clock.System{}
	}
	if d.MCP != nil {
		r.With(noStore, limitBody).Handle("/mcp", d.MCP)
	}
	if d.ActivityPoll == 0 {
		d.ActivityPoll = time.Second
	}
	srv := &server{pool: d.Pool, tokens: d.Tokens, wallets: d.Wallets, clock: d.Clock, issuers: d.Issuers, issuerSecrets: d.IssuerSecrets, links: d.Links,
		tasks: d.Tasks, balances: d.Balances, activityPoll: d.ActivityPoll, done: d.Done, withdrawals: d.Withdrawals, faucet: d.Faucet,
		webhooks: d.Webhooks, webhooksHTTP: d.WebhooksHTTP, loginEmailLimit: d.LoginEmailLimit, resumePayment: d.ResumePayment, realMoney: d.RealMoney,
		custody: d.Custody}
	// The runner routes take an agent key, not an owner token, so they sit outside /v1 and its guard, as /mcp does.
	if d.Tasks != nil {
		r.Group(func(runner chi.Router) {
			runner.Use(noStore, limitBody, runnerAuth(d.Pool), limitAgent(d.AgentLimit), idempotency(d.Pool, d.FingerprintKey, d.Replies))
			runner.Post("/runner/tasks/claim", srv.claimTask)
			runner.Post("/runner/tasks/{task}/steps", srv.reportStep)
			runner.Get("/runner/purchases/{id}", srv.readPurchase)
		})
	}
	// A group, not ChiServerOptions.Middlewares: the generated wrapper binds parameters before those run,
	// so a missing header would answer 400 where an unauthenticated caller must get 401.
	r.Group(func(v1 chi.Router) {
		v1.Use(noStore, limitBody,
			limitAddress(http.MethodPost+" /v1/owners", reasonTooManySignups, d.SignupLimit, d.TrustedProxies),
			limitAddress(http.MethodPost+" /v1/sessions", reasonTooManyLogins, d.LoginAddressLimit, d.TrustedProxies),
			guard(d.Tokens), scope(d.Pool, d.KnownIssuers), idempotency(d.Pool, d.FingerprintKey, d.Replies))
		HandlerWithOptions(srv, ChiServerOptions{
			BaseRouter: v1,
			ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, _ error) {
				writeError(w, http.StatusBadRequest, reasonInvalidRequest)
			},
		})
	})
	return r
}

// noStore keeps proxies from caching /v1 replies, some of which carry a live agent key.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}
