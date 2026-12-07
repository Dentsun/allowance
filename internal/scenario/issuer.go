package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/issuer/drizzle/operator"
)

// IssuerDriver does at the card issuer what an issuer's operator or the owner would do there, out of the gateway's
// sight: make the owner's account and key pair, revoke a pair, set a rule, and read balances. FakeIssuer drives the
// fake issuer's test hooks; DrizzleIssuer drives a running Drizzle.
type IssuerDriver interface {
	// Smoke reports whether this is the real issuer, where checks marked mode: smoke run.
	Smoke() bool
	// NewOwner makes an issuer account with micros in its main balance and a key pair with the sub-accounts scope.
	NewOwner(ctx context.Context, micros int64) (IssuerOwner, error)
	// TrialBalance fails unless the issuer's books balance after every movement so far.
	TrialBalance(ctx context.Context) error
	// CloseDay closes the issuer's business day, as its operator does, and returns the status its batch ended in: settled
	// once the settlement transfer is confirmed.
	CloseDay(ctx context.Context) (batchStatus string, err error)
	// TraceServices lists the services that have spans in the trace with that ID in the issuer's trace store.
	TraceServices(ctx context.Context, traceID string) ([]string, error)
}

// IssuerOwner is one owner's account at the issuer. An agent is named by its gateway ID, which is the issuer's
// reference for its sub-account.
type IssuerOwner interface {
	// Pair is the current key pair. Its secret never leaves this process except to the gateway.
	Pair() (clientID, secret string)
	// NewPair makes another pair with the sub-accounts scope for the same account and makes it the current one.
	NewPair(ctx context.Context) error
	// Revoke revokes the current pair at the issuer.
	Revoke(ctx context.Context) error
	// SetRule sets an issuer-side rule on the agent. newCard says the gateway must replace the agent's card for the
	// rule to show, as with the fake, whose rules ride on the card.
	SetRule(ctx context.Context, agent, rule string) (newCard bool, err error)
	// SetCard gives the agent the fake issuer's card for outcome; the real issuer does nothing.
	SetCard(ctx context.Context, agent, outcome string) (newCard bool, err error)
	// MainBalance is the account's available main balance in micros.
	MainBalance(ctx context.Context) (int64, error)
	// Agent reads the agent's sub-account in micros.
	Agent(ctx context.Context, agent string) (AgentFunds, error)
}

// AgentFunds is an agent's sub-account at the issuer. PostedMicros is what the issuer has posted to it, which a cleared
// capture lowers; the fake does not track it, so it reads zero there.
type AgentFunds struct {
	AvailableMicros, HeldMicros, PostedMicros int64
}

const microsPerCent = 10_000

// FakeIssuer drives the fake issuer served by cmd/fakeissuer through its /fake/v1/ hooks.
type FakeIssuer struct {
	// URL is the fake as this process reaches it, such as http://127.0.0.1:8095.
	URL string
}

// fakeRuleCards is the fake's card for each issuer-side rule: Shop3's mock acquirer declines it with 57, 61 or 62.
var fakeRuleCards = map[string]string{"merchant_not_allowed": "not_permitted", "over_cap": "over_limit", "frozen": "restricted"}

// Smoke is false: the fake cannot see holds or a ledger.
func (FakeIssuer) Smoke() bool { return false }

// TrialBalance is never called for the fake: the checks that need it are smoke only.
func (FakeIssuer) TrialBalance(context.Context) error {
	return errors.New("the fake issuer has no ledger")
}

// CloseDay is never called for the fake: the steps that need it are smoke only.
func (FakeIssuer) CloseDay(context.Context) (string, error) {
	return "", errors.New("the fake issuer has no business day")
}

// TraceServices is never called for the fake: the checks that need it are smoke only.
func (FakeIssuer) TraceServices(context.Context, string) ([]string, error) {
	return nil, errors.New("the fake issuer has no trace store")
}

type fakePair struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AccountID    string `json:"account_id"`
}

