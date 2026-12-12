//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/ratelimit"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/wallet"
)

const fakePassword = "correct horse battery" //nolint:gosec // test value

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	h    http.Handler
	clk  *clock.Fake
	// issuer is the fake the "drizzle" issuer talks to; verifier counts and can fail the checks the API makes.
	issuer   *fake.Fake
	verifier *countingVerifier
	// spy wraps the fake for the agent calls and links is the service that uses it.
	spy   *spyIssuer
	links *links.Service
	// tasks is the service the router runs tasks with, on the fake clock and the default limits.
	tasks *tasks.Service
	// wallet is the balance every agent wallet reads as; reader is the shared read the balances route uses.
	wallet *fakeWallet
	reader *budget.Reader
	// deps built h; withLimits rebuilds h from it with rate limits on.
	deps api.Deps
}

// fakeWallet is the chain as the balances route sees it: a fixed balance, an error, or a read that hangs until its
// context ends.
type fakeWallet struct {
	mu     sync.Mutex
	micros int64
	err    error
	hang   bool
	calls  int
}

// reads is how many balance reads reached the chain.
func (f *fakeWallet) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeWallet) Balance(ctx context.Context, _ string) (int64, error) {
	f.mu.Lock()
	f.calls++
	micros, err, hang := f.micros, f.err, f.hang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return micros, err
}

func (f *fakeWallet) set(fn func(*fakeWallet)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// spyIssuer counts the calls the gateway makes to the issuer. hangBalance holds the issuer agent IDs whose Balance read
// blocks until its context ends. loseOnboardReply makes the next Onboard reach the issuer
// and then fail with ErrUnavailable, as a timeout after the issuer acted does. failNextSyncRules makes the next
// SyncRules fail before it reaches the issuer. loseMoveReply does the same for the next Allocate or Return. onFreeze runs
// before each Freeze.
type spyIssuer struct {
	issuer.Issuer
	mu                sync.Mutex
	calls             map[string]int
	loseOnboardReply  bool
	failNextSyncRules bool
	loseMoveReply     bool
	onFreeze          func(frozen bool)
	hangBalance       map[string]bool
}

func (s *spyIssuer) Balance(ctx context.Context, c issuer.Connection, id string) (issuer.Balance, error) {
	s.saw("Balance")
	s.mu.Lock()
	hang := s.hangBalance[id]
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return issuer.Balance{}, ctx.Err()
	}
	return s.Issuer.Balance(ctx, c, id)
}

func (s *spyIssuer) saw(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[method]++
}

