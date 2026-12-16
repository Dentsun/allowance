package purchases

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/wallet"
)

// ErrWithdrawalsOff means the gateway has no relayer: no key is set and the chain is not Anvil (ADR 0045).
var ErrWithdrawalsOff = errors.New("purchases: withdrawals are not available on this gateway")

const (
	// withdrawalWindow is how long a signed withdrawal stays valid. One unused past it plus settleSlack never lands.
	withdrawalWindow = 5 * time.Minute
	submitTimeout    = 15 * time.Second
)

// Withdraw records a pending withdrawal of amountMicro from the agent's wallet to to, or declines it when the wallet
// balance less open reservations and pending withdrawals is below it (P2). The caller holds the agent row lock in q's
// transaction and calls SubmitWithdrawal once that has committed: a send before the commit could move money for a
// row that then rolls back. A withdrawal does not count against the daily limit. An owner-held wallet is refused with
// wallet.ErrOwnerSigns before anything is checked or recorded: the gateway cannot sign for it (ADR 0099).
func (s *Service) Withdraw(ctx context.Context, q *db.Queries, agent db.Agent, to common.Address, amountMicro int64, idempotencyKey string) (db.Withdrawal, *budget.Decline, error) {
	if s.relayer == nil {
		return db.Withdrawal{}, nil, ErrWithdrawalsOff
	}
	if agent.WalletCustody == agents.CustodyOwner {
		return db.Withdrawal{}, nil, wallet.ErrOwnerSigns
	}
	if amountMicro <= 0 || to == (common.Address{}) || idempotencyKey == "" {
		return db.Withdrawal{}, nil, ErrInvalidInput
	}
	d, err := s.budget.CheckWalletFunds(ctx, q, agent, amountMicro)
	if err != nil || d != nil {
		return db.Withdrawal{}, d, err
	}
	// The ID is made here, not by the database, because the nonce derives from it.
	id, err := uuid.NewV7()
	if err != nil {
		return db.Withdrawal{}, nil, err
	}
	nonce := wallet.Nonce(id)
	now := s.clock.Now()
	w, err := q.InsertWithdrawal(ctx, db.InsertWithdrawalParams{
		ID: id, AgentID: agent.ID, ToAddress: to.Hex(), AmountMicro: amountMicro, Nonce: nonce[:], IdempotencyKey: idempotencyKey,
		// Whole seconds, so the authorization rebuilt from the row is the one that was signed.
		ValidBefore: now.Add(withdrawalWindow).Truncate(time.Second), UpdatedAt: now,
	})
	return w, nil, err
}

// SubmitWithdrawal signs a pending withdrawal with the agent's wallet key and hands it to the relayer, which pays the
// gas. It ignores the caller's cancellation and bounds itself. A relay that fails leaves the row pending: the transfer
// may have landed, so only the reconciler, reading the token, decides. Nothing is ever sent under a new nonce.
func (s *Service) SubmitWithdrawal(ctx context.Context, id uuid.UUID) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), submitTimeout)
	defer cancel()
	if s.relayer == nil {
		return ErrWithdrawalsOff
	}
	q := db.New(s.pool)
	w, err := q.GetWithdrawalToSubmit(ctx, id)
	if err != nil {
		return err
	}
	if w.Status != "pending" {
		return nil
	}
	a := wallet.Authorization{
		From: common.HexToAddress(w.WalletAddress), To: common.HexToAddress(w.ToAddress), Value: w.AmountMicro,
		ValidBefore: uint64(w.ValidBefore.Unix()), //nolint:gosec // a stored time after 1970
	}
	copy(a.Nonce[:], w.Nonce)
	sig, err := s.chain.SignAuthorization(ctx, wallet.KeyRef(w.WalletKeyRef), a)
	if err != nil {
		slog.ErrorContext(ctx, "withdrawal: could not sign; the reconciler fails it after its window", "withdrawal_id", id, "error", err)
		return err
	}
	hash, err := s.relayer.Relay(ctx, a, sig)
	if err != nil {
		slog.WarnContext(ctx, "withdrawal: relay failed; the reconciler settles it by the token", "withdrawal_id", id, "error", err)
		return err
	}
	_, err = q.MarkWithdrawalSubmitted(ctx, db.MarkWithdrawalSubmittedParams{ID: id, TxHash: hash.Hex(), UpdatedAt: s.clock.Now()})
	return err
}

// settleWithdrawals settles the open withdrawals no request has touched for reconcileAfter. A spent authorization is
// confirmed; an unspent one past its window is failed, which frees its amount; anything else waits. One that cannot
// be read is logged and the rest go on.
func (r *Reconciler) settleWithdrawals(ctx context.Context) error {
	s := r.s
	rows, err := db.New(s.pool).ListOpenWithdrawals(ctx, s.clock.Now().Add(-reconcileAfter))
	if err != nil {
		return err
	}
	for _, w := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.settleWithdrawal(ctx, w); err != nil {
			slog.ErrorContext(ctx, "reconciler: could not settle a withdrawal", "withdrawal_id", w.ID, "error", err)
		}
	}
	return nil
}

func (r *Reconciler) settleWithdrawal(ctx context.Context, w db.ListOpenWithdrawalsRow) error {
	s := r.s
	var nonce [32]byte
	copy(nonce[:], w.Nonce)
	readCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	used, err := s.chain.AuthorizationUsed(readCtx, w.WalletAddress, nonce)
	cancel()
	if err != nil {
		return err
	}
	var status string
	switch {
	case used:
		// The balance dropped: drop the cached one before the withdrawal stops counting against it (ADR 0015).
		s.chain.Invalidate(w.WalletAddress)
		status = "confirmed"
	case !s.clock.Now().Before(w.ValidBefore.Add(settleSlack)):
		status = "failed"
	default:
		return nil
	}
	_, err = db.New(s.pool).FinishWithdrawal(ctx, db.FinishWithdrawalParams{ID: w.ID, Status: status, UpdatedAt: s.clock.Now()})
	return err
}
