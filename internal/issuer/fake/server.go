package fake

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Dentsun/allowance/internal/issuer"
)

const (
	microsPerCent = 10_000
	tokenSeconds  = 900
	maxBody       = 1 << 20
)

// server serves a Fake in the shape of Drizzle's accounts-api. Its tokens are opaque and live in memory only.
type server struct {
	f      *Fake
	mu     sync.Mutex
	tokens map[string]string // token to client ID
}

// Handler serves the fake over HTTP with Drizzle's routes, status codes and {reason, message} refusals, so the gateway's
// Drizzle adapter can run against it (ADR 0037), with the sub-account routes (ADR 0047). Amounts are cents at this
// edge and micros inside. Each agent is served as a sub-account keyed by its reference. Test hooks live
// under /fake/v1/: they create an owner or a second pair, revoke a pair, fund an account, set an agent's card outcome
// and read an account or an agent. A token of a revoked client is refused at once.
func (f *Fake) Handler() http.Handler {
	s := &server{f: f, tokens: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/oauth/token", s.token)
	mux.HandleFunc("GET /v1/me", s.bearer(s.me))
	mux.HandleFunc("GET /v1/accounts/{id}", s.bearer(s.account))
	mux.HandleFunc("POST /v1/accounts/{id}/sub-accounts", s.bearer(s.createAgent))
	mux.HandleFunc("GET /v1/sub-accounts/{id}", s.bearer(s.getAgent))
	mux.HandleFunc("PATCH /v1/sub-accounts/{id}", s.bearer(s.patchAgent))
	mux.HandleFunc("DELETE /v1/sub-accounts/{id}", s.bearer(s.closeAgent))
	mux.HandleFunc("POST /v1/sub-accounts/{id}/allocations", s.bearer(s.move(true)))
	mux.HandleFunc("POST /v1/sub-accounts/{id}/returns", s.bearer(s.move(false)))
	mux.HandleFunc("POST /v1/sub-accounts/{id}/card", s.bearer(s.replaceCard))

	mux.HandleFunc("POST /fake/v1/owners", s.newOwner)
	mux.HandleFunc("POST /fake/v1/accounts/{account}/pairs", s.newPair)
	mux.HandleFunc("POST /fake/v1/clients/{id}/revoke", s.revoke)
	mux.HandleFunc("POST /fake/v1/accounts/{account}/fund", s.fund)
	mux.HandleFunc("GET /fake/v1/accounts/{account}", s.readAccount)
	mux.HandleFunc("GET /fake/v1/accounts/{account}/agents/{ref}", s.readAgent)
	mux.HandleFunc("PUT /fake/v1/accounts/{account}/agents/{ref}/outcome", s.setOutcome)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]string{"reason": reason, "message": reason})
}

// writeErr answers with Drizzle's status and reason for one of the issuer sentinels.
func writeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, issuer.ErrUnavailable):
		refuse(w, http.StatusServiceUnavailable, "ledger_unavailable")
	case errors.Is(err, issuer.ErrBroken):
		refuse(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, issuer.ErrMissingScope):
		refuse(w, http.StatusForbidden, "forbidden")
	case errors.Is(err, issuer.ErrNotFound):
		refuse(w, http.StatusNotFound, "not_found")
	case errors.Is(err, issuer.ErrConflict):
		refuse(w, http.StatusConflict, "idempotency_conflict")
	case errors.Is(err, issuer.ErrInvalidState):
		refuse(w, http.StatusConflict, "invalid_state")
	case errors.Is(err, issuer.ErrInsufficientFunds):
		refuse(w, http.StatusUnprocessableEntity, "insufficient_funds")
	case errors.Is(err, issuer.ErrInvalidRequest):
		refuse(w, http.StatusBadRequest, "invalid_request")
	default:
		refuse(w, http.StatusInternalServerError, "internal_error")
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		refuse(w, http.StatusBadRequest, "invalid_request")
		return false
	}
	return true
}

func (s *server) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if r.PostFormValue("grant_type") != "client_credentials" {
		refuse(w, http.StatusBadRequest, "invalid_request")
		return
	}
	f := s.f
	f.mu.Lock()
	cl, down := f.clients[id], f.down
	f.mu.Unlock()
	switch {
	case down:
		writeErr(w, issuer.ErrUnavailable)
		return
	case !ok || cl == nil || cl.revoked || cl.secret != secret:
		refuse(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.tokens[tok] = id
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok, "token_type": "Bearer", "expires_in": tokenSeconds, "scope": strings.Join(cl.scopes, " "),
	})
}

