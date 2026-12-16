package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
)

// ConfirmPurchase is the owner's yes to a waiting purchase. It answers 202 with the purchase at once; the payment starts
// after the commit, in the background, and the owner reads its outcome from the purchase (ADR 0090).
func (s *server) ConfirmPurchase(w http.ResponseWriter, r *http.Request, id Id, _ ConfirmPurchaseParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	if err := purchases.ConfirmIn(r.Context(), q, s.clock.Now(), owner, id); err != nil {
		s.confirmFailed(w, r, "confirm purchase", err)
		return
	}
	row, err := q.GetPurchaseForOwner(r.Context(), db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		writeInternal(w, r, "confirm purchase: read", err)
		return
	}
	afterCommit(r.Context(), func(ctx context.Context) {
		if s.resumePayment == nil || !s.resumePayment(id) {
			// Shutting down: the purchase stays reserved and the reconciler expires it (ADR 0090).
			slog.WarnContext(ctx, "confirm purchase: no payment started", "purchase_id", id)
		}
	})
	writeJSON(w, http.StatusAccepted, purchaseBody(db.GetPurchaseRow(row)))
}

// RejectPurchase is the owner's no to a waiting purchase: it is declined and its reservation released.
func (s *server) RejectPurchase(w http.ResponseWriter, r *http.Request, id Id, _ RejectPurchaseParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	if err := purchases.RejectIn(r.Context(), q, s.clock.Now(), owner, id); err != nil {
		s.confirmFailed(w, r, "reject purchase", err)
		return
	}
	row, err := q.GetPurchaseForOwner(r.Context(), db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if err != nil {
		writeInternal(w, r, "reject purchase: read", err)
		return
	}
	writeJSON(w, http.StatusOK, purchaseBody(db.GetPurchaseRow(row)))
}

func (s *server) confirmFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case errors.Is(err, purchases.ErrNotWaiting):
		writeError(w, http.StatusConflict, reasonPurchaseNotWaiting)
	case errors.Is(err, purchases.ErrAgentNotActive):
		writeError(w, http.StatusConflict, reasonAgentNotActive)
	case errors.Is(err, wallet.ErrOwnerSigns):
		writeError(w, http.StatusConflict, reasonNotGatewayHeld)
	default:
		writeInternal(w, r, what, err)
	}
}

// confirmOf is the confirm setting as the API shows it: nil never asks, 0 always asks, N asks above N.
func confirmOf(above *int64) (ConfirmMode, *string) {
	switch {
	case above == nil:
		return Never, nil
	case *above == 0:
		return Always, nil
	}
	s := money.Format(*above)
	return Above, &s
}

// parseConfirm reads a confirm mode and its amount. given says the caller set the confirm setting at all; ok is false for
// an unknown mode, for confirm_above without confirm above, and for confirm above without a positive amount.
func parseConfirm(mode *ConfirmMode, above *string) (micros *int64, given, ok bool) {
	if mode == nil {
		return nil, false, above == nil
	}
	switch *mode {
	case Never, Always:
		if above != nil {
			return nil, true, false
		}
		if *mode == Always {
			micros = new(int64)
		}
		return micros, true, true
	case Above:
		if above == nil {
			return nil, true, false
		}
		n, err := money.Parse(*above)
		if err != nil || n <= 0 {
			return nil, true, false
		}
		return &n, true, true
	}
	return nil, true, false
}

func equalConfirm(a, b *int64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}
