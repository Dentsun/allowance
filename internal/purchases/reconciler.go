package purchases

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/reasons"
)

const (
	reconcileEvery  = 30 * time.Second
	reconcileAfter  = 10 * time.Second // a purchase younger than this is still with the call that made it
	reservedTimeout = 2 * time.Minute  // a reserved purchase this old will never be signed
)

// Reconciler settles the purchases that a crash, a timeout or a cancelled caller left open. It never sends a
// payment: it only reads the chain and writes the outcome.
type Reconciler struct{ s *Service }

// NewReconciler returns a Reconciler for s.
func NewReconciler(s *Service) *Reconciler { return &Reconciler{s} }

// Run calls Once every 30 seconds until ctx ends.
func (r *Reconciler) Run(ctx context.Context) {
	tick := time.NewTicker(reconcileEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := r.Once(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "reconciler: could not list open purchases", "error", err)
			}
		}
	}
}

// Once settles every open x402 purchase that is due, up to 100. A purchase that fails is logged and the rest go on.
func (r *Reconciler) Once(ctx context.Context) error {
	s := r.s
	rows, err := db.New(s.pool).ListDuePurchases(ctx, s.clock.Now().Add(-reconcileAfter))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.settleOne(ctx, db.GetPurchaseRow(row)); err != nil {
			slog.ErrorContext(ctx, "reconciler: could not settle a purchase", "purchase_id", row.ID, "error", err)
		}
	}
	return nil
}

func (r *Reconciler) settleOne(ctx context.Context, p db.GetPurchaseRow) error {
	s, now := r.s, r.s.clock.Now()
	if p.Status == "reserved" {
		if now.Sub(p.UpdatedAt) < reservedTimeout {
			return nil
		}
		return s.transition(ctx, p.ID, transition{from: "reserved", to: "expired", reason: string(reasons.PaymentExpired)})
	}
	pay := parseRaw(p.Raw).Payment
	if pay == nil {
		return errors.New("a paying purchase has no readable payment record") // Once logs it with the purchase ID
	}
	if now.Before(time.Unix(pay.ValidBefore, 0).Add(settleSlack)) {
		return nil
	}
	_, err := s.settle(ctx, p.ID, *pay, nil, false)
	return err
}
