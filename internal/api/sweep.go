package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
)

// IdempotencyRetention is how long a stored reply can be replayed. A reply can hold an agent key, so it is not
// kept for ever; a key used again after this long is a new request (ADR 0026).
const IdempotencyRetention = 24 * time.Hour

// SweepIdempotency deletes stored replies older than IdempotencyRetention and returns how many. A request still
// in flight holds an uncommitted row, which the delete cannot see.
// shortcut: the delete scans idempotency by created_at with no index, add one when the table grows.
func SweepIdempotency(ctx context.Context, q db.DBTX, clk clock.Clock) (int64, error) {
	return db.New(q).DeleteIdempotencyBefore(ctx, clk.Now().Add(-IdempotencyRetention))
}

// RunIdempotencySweep sweeps once at start, so a gateway restarted more often than `every` still sweeps, and then
// every `every` until ctx ends.
func RunIdempotencySweep(ctx context.Context, q db.DBTX, clk clock.Clock, every time.Duration) {
	sweep := func() {
		if _, err := SweepIdempotency(ctx, q, clk); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "idempotency sweep failed", "error", err)
		}
	}
	sweep()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}