// NewOwner creates the account and its first pair.
func (f FakeIssuer) NewOwner(ctx context.Context, micros int64) (IssuerOwner, error) {
	o := &fakeOwner{url: f.URL}
	if err := hook(ctx, http.MethodPost, f.URL+"/fake/v1/owners", map[string]int64{"amount_minor": micros / microsPerCent}, &o.pair); err != nil {
		return nil, err
	}
	return o, nil
}

type fakeOwner struct {
	url  string
	pair fakePair
}

func (o *fakeOwner) account() string {
	return o.url + "/fake/v1/accounts/" + url.PathEscape(o.pair.AccountID)
}

func (o *fakeOwner) Pair() (string, string) { return o.pair.ClientID, o.pair.ClientSecret }

func (o *fakeOwner) NewPair(ctx context.Context) error {
	var p fakePair
	if err := hook(ctx, http.MethodPost, o.account()+"/pairs", nil, &p); err != nil {
		return err
	}
	o.pair = p
	return nil
}

func (o *fakeOwner) Revoke(ctx context.Context) error {
	return hook(ctx, http.MethodPost, o.url+"/fake/v1/clients/"+url.PathEscape(o.pair.ClientID)+"/revoke", nil, nil)
}

func (o *fakeOwner) SetRule(ctx context.Context, agent, rule string) (bool, error) {
	return o.SetCard(ctx, agent, fakeRuleCards[rule])
}

func (o *fakeOwner) SetCard(ctx context.Context, agent, outcome string) (bool, error) {
	err := hook(ctx, http.MethodPut, o.account()+"/agents/"+url.PathEscape(agent)+"/outcome", map[string]string{"outcome": outcome}, nil)
	return err == nil, err
}

func (o *fakeOwner) MainBalance(ctx context.Context) (int64, error) {
	var a struct {
		AvailableMinor int64 `json:"available_minor"`
	}
	err := hook(ctx, http.MethodGet, o.account(), nil, &a)
	return a.AvailableMinor * microsPerCent, err
}

func (o *fakeOwner) Agent(ctx context.Context, agent string) (AgentFunds, error) {
	var a struct {
		AvailableMinor int64 `json:"available_minor"`
		HeldMinor      int64 `json:"held_minor"`
	}
	err := hook(ctx, http.MethodGet, o.account()+"/agents/"+url.PathEscape(agent), nil, &a)
	return AgentFunds{AvailableMicros: a.AvailableMinor * microsPerCent, HeldMicros: a.HeldMinor * microsPerCent}, err
}

