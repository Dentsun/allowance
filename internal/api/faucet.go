package api

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/wallet"
)

// Faucet is the testnet faucet (ADR 0055): what each new agent is granted, and the most grants a UTC day may make.
type Faucet struct {
	GrantMicro int64
	PerDay     int32
}

// grantFaucet writes a pending grant for a new agent in its creation transaction while the UTC day's count is under the
// cap; the reconciler sends it. The count is raised by a conditional update, so concurrent creations never pass the cap.
// A day at its cap grants nothing, and the agent is created all the same.
func (s *server) grantFaucet(ctx context.Context, q *db.Queries, agentID uuid.UUID) error {
	now := s.clock.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if err := q.EnsureFaucetDay(ctx, day); err != nil {
		return err
	}
	n, err := q.TakeFaucetSlot(ctx, db.TakeFaucetSlotParams{UsageDate: day, Cap: s.faucet.PerDay})
	if err != nil || n == 0 {
		return err
	}
	// Made here, not by the database, because the nonce derives from it.
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	nonce := wallet.Nonce(id)
	return q.InsertFaucetGrant(ctx, db.InsertFaucetGrantParams{
		ID: id, AgentID: agentID, AmountMicro: s.faucet.GrantMicro, Nonce: nonce[:], UsageDate: day, CreatedAt: now,
	})
}
