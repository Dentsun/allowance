package api

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/money"
)

// GetAgentBalances reads the agent's wallet and card through the one budget.Reader get_budget also uses (ADR 0048),
// and what the daily limit has counted today, read as get_budget reads it.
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
	now := s.clock.Now().UTC()
	spent, err := s.q(r).GetUsage(r.Context(), db.GetUsageParams{AgentID: agent.ID, UsageDate: time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeInternal(w, r, "read today's usage", err)
		return
	}
	writeJSON(w, http.StatusOK, Balances{Wallet: walletBalanceOf(agent, b), Card: cardBalanceOf(b), SpentToday: money.Format(spent)})
}

func walletBalanceOf(agent db.Agent, b budget.Balances) WalletBalance {
	return WalletBalance{Address: agent.WalletAddress, Available: money.Format(b.Wallet.Available()), Reserved: money.Format(b.Wallet.Reserved), Currency: "USDC"}
}

func cardBalanceOf(b budget.Balances) CardBalance {
	out := CardBalance{Connected: b.Card.Connected}
	if b.Card.Status != "" {
		status := b.Card.Status
		out.Status = &status
	}
	if b.Card.Last4 != "" {
		last4 := b.Card.Last4
		out.Last4 = &last4
	}
	if b.Card.Connected {
		usd := "USD"
		out.Currency = &usd
	}
	if b.Card.Status == links.StatusActive {
		available, held := money.Format(b.Card.Available), money.Format(b.Card.Held)
		out.Available, out.Held = &available, &held
	}
	return out
}
