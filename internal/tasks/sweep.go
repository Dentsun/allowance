package tasks

import (
	"context"
	"log/slog"
	"time"

	"github.com/Dentsun/allowance/internal/db"
)

// RunSweep sweeps once at start, so a gateway restarted more often than `every` still sweeps, and then every `every`
// until ctx ends.
func RunSweep(ctx context.Context, q db.DBTX, s *Service, every time.Duration) {
	sweep := func() {
		if _, err := s.Sweep(ctx, db.New(q)); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "task sweep failed", "error", err)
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
