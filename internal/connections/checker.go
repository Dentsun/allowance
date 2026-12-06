package connections

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/wallet"
)

// checkTimeout bounds one connection's check, so a stuck issuer holds up the others for no longer than this.
const checkTimeout = 10 * time.Second

// Checker re-runs Verify, with a fresh token, on every active connection.
type Checker struct {
	q       db.DBTX
	secrets wallet.Keystore
	issuers map[string]issuer.Verifier
	clock   clock.Clock
	every   time.Duration
}

// NewChecker returns a Checker. A connection whose issuer is not in issuers is left alone.
func NewChecker(q db.DBTX, secrets wallet.Keystore, issuers map[string]issuer.Verifier, clk clock.Clock, every time.Duration) *Checker {
	return &Checker{q: q, secrets: secrets, issuers: issuers, clock: clk, every: every}
}

// Run checks once at start, so a gateway restarted more often than the interval still checks, then every interval
// until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	c.once(ctx)
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.once(ctx)
		}
	}
}

func (c *Checker) once(ctx context.Context) {
	if err := c.Once(ctx); err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "issuer check: could not list the connections", "error", err)
	}
}

// Once checks every active connection one after the other (shortcut: sequential, so one slow issuer delays the
// rest by up to the timeout each; move to a bounded pool when owners number in the hundreds). A pass or a rejection
// is recorded in checked_at; an outage changes nothing, because it says nothing about the pair.
func (c *Checker) Once(ctx context.Context) error {
	q := db.New(c.q)
	rows, err := q.ListActiveIssuerConnections(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.check(ctx, q, row)
	}
	return nil
}

func (c *Checker) check(ctx context.Context, q *db.Queries, row db.IssuerConnection) {
	v, ok := c.issuers[row.Issuer]
	if !ok {
		return
	}
	conn, err := Open(c.secrets, row)
	if err != nil {
		slog.ErrorContext(ctx, "issuer check: cannot open the secret", "connection", row.ID, "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	_, err = v.Verify(ctx, conn)
	now := c.clock.Now()
	switch {
	case err == nil:
		err = q.MarkIssuerConnectionChecked(ctx, db.MarkIssuerConnectionCheckedParams{ID: row.ID, CheckedAt: &now, SecretEnc: row.SecretEnc})
	case errors.Is(err, issuer.ErrBroken), errors.Is(err, issuer.ErrMissingScope):
		slog.WarnContext(ctx, "issuer check: the issuer rejected the connection", "connection", row.ID, "issuer", row.Issuer, "error", err)
		err = q.MarkIssuerConnectionBroken(ctx, db.MarkIssuerConnectionBrokenParams{ID: row.ID, CheckedAt: &now, SecretEnc: row.SecretEnc})
	default:
		slog.WarnContext(ctx, "issuer check: no answer, status unchanged", "connection", row.ID, "issuer", row.Issuer, "error", err)
		return
	}
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "issuer check: could not record the result", "connection", row.ID, "error", err)
	}
}