// n is how many times method was called.
func (s *spyIssuer) n(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

func (s *spyIssuer) Onboard(ctx context.Context, c issuer.Connection, a issuer.AgentSpec) (issuer.IssuerAgent, error) {
	s.saw("Onboard")
	out, err := s.Issuer.Onboard(ctx, c, a)
	s.mu.Lock()
	lose := s.loseOnboardReply
	s.loseOnboardReply = false
	s.mu.Unlock()
	if err == nil && lose {
		return issuer.IssuerAgent{}, issuer.ErrUnavailable
	}
	return out, err
}

func (s *spyIssuer) Allocate(ctx context.Context, c issuer.Connection, id string, micros int64, key string) error {
	s.saw("Allocate")
	return s.loseReply(s.Issuer.Allocate(ctx, c, id, micros, key))
}

func (s *spyIssuer) Return(ctx context.Context, c issuer.Connection, id string, micros int64, key string) error {
	s.saw("Return")
	return s.loseReply(s.Issuer.Return(ctx, c, id, micros, key))
}

// loseReply turns the success of a move into ErrUnavailable once when loseMoveReply is set.
func (s *spyIssuer) loseReply(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.loseMoveReply {
		s.loseMoveReply = false
		return issuer.ErrUnavailable
	}
	return err
}

func (s *spyIssuer) SyncRules(ctx context.Context, c issuer.Connection, id string, r issuer.Rules) error {
	s.saw("SyncRules")
	s.mu.Lock()
	fail := s.failNextSyncRules
	s.failNextSyncRules = false
	s.mu.Unlock()
	if fail {
		return issuer.ErrUnavailable
	}
	return s.Issuer.SyncRules(ctx, c, id, r)
}

func (s *spyIssuer) Freeze(ctx context.Context, c issuer.Connection, id string, frozen bool) error {
	s.saw("Freeze")
	if s.onFreeze != nil {
		s.onFreeze(frozen)
	}
	return s.Issuer.Freeze(ctx, c, id, frozen)
}

func (s *spyIssuer) ReplaceCard(ctx context.Context, c issuer.Connection, id string) (issuer.Card, error) {
	s.saw("ReplaceCard")
	return s.Issuer.ReplaceCard(ctx, c, id)
}

func (s *spyIssuer) Offboard(ctx context.Context, c issuer.Connection, id string) error {
	s.saw("Offboard")
	return s.Issuer.Offboard(ctx, c, id)
}

// countingVerifier counts the outside calls a link makes. failWith, when set, replaces the issuer's answer.
type countingVerifier struct {
	issuer.Verifier
	calls    atomic.Int32
	failWith error
}

func (c *countingVerifier) Verify(ctx context.Context, conn issuer.Connection) (issuer.IssuerAccount, error) {
	c.calls.Add(1)
	if c.failWith != nil {
		return issuer.IssuerAccount{}, c.failWith
	}
	return c.Verifier.Verify(ctx, conn)
}

func newEnv(t *testing.T) *env { return newEnvOn(t, dbtest.New(t)) }

// newLimitedEnv uses a two-connection pool: a handler that takes a second connection inside the
// idempotency transaction then deadlocks and the test fails instead of passing by luck.
func newLimitedEnv(t *testing.T) *env { return newEnvOn(t, dbtest.NewLimited(t, 2)) }

func newEnvOn(t *testing.T, pool *pgxpool.Pool) *env { return newEnvWith(t, pool, true, nil, nil) }

// newEnvWithoutAgentIssuer is an env whose gateway offers no issuer: its adapters are known, none is on offer.
func newEnvWithoutAgentIssuer(t *testing.T) *env {
	return newEnvWith(t, dbtest.New(t), false, nil, nil)
}

// newEnvWith builds an env. A nil clk starts a fake clock at t0; a nil withdrawals leaves withdrawals off. Each opt
// changes the router's Deps before the router is built.
func newEnvWith(t *testing.T, pool *pgxpool.Pool, agentIssuer bool, clk *clock.Fake, withdrawals *purchases.Service, opts ...func(*api.Deps)) *env {
	t.Helper()
	if clk == nil {
		clk = clock.NewFake(t0)
	}
	tokens, err := owners.NewTokens(testKey, clk)
	if err != nil {
		t.Fatal(err)
	}
	replies, err := wallet.NewKeystore(testKey, "idempotency replies")
	if err != nil {
		t.Fatal(err)
	}
	wallets := newWalletKeystore(t)
	f := fake.New(clk)
	v := &countingVerifier{Verifier: f}
	spy := &spyIssuer{Issuer: f, calls: map[string]int{}}
	cards, err := wallet.NewKeystore(testKey, "issuer cards")
	if err != nil {
		t.Fatal(err)
	}
	issuerSecrets := newIssuerKeystore(t)
	offered := map[string]issuer.Issuer{}
	targets := map[string]api.IssuerTarget{}
	if agentIssuer {
		offered[drizzle.Name] = spy
		targets[drizzle.Name] = api.IssuerTarget{Verifier: v, BaseURL: "http://drizzle.test"}
	}
	// The intents pool copies the request pool's settings, so a limited env stays limited on both.
	intents, err := pgxpool.New(context.Background(), pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(intents.Close)
	l := links.New(pool, intents, clk, offered, issuerSecrets, cards)
	ts := tasks.New(clk, tasks.Limits{Steps: 30, Duration: 300 * time.Second, CostMicro: 500_000})
	chain := &fakeWallet{micros: 12_500_000}
	reader := budget.NewReader(pool, chain, l)
	deps := api.Deps{
		Ready: pool, Pool: pool, Tokens: tokens, FingerprintKey: api.DeriveFingerprintKey(testKey),
		Replies: replies, Wallets: wallets, Clock: clk,
		Issuers: targets, KnownIssuers: map[string]bool{drizzle.Name: true},
		IssuerSecrets: issuerSecrets, Links: l, Tasks: ts, Balances: reader, ActivityPoll: 20 * time.Millisecond, Withdrawals: withdrawals,
	}
	for _, opt := range opts {
		opt(&deps)
	}
	return &env{t: t, pool: pool, h: api.NewRouter(deps), deps: deps, clk: clk, issuer: f, verifier: v, spy: spy, links: l, tasks: ts, wallet: chain, reader: reader}
}

// withLimits turns on the sign-up and agent rate limits; a nil limiter stays off.
func (e *env) withLimits(signup, agent *ratelimit.Limiter) {
	e.deps.SignupLimit, e.deps.AgentLimit = signup, agent
	e.h = api.NewRouter(e.deps)
}

// call sends one request; token and key are left off when empty.
func (e *env) call(method, path, token, key, body string) *httptest.ResponseRecorder {
	return e.callCtx(context.Background(), method, path, token, key, body)
}

func (e *env) callCtx(ctx context.Context, method, path, token, key, body string) *httptest.ResponseRecorder {
	return e.callWith(ctx, method, path, token, key, body, nil)
}

// callWith is callCtx with extra request headers.
func (e *env) callWith(ctx context.Context, method, path, token, key, body string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	maps.Copy(req.Header, header)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	return dbtest.Count(e.t, e.pool, query, args...)
}

func jsonBody(email, password string) string {
	b, _ := json.Marshal(map[string]string{"email": email, "password": password})
	return string(b)
}

// signUp creates an owner and returns its ID and a token.
func (e *env) signUp(email string) (uuid.UUID, string) {
	e.t.Helper()
	rec := e.call(http.MethodPost, "/v1/owners", "", uuid.NewString(), jsonBody(email, fakePassword))
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("sign-up: %d %s", rec.Code, rec.Body)
	}
	var o api.Owner
	decode(e.t, rec, &o)
	rec = e.call(http.MethodPost, "/v1/sessions", "", "", jsonBody(email, fakePassword))
	if rec.Code != http.StatusOK {
		e.t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	var s api.Session
	decode(e.t, rec, &s)
	return o.Id, s.Token
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body, err)
	}
}