// hook calls one of the fake's hooks. Its error names the route and the status, never the reply, which can hold a
// key pair.
func hook(ctx context.Context, method, u string, in, out any) error {
	body := io.Reader(http.NoBody)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // the fake's URL is the test's own setting
	if err != nil {
		return fmt.Errorf("fake issuer %s: %w", req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("fake issuer %s %s answered %d", method, req.URL.Path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// DrizzleIssuer drives a running Drizzle for make smoke: a new customer per owner, its API clients, PATCHes to its
// sub-accounts and funding through drizzlectl.
type DrizzleIssuer struct {
	// AccountsURL is accounts-api and MetricsURL the ledger's metrics, as this process reaches them.
	AccountsURL, MetricsURL string
	// Drizzlectl is the path of the drizzlectl binary, its extension included on Windows.
	Drizzlectl string
	// TempoURL is Drizzle's trace store, such as http://127.0.0.1:3200.
	TempoURL string
}

// invariantWait is two of the ledger's invariant intervals as make smoke sets them (5 seconds) and a margin, so a
// check has run after the last movement.
const invariantWait = 12 * time.Second

// drizzleRules is the PATCH that sets each issuer-side rule. The merchant list names a merchant that is not Shop3's
// (SHOP30000000001), so Shop3's merchant is not allowed.
var drizzleRules = map[string]any{
	"merchant_not_allowed": map[string]any{"allowed_merchants": []string{"NOTSHOP3000001"}},
	"over_cap":             map[string]any{"per_txn_limit_minor": 3000},
	"frozen":               map[string]any{"status": "frozen"},
}

// Smoke is true: Drizzle sees holds and keeps a ledger.
func (DrizzleIssuer) Smoke() bool { return true }

// NewOwner signs a customer up with a random password, makes its first API client and funds its account.
func (d DrizzleIssuer) NewOwner(ctx context.Context, micros int64) (IssuerOwner, error) {
	op := operator.New(d.AccountsURL, d.Drizzlectl)
	customer, err := op.SignUp(ctx, "allowance-smoke-"+uuid.NewString()+"@example.com", uuid.NewString())
	if err != nil {
		return nil, err
	}
	o := &drizzleOwner{customer: customer}
	if err := o.NewPair(ctx); err != nil {
		return nil, err
	}
	if micros > 0 {
		if err := op.Fund(ctx, customer.AccountID, micros/microsPerCent, "allowance-smoke-"+uuid.NewString()); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// TrialBalance waits for the ledger's invariant job to check after the last movement, then reads its verdict.
func (d DrizzleIssuer) TrialBalance(ctx context.Context) error {
	select {
	case <-time.After(invariantWait):
	case <-ctx.Done():
		return ctx.Err()
	}
	ok, err := operator.LedgerInvariantOK(ctx, d.MetricsURL)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the issuer's ledger invariant check found a broken invariant")
	}
	return nil
}

// CloseDay runs drizzlectl close-day, which cuts network-sim's clearing file for the open date and has pour close it.
// shortcut: close-day returns when the batch is computed on Drizzle's dev tip, so the status is settled only once its
// settlement task makes the command wait for the confirmed transfer; A5.5 checks that against Drizzle's 5.4.
func (d DrizzleIssuer) CloseDay(ctx context.Context) (string, error) {
	return operator.New(d.AccountsURL, d.Drizzlectl).CloseDay(ctx)
}

// TraceServices reads the trace from Tempo by its ID.
func (d DrizzleIssuer) TraceServices(ctx context.Context, traceID string) ([]string, error) {
	return operator.TraceServices(ctx, d.TempoURL, traceID)
}

type drizzleOwner struct {
	customer         *operator.Customer
	clientID, secret string
}

func (o *drizzleOwner) Pair() (string, string) { return o.clientID, o.secret }

func (o *drizzleOwner) NewPair(ctx context.Context) error {
	id, secret, err := o.customer.NewAPIClient(ctx, "allowance smoke")
	if err != nil {
		return err
	}
	o.clientID, o.secret = id, secret
	return nil
}

func (o *drizzleOwner) Revoke(ctx context.Context) error {
	return o.customer.RevokeAPIClient(ctx, o.clientID)
}

func (o *drizzleOwner) SetRule(ctx context.Context, agent, rule string) (bool, error) {
	a, err := o.customer.SubAccountByRef(ctx, agent)
	if err != nil {
		return false, err
	}
	return false, o.customer.PatchSubAccount(ctx, a.ID, drizzleRules[rule])
}

// SetCard does nothing: Drizzle declines on the real balance and rules.
func (o *drizzleOwner) SetCard(context.Context, string, string) (bool, error) { return false, nil }

func (o *drizzleOwner) MainBalance(ctx context.Context) (int64, error) {
	a, err := o.customer.Account(ctx)
	return a.AvailableMinor * microsPerCent, err
}

func (o *drizzleOwner) Agent(ctx context.Context, agent string) (AgentFunds, error) {
	a, err := o.customer.SubAccountByRef(ctx, agent)
	return AgentFunds{AvailableMicros: a.Balance.AvailableMinor * microsPerCent, HeldMicros: a.Balance.HeldMinor * microsPerCent,
		PostedMicros: a.Balance.PostedMinor * microsPerCent}, err
}
