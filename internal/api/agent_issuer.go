package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/money"
)

// linkBody is the reply of every agent issuer route. It carries the card's last four digits and expiry, never the
// number. opening is set only by the connect reply.
func linkBody(link db.AgentIssuerLink, issuerName string, agent db.Agent, rules db.Rule, opening *issuer.AllocationStatus) AgentIssuer {
	out := AgentIssuer{
		Issuer: issuerName, Status: AgentIssuerStatus(link.Status), Synced: links.Synced(link, agent, rules),
	}
	out.Card.Last4, out.Card.Expiry = link.CardLast4, link.CardExpiry
	if link.OnboardedAt != nil {
		out.OnboardedAt = link.OnboardedAt.UTC()
	}
	if opening != nil {
		a := AgentIssuerOpeningAllocation(*opening)
		out.OpeningAllocation = &a
	}
	return out
}

// issuerAmountMicros reads a decimal USD string that must be a whole number of cents, because the issuer counts cents
// and a card payment is never rounded.
func issuerAmountMicros(s string) (int64, bool) {
	micros, err := money.Parse(s)
	if err != nil {
		return 0, false
	}
	if _, err := issuer.ExactCents(micros); err != nil {
		return 0, false
	}
	return micros, true
}

// writeIssuerError answers a failed issuer call with a fixed reason; nothing the issuer said is repeated.
func writeIssuerError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, links.ErrAlreadyLinked):
		writeError(w, http.StatusConflict, reasonAlreadyConnected)
	case errors.Is(err, issuer.ErrInsufficientFunds):
		writeError(w, http.StatusUnprocessableEntity, reasonInsufficientFunds)
	case errors.Is(err, issuer.ErrConflict), errors.Is(err, issuer.ErrInvalidState):
		writeError(w, http.StatusConflict, reasonIssuerConflict)
	case errors.Is(err, issuer.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
	case errors.Is(err, issuer.ErrBroken), errors.Is(err, issuer.ErrMissingScope), errors.Is(err, issuer.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		writeVerifyError(w, r, err)
	default:
		writeInternal(w, r, "agent issuer: call failed", err)
	}
}

// lockOpenAgent locks the caller's agent for the request and refuses a closed one. On failure it has answered.
func (s *server) lockOpenAgent(w http.ResponseWriter, r *http.Request, q *db.Queries, id uuid.UUID) (db.Agent, bool) {
	owner, _ := ownerFrom(r.Context())
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	return openAgent(w, r, agent, err)
}

// readOpenAgent reads the caller's agent without locking it and refuses a closed one, for a request that holds the
// link instead: the agent row stays free for payments while the issuer is called. On failure it has answered.
func (s *server) readOpenAgent(w http.ResponseWriter, r *http.Request, q *db.Queries, id uuid.UUID) (db.Agent, bool) {
	owner, _ := ownerFrom(r.Context())
	agent, err := q.GetAgentForOwner(r.Context(), db.GetAgentForOwnerParams{ID: id, OwnerID: owner})
	return openAgent(w, r, agent, err)
}

func openAgent(w http.ResponseWriter, r *http.Request, agent db.Agent, err error) (db.Agent, bool) {
	if !agentFound(w, r, err) {
		return db.Agent{}, false
	}
	if agent.Status == agents.StatusClosed {
		writeError(w, http.StatusConflict, reasonAgentClosed)
		return db.Agent{}, false
	}
	return agent, true
}

// onboardedLink locks the agent's link and returns it with its connection when the agent can use its card: onboarded,
// not closing, and the connection active. The lock holds a disconnect or a close until the request ends, so the link
// cannot start closing during the issuer call, and leaves the agent row free for payments. On failure it has answered.
func (s *server) onboardedLink(w http.ResponseWriter, r *http.Request, q *db.Queries, agent db.Agent) (db.AgentIssuerLink, db.IssuerConnection, bool) {
	link, err := q.LockAgentIssuerLink(r.Context(), agent.ID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (link.OnboardedAt == nil || link.Status != links.StatusActive)) {
		writeError(w, http.StatusConflict, reasonNotConnected)
		return db.AgentIssuerLink{}, db.IssuerConnection{}, false
	}
	var row db.IssuerConnection
	if err == nil {
		row, err = q.GetIssuerConnectionByID(r.Context(), link.ConnectionID)
	}
	if err != nil {
		writeInternal(w, r, "agent issuer: read the link", err)
		return db.AgentIssuerLink{}, db.IssuerConnection{}, false
	}
	if row.Status != "active" {
		writeError(w, http.StatusConflict, reasonNoConnection)
		return db.AgentIssuerLink{}, db.IssuerConnection{}, false
	}
	return link, row, true
}

// offered returns the offered issuer's name, or answers 404 when no issuer is on offer, like a link to an unknown issuer.
func (s *server) offered(w http.ResponseWriter) (string, bool) {
	if s.links != nil {
		if name, ok := s.links.Offered(); ok {
			return name, true
		}
	}
	writeError(w, http.StatusNotFound, reasonNotFound)
	return "", false
}

// reconcileAfterCommit sends the issuer what the gateway just decided, once that is committed, so the gateway is
// always first: a card payment is refused here before the issuer hears of a freeze or a close. A failure leaves the
// link unsynced and the background loop sends it again.
func (s *server) reconcileAfterCommit(r *http.Request, agentID uuid.UUID) {
	if s.links == nil {
		return
	}
	afterCommit(r.Context(), func(ctx context.Context) {
		if err := s.links.Reconcile(ctx, agentID); err != nil {
			slog.WarnContext(ctx, "agent issuer: the issuer was not told yet, the background loop retries", "agent", agentID, "error", err)
		}
	})
}

