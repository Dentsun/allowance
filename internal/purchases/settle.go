package purchases

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// paidReply is what the second request, the one that carried the payment, produced.
type paidReply struct {
	status      int // 0 when no reply came
	reason      reasons.Reason
	transaction string // set only for a reply that confirms the payment
	response    *SellerResponse
}

func newPaidReply(r sellerReply, callErr error) *paidReply {
	if callErr != nil {
		return &paidReply{reason: reasons.FromTransport(callErr)}
	}
	resp := r.response()
	p := &paidReply{status: r.status, response: &resp}
	if r.status >= http.StatusBadRequest {
		p.reason = reasons.FromHTTPStatus(r.status)
	}
	if p.ok() {
		if st, err := x402.ParseSettlement(r.header.Get(x402.HeaderResponse)); err == nil && st.Success && txHash(st.Transaction) {
			p.transaction = st.Transaction
		}
	}
	return p
}

func (p *paidReply) ok() bool        { return p != nil && p.status >= 200 && p.status < 300 }
func (p *paidReply) confirmed() bool { return p != nil && p.transaction != "" }

// detail is the raw detail a settlement adds to the purchase.
func (p *paidReply) detail(by string) ([]byte, error) {
	d := map[string]any{"settlement": settlementDetail{ResolvedBy: by}}
	if p != nil {
		d["settlement"] = settlementDetail{ResolvedBy: by, ReplyStatus: p.status, ReplyReason: p.reason}
		if p.response != nil {
			d["seller_response"] = p.response
		}
	}
	return json.Marshal(d)
}

// storeReply writes the seller's reply onto a purchase still paying, before settlement, so a fault in the settle write
// cannot lose it (ADR 0068). It makes up to three attempts, each bounded by dbTimeout. Like transition, it ignores the
// caller's cancellation: the reply arrived for a signed payment and must be kept whether or not anyone still waits. A
// purchase no longer paying matches nothing, because another settler finished it; that is not an error.
func (s *Service) storeReply(ctx context.Context, id uuid.UUID, rep *paidReply) error {
	raw, err := rep.detail("")
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		err = s.storeReplyOnce(ctx, id, raw)
		if err == nil || attempt == 3 {
			return err
		}
		time.Sleep(s.PollEvery)
	}
}

func (s *Service) storeReplyOnce(ctx context.Context, id uuid.UUID, raw []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	_, err := db.New(s.pool).StorePurchaseReply(ctx, db.StorePurchaseReplyParams{ID: id, Raw: raw})
	return err
}

// storedReply rebuilds the reply that storeReply wrote, or nil when there is none. It carries no transaction, so a
// settler that uses it still reads the token (ADR 0018).
func storedReply(st stored) *paidReply {
	if st.Settlement == nil || (st.Settlement.ReplyStatus == 0 && st.Settlement.ReplyReason == "") {
		return nil
	}
	return &paidReply{status: st.Settlement.ReplyStatus, reason: st.Settlement.ReplyReason, response: st.SellerResponse}
}

// transition is one compare-and-set status change, with the reservation settled in the same transaction.
type transition struct {
	from, to, reason, ref string
	order                 string // the shop's order ID, for a card checkout
	commit                bool   // commit the reservation (the money moved) rather than release it
	refund                bool   // release a committed reservation, because the shop refunded it
	raw                   []byte
}

// transition applies t if the purchase still has the status t starts from, and reports nothing otherwise: another
// settler won, and the caller reads the row. It ignores the caller's cancellation, because after the payment is
// signed the outcome must be written whether or not anyone is still waiting.
func (s *Service) transition(ctx context.Context, id uuid.UUID, t transition) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if applied, err := transitionIn(ctx, db.New(tx), s.clock.Now(), id, t); !applied || err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// transitionIn is transition on the caller's queries, so the change can share a transaction with the caller's own
// writes. It reports whether t applied: false means another settler moved the purchase first.
func transitionIn(ctx context.Context, q *db.Queries, now time.Time, id uuid.UUID, t transition) (bool, error) {
	if t.raw == nil {
		t.raw = []byte("{}")
	}
	p, err := q.FinishPurchase(ctx, db.FinishPurchaseParams{
		ID: id, OldStatus: t.from, NewStatus: t.to, Reason: t.reason, PaymentRef: t.ref, OrderID: t.order, Raw: t.raw, UpdatedAt: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case t.commit:
		_, err = budget.CommitIn(ctx, q, id)
	case t.refund:
		_, err = budget.RefundIn(ctx, q, id)
	default:
		_, err = budget.ReleaseIn(ctx, q, id)
	}
	if err != nil {
		return false, err
	}
	return true, events.Record(ctx, q, now, p)
}

// settle ends a purchase that is paying. A reply that confirms the payment approves it. Anything else, or no
// reply at all, is settled by asking the token whether the authorization was spent: spent means the money moved,
// unspent after the window means it never will, and unspent inside it means wait. wait is false for the
// reconciler, which only comes after the window and never loops. A chain that cannot answer leaves the purchase
// paying. Whoever loses the compare-and-set reads the winner's row.
func (s *Service) settle(ctx context.Context, id uuid.UUID, pay payment, rep *paidReply, wait bool) (Result, error) {
	by := "caller"
	if !wait {
		by = "reconciler"
	}
	raw, err := rep.detail(by)
	if err != nil {
		return Result{}, err
	}
	if rep.confirmed() {
		s.chain.Invalidate(pay.From) // the balance dropped: drop the cached one before the reservation commits
		if err := s.transition(ctx, id, transition{from: "paying", to: "approved", ref: rep.transaction, commit: true, raw: raw}); err != nil {
			return Result{}, err
		}
		return s.result(ctx, id)
	}
	for {
		used, err := s.authorizationUsed(ctx, pay.From, id)
		if ctx.Err() != nil {
			return s.result(ctx, id)
		}
		if err != nil {
			slog.WarnContext(ctx, "pay: authorization state unreadable; the purchase stays paying", "purchase_id", id, "error", err)
			return s.result(ctx, id)
		}
		switch {
		case used:
			s.chain.Invalidate(pay.From)
			to := "paid_no_delivery"
			if rep.ok() {
				to = "approved"
			}
			err = s.transition(ctx, id, transition{from: "paying", to: to, reason: reasonFor(to), commit: true, raw: raw})
		case !s.clock.Now().Before(time.Unix(pay.ValidBefore, 0).Add(settleSlack)):
			err = s.transition(ctx, id, transition{from: "paying", to: "expired", reason: string(reasons.PaymentExpired), raw: raw})
		case wait:
			select {
			case <-ctx.Done():
			case <-time.After(s.PollEvery):
			}
			continue
		default:
			return s.result(ctx, id)
		}
		if err != nil {
			return Result{}, err
		}
		return s.result(ctx, id)
	}
}

func reasonFor(status string) string {
	if status == "paid_no_delivery" {
		return string(reasons.SellerError)
	}
	return ""
}

func (s *Service) authorizationUsed(ctx context.Context, from string, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return s.chain.AuthorizationUsed(ctx, from, wallet.Nonce(id))
}