// bearer finds the client behind the token and hands its connection to h, which calls the Fake as that client: the
// Fake then refuses a revoked client, a missing scope or an outage as it would in process.
func (s *server) bearer(h func(http.ResponseWriter, *http.Request, issuer.Connection)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		id := s.tokens[tok]
		s.mu.Unlock()
		f := s.f
		f.mu.Lock()
		cl := f.clients[id]
		f.mu.Unlock()
		if !ok || cl == nil {
			refuse(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r, issuer.Connection{ClientID: id, Secret: cl.secret, AccountID: cl.account})
	}
}

func (s *server) me(w http.ResponseWriter, _ *http.Request, c issuer.Connection) {
	f := s.f
	f.mu.Lock()
	cl, down := f.clients[c.ClientID], f.down
	f.mu.Unlock()
	switch {
	case down:
		writeErr(w, issuer.ErrUnavailable)
	case cl.revoked:
		writeErr(w, issuer.ErrBroken)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"customer_id": "customer-of-" + c.ClientID, "account_ids": []string{c.AccountID},
			"client_id": c.ClientID, "scopes": cl.scopes})
	}
}

func (s *server) account(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	a, err := s.f.Account(r.Context(), c)
	switch {
	case err != nil:
		writeErr(w, err)
	case r.PathValue("id") != a.ID:
		writeErr(w, issuer.ErrNotFound)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"id": a.ID, "available_minor": a.AvailableMicros / microsPerCent,
			"held_minor": 0, "posted_minor": a.AvailableMicros / microsPerCent, "currency": "USD", "status": "active"})
	}
}

