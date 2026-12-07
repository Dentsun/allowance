package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/money"
)

// GetAgentBalances reads the agent's wallet and card through the one budget.Reader get_budget also uses (ADR 0048).
func (s *server) GetAgentBalances(w http.ResponseWriter, r *http.Request, id Id) {
	if s.balances == nil {
		writeError(w, http.StatusNotFound, reasonNotFound)
		return
	}
	owner, _ := ownerFrom(r.Context())
	agent, err := s.q(r).GetAgentForOwner(r.Context(), db.GetAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	b, err := s.balances.Read(r.Context(), agent)
	if errors.Is(err, budget.ErrBalanceUnavailable) {
		slog.WarnContext(r.Context(), "agent balances: wallet unavailable", "agent_id", agent.ID, "error", err)
		writeError(w, http.StatusServiceUnavailable, reasonBalanceUnavailable)
		return
	}
	if r.Context().Err() != nil {
		return // the browser left mid-read: nobody is waiting for a reply and nothing failed
	}
	if err != nil {
		writeInternal(w, r, "read balances", err)
		return
	}
	out := Balances{
		Wallet: WalletBalance{Address: agent.WalletAddress, Available: money.Format(b.Wallet.Available()), Reserved: money.Format(b.Wallet.Reserved), Currency: "USDC"},
		Card:   CardBalance{Connected: b.Card.Connected},
	}
	if b.Card.Status != "" {
		status := b.Card.Status
		out.Card.Status = &status
	}
	if b.Card.Connected {
		usd := "USD"
		out.Card.Currency = &usd
	}
	if b.Card.Status == links.StatusActive {
		available, held := money.Format(b.Card.Available), money.Format(b.Card.Held)
		out.Card.Available, out.Card.Held = &available, &held
	}
	writeJSON(w, http.StatusOK, out)
}