// burst runs n calls released together and returns their replies.
func burst(t *testing.T, n int, call func(i int, ctx context.Context) *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make([]*httptest.ResponseRecorder, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = call(i, ctx)
		}()
	}
	close(start)
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatal("the burst did not finish within 30 seconds")
	}
	return out
}

// newWalletKeystore is the keystore the gateway uses for wallet keys, so tests can open what it stored.
func newWalletKeystore(t *testing.T) wallet.Keystore {
	t.Helper()
	ks, err := wallet.NewKeystore(testKey, "wallet keys")
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

// newIssuerKeystore is the keystore the gateway uses for issuer secrets, so tests can open what it stored.
func newIssuerKeystore(t *testing.T) wallet.Keystore {
	t.Helper()
	ks, err := wallet.NewKeystore(testKey, "issuer secrets")
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

func (e *env) signUpToken(email string) string {
	_, token := e.signUp(email)
	return token
}

// newChainEnv is an env whose withdrawals run on the shared Anvil with the unlocked-account relayer. Its fake clock
// starts at the real time, synced to the head block, because the token compares validBefore with real block times;
// the reconciler settles withdrawals once the clock is moved past its 10-second wait.
func newChainEnv(t *testing.T, pool *pgxpool.Pool) (*env, *chaintest.Chain, *purchases.Reconciler) {
	t.Helper()
	anvil := chaintest.New(t)
	clk := clock.NewFake(time.Now())
	syncToHead(t, anvil, clk)
	signer := wallet.NewSoftwareSigner(newWalletKeystore(t), func(ctx context.Context, ref string) ([]byte, error) {
		return db.New(pool).GetWalletKey(ctx, ref)
	})
	chain := wallet.NewChain(anvil.Client, chaintest.ChainID, chaintest.Token, clk, signer)
	sealer, err := wallet.NewKeystore(testKey, "signed payments")
	if err != nil {
		t.Fatal(err)
	}
	svc := purchases.NewService(pool, clk, budget.NewService(pool, clk, chain), chain, sealer, api.DeriveFingerprintKey(testKey),
		purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token, Relayer: wallet.NewUnlockedRelayer(anvil.RPC, chaintest.Token)})
	return newEnvWith(t, pool, true, clk, svc), anvil, purchases.NewReconciler(svc)
}

// syncToHead moves the clock up to the chain's head time if the chain is ahead: every mint is a block, and Anvil
// never repeats a block timestamp, so its clock runs ahead of the host's after a burst.
func syncToHead(t *testing.T, anvil *chaintest.Chain, clk *clock.Fake) {
	t.Helper()
	head, err := anvil.Client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ahead := time.Unix(int64(head.Time), 0).Sub(clk.Now()); ahead > 0 { //nolint:gosec // a block time fits int64
		clk.Advance(ahead)
	}
}