// ConnectAgentIssuer connects the agent to the owner's issuer with an opening allocation.
func (s *server) ConnectAgentIssuer(w http.ResponseWriter, r *http.Request, id Id, _ ConnectAgentIssuerParams) {
	name, ok := s.offered(w)
	if !ok {
		return
	}
	var in AgentIssuerCreate
	if !decodeJSON(w, r, &in) {
		return
	}
	opening, ok := issuerAmountMicros(in.OpeningAllocation)
	if !ok {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	// The intent commits before this request locks the agent and before the issuer is called (ADR 0070).
	if err := s.links.Intend(r.Context(), owner, id, opening); err != nil {
		writeInternal(w, r, "connect agent issuer: write the intent", err)
		return
	}
	q := s.q(r)
	agent, ok := s.lockOpenAgent(w, r, q, id)
	if !ok {
		return
	}
	// For share, so removing the connection or linking another account waits for this request (ADR 0034).
	row, err := q.GetActiveIssuerConnectionForShare(r.Context(), db.GetActiveIssuerConnectionForShareParams{OwnerID: owner, Issuer: name})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, reasonNoConnection)
		return
	}
	var rules db.Rule
	if err == nil {
		rules, err = q.GetRules(r.Context(), agent.ID)
	}
	if err != nil {
		writeInternal(w, r, "connect agent issuer: read", err)
		return
	}
	link, allocation, err := s.links.Onboard(r.Context(), q, agent, rules, row, opening)
	if err != nil {
		writeIssuerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, linkBody(link, row.Issuer, agent, rules, &allocation))
}

// DisconnectAgentIssuer marks the link closing and tells the issuer once that is committed.
func (s *server) DisconnectAgentIssuer(w http.ResponseWriter, r *http.Request, id Id, _ DisconnectAgentIssuerParams) {
	name, ok := s.offered(w)
	if !ok {
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	link, err := q.GetAgentIssuerLink(r.Context(), agent.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, reasonNotConnected)
		return
	}
	var rules db.Rule
	if err == nil {
		if started, serr := q.StartOffboarding(r.Context(), agent.ID); serr == nil {
			link = started
		} else if !errors.Is(serr, pgx.ErrNoRows) {
			err = serr
		}
	}
	if err == nil {
		rules, err = q.GetRules(r.Context(), agent.ID)
	}
	if err != nil {
		writeInternal(w, r, "disconnect agent issuer", err)
		return
	}
	s.reconcileAfterCommit(r, agent.ID)
	writeJSON(w, http.StatusOK, linkBody(link, name, agent, rules, nil))
}

// AllocateAgentIssuer moves money from the owner's main balance to the agent's card.
func (s *server) AllocateAgentIssuer(w http.ResponseWriter, r *http.Request, id Id, _ AllocateAgentIssuerParams) {
	s.moveIssuerMoney(w, r, id, true)
}

// ReturnAgentIssuer moves unspent money from the agent's card back to the owner's main balance.
func (s *server) ReturnAgentIssuer(w http.ResponseWriter, r *http.Request, id Id, _ ReturnAgentIssuerParams) {
	s.moveIssuerMoney(w, r, id, false)
}

func (s *server) moveIssuerMoney(w http.ResponseWriter, r *http.Request, id uuid.UUID, allocate bool) {
	if _, ok := s.offered(w); !ok {
		return
	}
	var in IssuerAmount
	if !decodeJSON(w, r, &in) {
		return
	}
	micros, ok := issuerAmountMicros(in.Amount)
	if !ok || micros == 0 {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	q := s.q(r)
	agent, ok := s.readOpenAgent(w, r, q, id)
	if !ok {
		return
	}
	link, row, ok := s.onboardedLink(w, r, q, agent)
	if !ok {
		return
	}
	if err := s.links.Move(r.Context(), row, link, micros, r.Header.Get("Idempotency-Key"), allocate); err != nil {
		writeIssuerError(w, r, err)
		return
	}
	rules, err := q.GetRules(r.Context(), agent.ID)
	if err != nil {
		writeInternal(w, r, "move issuer money: read rules", err)
		return
	}
	writeJSON(w, http.StatusOK, linkBody(link, row.Issuer, agent, rules, nil))
}

// ReplaceAgentIssuerCard replaces the agent's card and keeps the new number sealed.
func (s *server) ReplaceAgentIssuerCard(w http.ResponseWriter, r *http.Request, id Id, _ ReplaceAgentIssuerCardParams) {
	if _, ok := s.offered(w); !ok {
		return
	}
	q := s.q(r)
	agent, ok := s.readOpenAgent(w, r, q, id)
	if !ok {
		return
	}
	link, row, ok := s.onboardedLink(w, r, q, agent)
	if !ok {
		return
	}
	link, err := s.links.ReplaceCard(r.Context(), q, link, row)
	if err != nil {
		writeIssuerError(w, r, err)
		return
	}
	rules, err := q.GetRules(r.Context(), agent.ID)
	if err != nil {
		writeInternal(w, r, "replace card: read rules", err)
		return
	}
	writeJSON(w, http.StatusOK, linkBody(link, row.Issuer, agent, rules, nil))
}