// agentBody is an agent as Drizzle's sub-account. Balance overrides the stored one when a read just moved the agent on.
func (s *server) agentBody(id string, b *issuer.Balance) map[string]any {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.agents[id]
	if a == nil {
		return map[string]any{"id": id}
	}
	out := map[string]any{
		"id": a.id, "account_id": a.account, "name": a.spec.Name, "reference": a.ref, "status": a.status,
		"per_txn_limit_minor": a.limits.PerTxnMinor, "daily_limit_minor": a.limits.DailyMinor,
		"blocked_mccs": []string{}, "allowed_merchants": []string{}, "allocation": map[string]any{"status": a.allocation},
	}
	if a.limits.ExpiresAt != nil {
		out["expires_at"] = a.limits.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if b != nil {
		out["status"] = b.Status
		out["balance"] = map[string]int64{"available_minor": b.AvailableMicros / microsPerCent, "held_minor": 0,
			"posted_minor": b.AvailableMicros / microsPerCent}
	}
	return out
}

type agentRequest struct {
	Name                   string     `json:"name"`
	Reference              string     `json:"reference"`
	PerTxnLimitMinor       int64      `json:"per_txn_limit_minor"`
	DailyLimitMinor        int64      `json:"daily_limit_minor"`
	ExpiresAt              *time.Time `json:"expires_at"`
	OpeningAllocationMinor int64      `json:"opening_allocation_minor"`
}

func (s *server) createAgent(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	var in agentRequest
	if !decode(w, r, &in) {
		return
	}
	if r.PathValue("id") != c.AccountID {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	got, err := s.f.Onboard(r.Context(), c, issuer.AgentSpec{
		ID: in.Reference, Name: in.Name, OpeningAllocationMicros: in.OpeningAllocationMinor * microsPerCent,
		Rules: issuer.Rules{PerPurchaseCapMicros: in.PerTxnLimitMinor * microsPerCent, DailyLimitMicros: in.DailyLimitMinor * microsPerCent, ExpiresAt: in.ExpiresAt},
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	out := map[string]any{"subaccount": s.agentBody(got.ID, nil)}
	if got.Card == nil {
		writeJSON(w, http.StatusOK, out) // a repeat: Drizzle never shows the number again
		return
	}
	out["card"] = map[string]string{"number": got.Card.Number, "last4": got.Card.Last4, "expiry": got.Card.Expiry}
	writeJSON(w, http.StatusCreated, out)
}

func (s *server) getAgent(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	b, err := s.f.Balance(r.Context(), c, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentBody(r.PathValue("id"), &b))
}

// patchAgent changes what the body names and leaves the rest, as Drizzle does.
func (s *server) patchAgent(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	var in struct {
		Status           *string    `json:"status"`
		PerTxnLimitMinor *int64     `json:"per_txn_limit_minor"`
		DailyLimitMinor  *int64     `json:"daily_limit_minor"`
		ExpiresAt        *time.Time `json:"expires_at"`
	}
	if !decode(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if in.Status != nil && *in.Status != issuer.StatusActive && *in.Status != issuer.StatusFrozen {
		writeErr(w, issuer.ErrInvalidRequest)
		return
	}
	err := s.f.SyncRules(r.Context(), c, id, s.patched(id, in.PerTxnLimitMinor, in.DailyLimitMinor, in.ExpiresAt))
	if err == nil && in.Status != nil {
		err = s.f.Freeze(r.Context(), c, id, *in.Status == issuer.StatusFrozen)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentBody(id, nil))
}

// patched is the agent's stored limits with the ones the PATCH names put in.
func (s *server) patched(id string, perTxn, daily *int64, expiresAt *time.Time) issuer.Rules {
	l := s.f.Limits(id)
	if perTxn != nil {
		l.PerTxnMinor = *perTxn
	}
	if daily != nil {
		l.DailyMinor = *daily
	}
	if expiresAt != nil {
		l.ExpiresAt = expiresAt
	}
	return issuer.Rules{PerPurchaseCapMicros: l.PerTxnMinor * microsPerCent, DailyLimitMicros: l.DailyMinor * microsPerCent, ExpiresAt: l.ExpiresAt}
}

func (s *server) closeAgent(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	if err := s.f.Offboard(r.Context(), c, r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.agentBody(r.PathValue("id"), nil))
}

func (s *server) move(allocate bool) func(http.ResponseWriter, *http.Request, issuer.Connection) {
	return func(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
		var in struct {
			AmountMinor int64 `json:"amount_minor"`
		}
		key := r.Header.Get("Idempotency-Key")
		if !decode(w, r, &in) {
			return
		}
		id, kind, do := r.PathValue("id"), "return", s.f.Return
		if allocate {
			kind, do = "allocation", s.f.Allocate
		}
		if err := do(r.Context(), c, id, in.AmountMinor*microsPerCent, key); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"transaction_id": "tx-" + key, "subaccount_id": id, "kind": kind, "amount_minor": in.AmountMinor})
	}
}

func (s *server) replaceCard(w http.ResponseWriter, r *http.Request, c issuer.Connection) {
	if r.Header.Get("Idempotency-Key") == "" {
		writeErr(w, issuer.ErrInvalidRequest)
		return
	}
	card, err := s.f.ReplaceCard(r.Context(), c, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"number": card.Number, "last4": card.Last4, "expiry": card.Expiry})
}

func writePair(w http.ResponseWriter, c issuer.Connection) {
	writeJSON(w, http.StatusCreated, map[string]string{"client_id": c.ClientID, "client_secret": c.Secret, "account_id": c.AccountID})
}

// newOwner creates an account funded with amount_minor and a pair with the sub-accounts scope.
func (s *server) newOwner(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AmountMinor int64 `json:"amount_minor"`
	}
	if !decode(w, r, &in) {
		return
	}
	writePair(w, s.f.Connect(in.AmountMinor*microsPerCent))
}

// newPair creates another pair with the sub-accounts scope for an existing account, as an owner does after revoking one.
func (s *server) newPair(w http.ResponseWriter, r *http.Request) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	account := r.PathValue("account")
	if _, ok := f.accounts[account]; !ok {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	writePair(w, f.newClient(account, scopeSubAccounts))
}

func (s *server) revoke(w http.ResponseWriter, r *http.Request) {
	s.f.Revoke(issuer.Connection{ClientID: r.PathValue("id")})
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) fund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AmountMinor int64 `json:"amount_minor"`
	}
	if !decode(w, r, &in) {
		return
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	account := r.PathValue("account")
	if _, ok := f.accounts[account]; !ok {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	f.accounts[account] += in.AmountMinor * microsPerCent
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) readAccount(w http.ResponseWriter, r *http.Request) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	micros, ok := f.accounts[r.PathValue("account")]
	if !ok {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"available_minor": micros / microsPerCent})
}

// readAgent reads the stored agent without the side effect of Balance, which moves a closing agent on.
func (s *server) readAgent(w http.ResponseWriter, r *http.Request) {
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.refs[r.PathValue("account")+"/"+r.PathValue("ref")]
	if a == nil {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	out := map[string]any{"id": a.id, "status": a.status, "available_minor": a.balance / microsPerCent, "held_minor": 0,
		"per_txn_limit_minor": a.limits.PerTxnMinor, "daily_limit_minor": a.limits.DailyMinor}
	if a.limits.ExpiresAt != nil {
		out["expires_at"] = a.limits.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

// setOutcome is the issuer-side rule hook (SetOutcome) by account and reference.
func (s *server) setOutcome(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Outcome Outcome `json:"outcome"`
	}
	if !decode(w, r, &in) {
		return
	}
	if _, ok := cards[in.Outcome]; !ok {
		writeErr(w, issuer.ErrInvalidRequest)
		return
	}
	f := s.f
	f.mu.Lock()
	a := f.refs[r.PathValue("account")+"/"+r.PathValue("ref")]
	f.mu.Unlock()
	if a == nil {
		writeErr(w, issuer.ErrNotFound)
		return
	}
	s.f.SetOutcome(a.id, in.Outcome)
	w.WriteHeader(http.StatusNoContent)
}
