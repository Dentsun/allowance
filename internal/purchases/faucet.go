package purchases

import (
	"context"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/wallet"
)

// Why a faucet grant failed. Either way its day's slot is given back.
const (
	grantPoolEmpty = "pool_empty" // the pool held less than the grant, or the gateway has no pool key or relayer
	grantExpired   = "expired"    // signed and handed to the relayer, but never landed inside its window
)

// settleFaucet sends the pending faucet grants and settles the sent ones (ADR 0055). The pool's balance is read once,
// fresh, at the first pending grant, and each grant this pass sends is taken off it, so a cached read never lets two
// grants share the same money. One grant that fails is logged and the rest go on.
func (r *Reconciler) settleFaucet(ctx context.Context) error {
	rows, err := db.New(r.s.pool).ListOpenFaucetGrants(ctx)
	if err != nil {
		return err
	}
	available := int64(-1) // not read yet
	for _, g := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if g.Status == "sent" {
			err = r.settleGrant(ctx, g)
		} else {
			err = r.sendGrant(ctx, g, &available)
		}
		if err != nil {
			slog.ErrorContext(ctx, "reconciler: could not send or settle a faucet grant", "grant_id", g.ID, "error", err)
		}
	}
	return nil
}

// sendGrant signs the grant's transfer from the pool, claims the grant as sent and hands the transfer to the relayer.
// The claim comes before the relay, and a relay that fails leaves the grant sent with no hash: the transfer may have
// landed, so only settleGrant, reading the token, decides. Nothing is ever sent twice or under a new nonce.
func (r *Reconciler) sendGrant(ctx context.Context, g db.ListOpenFaucetGrantsRow, available *int64) error {
	s := r.s
	if s.faucet == nil || s.relayer == nil {
		return r.failGrant(ctx, g, grantPoolEmpty)
	}
	if *available < 0 {
		pool := s.faucetPool.Hex()
		s.faucet.Invalidate(pool)
		readCtx, cancel := context.WithTimeout(ctx, dbTimeout)
		balance, err := s.faucet.Balance(readCtx, pool)
		cancel()
		if err != nil {
			return err
		}
		*available = balance
	}
	if *available < g.AmountMicro {
		return r.failGrant(ctx, g, grantPoolEmpty)
	}
	// Whole seconds, so the window stored is the one that was signed.
	validBefore := s.clock.Now().Add(withdrawalWindow).Truncate(time.Second)
	a := wallet.Authorization{
		From: s.faucetPool, To: common.HexToAddress(g.WalletAddress), Value: g.AmountMicro,
		ValidBefore: uint64(validBefore.Unix()), //nolint:gosec // a time after 1970
	}
	copy(a.Nonce[:], g.Nonce)
	sendCtx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()
	sig, err := s.faucet.SignAuthorization(sendCtx, "", a)
	if err != nil {
		return err
	}
	q := db.New(s.pool)
	if n, err := q.MarkFaucetGrantSent(ctx, db.MarkFaucetGrantSentParams{ID: g.ID, ValidBefore: &validBefore, UpdatedAt: s.clock.Now()}); err != nil || n == 0 {
		return err
	}
	*available -= g.AmountMicro
	hash, err := s.relayer.Relay(sendCtx, a, sig)
	if err != nil {
		return err
	}
	return q.SetFaucetGrantTxHash(ctx, db.SetFaucetGrantTxHashParams{ID: g.ID, TxHash: hash.Hex(), UpdatedAt: s.clock.Now()})
}

// settleGrant confirms a sent grant whose authorization the token has spent, and fails one past its window that it
// has not. Without a pool key the pool's address is unknown, so the grant waits for the key to come back.
func (r *Reconciler) settleGrant(ctx context.Context, g db.ListOpenFaucetGrantsRow) error {
	s := r.s
	if s.faucet == nil {
		return nil
	}
	var nonce [32]byte
	copy(nonce[:], g.Nonce)
	readCtx, cancel := context.WithTimeout(ctx, dbTimeout)
	used, err := s.faucet.AuthorizationUsed(readCtx, s.faucetPool.Hex(), nonce)
	cancel()
	switch {
	case err != nil:
		return err
	case used:
		// The agent's balance rose: drop its cached one (ADR 0015).
		s.chain.Invalidate(g.WalletAddress)
		_, err = db.New(s.pool).ConfirmFaucetGrant(ctx, db.ConfirmFaucetGrantParams{ID: g.ID, UpdatedAt: s.clock.Now()})
		return err
	case g.ValidBefore != nil && !s.clock.Now().Before(g.ValidBefore.Add(settleSlack)):
		return r.failGrant(ctx, g, grantExpired)
	}
	return nil
}

// failGrant fails the grant and gives its day's slot back in one statement, only if this call moved it.
func (r *Reconciler) failGrant(ctx context.Context, g db.ListOpenFaucetGrantsRow, reason string) error {
	_, err := db.New(r.s.pool).FailFaucetGrant(ctx, db.FailFaucetGrantParams{ID: g.ID, Reason: reason, UpdatedAt: r.s.clock.Now()})
	return err
}
