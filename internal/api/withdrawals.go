package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
)

func withdrawalBody(w db.Withdrawal) Withdrawal {
	return Withdrawal{
		Id: w.ID, AgentId: w.AgentID, ToAddress: w.ToAddress, Amount: money.Format(w.AmountMicro), Status: WithdrawalStatus(w.Status),
		TxHash: w.TxHash, CreatedAt: w.CreatedAt.UTC(), UpdatedAt: w.UpdatedAt.UTC(),
	}
}

// CreateWithdrawal records a withdrawal from the agent's wallet under the agent's lock and sends it once that has
// committed (ADR 0045). A frozen or closed agent may withdraw: the money is the owner's, and a closed agent keeps its
// wallet key, so this is the only way to empty its wallet.
func (s *server) CreateWithdrawal(w http.ResponseWriter, r *http.Request, id Id, params CreateWithdrawalParams) {
	if s.withdrawals == nil {
		writeError(w, http.StatusServiceUnavailable, reasonWithdrawalsOff)
		return
	}
	var in WithdrawalCreate
	if !decodeJSON(w, r, &in) {
		return
	}
	amount, err := money.Parse(in.Amount)
	if err != nil || amount <= 0 || !common.IsHexAddress(in.ToAddress) || common.HexToAddress(in.ToAddress) == (common.Address{}) {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	row, decline, err := s.withdrawals.Withdraw(r.Context(), q, agent, common.HexToAddress(in.ToAddress), amount, params.IdempotencyKey)
	switch {
	case errors.Is(err, purchases.ErrWithdrawalsOff):
		writeError(w, http.StatusServiceUnavailable, reasonWithdrawalsOff)
		return
	case errors.Is(err, wallet.ErrOwnerSigns):
		writeError(w, http.StatusConflict, reasonNotGatewayHeld)
		return
	case errors.Is(err, budget.ErrBalanceUnavailable):
		writeError(w, http.StatusServiceUnavailable, reasonChainUnavailable)
		return
	case isUniqueViolation(err): // the key was used for this agent before the idempotency row was swept
		writeError(w, http.StatusConflict, reasonIdempotencyConflict)
		return
	case err != nil:
		writeInternal(w, r, "create withdrawal", err)
		return
	case decline != nil:
		writeError(w, http.StatusUnprocessableEntity, reasonInsufficientWallet)
		return
	}
	afterCommit(r.Context(), func(ctx context.Context) {
		_ = s.withdrawals.SubmitWithdrawal(ctx, row.ID) // it logs its own failure, and the reconciler settles the row
	})
	writeJSON(w, http.StatusAccepted, withdrawalBody(row))
}

// ListWithdrawals returns the agent's withdrawals, newest first, with their current status.
func (s *server) ListWithdrawals(w http.ResponseWriter, r *http.Request, id Id) {
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListWithdrawalsForAgent(r.Context(), db.ListWithdrawalsForAgentParams{AgentID: id, OwnerID: owner})
	if err != nil {
		writeInternal(w, r, "list withdrawals", err)
		return
	}
	out := make([]Withdrawal, 0, len(rows))
	for _, row := range rows {
		out = append(out, withdrawalBody(row))
	}
	writeJSON(w, http.StatusOK, out)
}
