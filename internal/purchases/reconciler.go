package purchases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/reasons"
)

const (
	reconcileEvery  = 30 * time.Second
	reconcileAfter  = 10 * time.Second // a purchase younger than this is still with the call that made it
	reservedTimeout = 2 * time.Minute  // a reserved purchase this old will never be signed

	// refundWindow is how long after its approval a purchase is still read for a refund (ADR 0046).
	refundWindow = 7 * 24 * time.Hour
)

// Reconciler settles the purchases that a crash, a timeout or a cancelled caller left open. It never sends a new
// payment: for x402 it reads the chain, and for a card checkout it replays the complete call that was already sent,
// with the same key and a token that has expired, so it can only find an authorization that already happened.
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
				slog.ErrorContext(ctx, "reconciler: could not list open purchases, withdrawals or faucet grants", "error", err)
			}
		}
	}
}

// Once settles every open purchase that is due, x402 and checkout alike, paging through all of them (ADR 0068), and
// up to 100 open withdrawals and 100 open faucet grants that are due. One that fails is logged and the rest go on; a
// failure to list one kind does not skip the others.
func (r *Reconciler) Once(ctx context.Context) error {
	return errors.Join(r.settlePurchases(ctx), r.expireConfirmations(ctx), r.settleWithdrawals(ctx), r.settleFaucet(ctx))
}

// dueBatch is ListDuePurchases' limit.
const dueBatch = 100

func (r *Reconciler) settlePurchases(ctx context.Context) error {
	s := r.s
	now := s.clock.Now()
	arg := db.ListDuePurchasesParams{UpdatedBefore: now.Add(-reconcileAfter), TokenExpiredBefore: now.Add(-checkoutSettleSlack)}
	for {
		rows, err := db.New(s.pool).ListDuePurchases(ctx, arg)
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
		if len(rows) < dueBatch {
			return nil
		}
		last := rows[len(rows)-1]
		arg.AfterUpdatedAt, arg.AfterID = last.UpdatedAt, last.ID
	}
}

func (r *Reconciler) settleOne(ctx context.Context, p db.GetPurchaseRow) error {
	s, now := r.s, r.s.clock.Now()
	if p.Status == "reserved" {
		if now.Sub(p.UpdatedAt) < reservedTimeout {
			return nil
		}
		return s.transition(ctx, p.ID, transition{from: "reserved", to: "expired", reason: string(reasons.PaymentExpired)})
	}
	if p.Rail == "checkout" {
		return r.settleCheckout(ctx, p)
	}
	st := parseRaw(p.Raw)
	pay := st.Payment
	if pay == nil {
		return errors.New("a paying purchase has no readable payment record") // Once logs it with the purchase ID
	}
	if now.Before(time.Unix(pay.ValidBefore, 0).Add(settleSlack)) {
		return nil
	}
	_, err := s.settle(ctx, p.ID, *pay, storedReply(st), false)
	return err
}

// settleCheckout replays complete for a paying card checkout, which ListDuePurchases returns once its token has been
// expired for a minute, and settles by the answer as after the caller's retry (ADR 0036). Several purchases may target
// one session, and a session read carries no order, so only the shop's answer to this purchase's own key decides. A
// replay that stays unclear moves the purchase to the back of the queue, so it never holds up the others.
func (r *Reconciler) settleCheckout(ctx context.Context, p db.GetPurchaseRow) error {
	s := r.s
	rec := parseRaw(p.Raw).Checkout
	if rec == nil {
		return errors.New("a paying checkout purchase has no readable checkout record") // Once logs it with the purchase ID
	}
	sealed, err := db.New(s.pool).GetPurchaseSignedPayment(ctx, p.ID)
	if err != nil {
		return err
	}
	token, err := s.sealer.Open(sealed, []byte("purchases:"+p.ID.String()))
	if err != nil {
		return err
	}
	reply, callErr := s.complete(ctx, *rec, p.ID, string(token))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	o := classifyComplete(reply, callErr, false)
	if o.kind == completeUnclear {
		return db.New(s.pool).TouchPayingPurchase(ctx, db.TouchPayingPurchaseParams{ID: p.ID, UpdatedAt: s.clock.Now()})
	}
	// A code 14 this late is never a card still opening: the token came after onboarding and has been dead a minute.
	_, err = s.settleCheckout(ctx, p.ID, *rec, o, nil, "reconciler")
	return err
}

// RunRefunds calls CheckRefunds every interval until ctx ends, starting with one pass at once.
func (r *Reconciler) RunRefunds(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := r.CheckRefunds(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "reconciler: could not list card purchases to check for refunds", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// CheckRefunds reads the shop's order of every card purchase approved in the last 7 days. An order the shop says is
// refunded moves its purchase from approved to refunded and releases the reservation and its day's share of the daily
// counter, in one transaction that only the first pass wins (ADR 0046). The gateway moves no money: it returns through
// the issuer. A shop that does not answer leaves its purchases as they are for the next pass.
func (r *Reconciler) CheckRefunds(ctx context.Context) error {
	s := r.s
	rows, err := db.New(s.pool).ListRefundCandidates(ctx, s.clock.Now().Add(-refundWindow))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.refundOne(ctx, row); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "reconciler: could not check a purchase for a refund", "purchase_id", row.ID, "error", err)
		}
	}
	return nil
}

func (r *Reconciler) refundOne(ctx context.Context, c db.ListRefundCandidatesRow) error {
	s := r.s
	reply, err := s.call(ctx, request{method: http.MethodGet, url: c.Origin + "/v1/orders/" + url.PathEscape(c.OrderID)}, "", firstCallTimeout)
	if err != nil {
		return err
	}
	if reply.status != http.StatusOK {
		return fmt.Errorf("the shop answered %d", reply.status) // the status only: the body is the shop's text
	}
	var order struct{ ID, Status string }
	if json.Unmarshal(reply.body, &order) != nil || order.ID != c.OrderID || order.Status != "refunded" {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"refund": map[string]string{"seen_at": s.clock.Now().UTC().Format(time.RFC3339)}})
	if err != nil {
		return err
	}
	// FinishPurchase writes every column it names, so the ref and the order go back in as they were.
	return s.transition(ctx, c.ID, transition{from: "approved", to: "refunded", ref: c.PaymentRef, order: c.OrderID, refund: true, raw: raw})
}
