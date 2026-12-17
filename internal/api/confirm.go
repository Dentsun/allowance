package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/purchases"
)

// ConfirmPurchase is the owner's yes to a waiting purchase. It answers 202 with the purchase at once; the payment starts
// after the commit, in the background, and the owner reads its outcome from the purchase (ADR 0090). A body carries the
// owner's signature, which a wallet payment from an owner-held wallet needs and every other purchase refuses (ADR 0100).
func (s *server) ConfirmPurchase(w http.ResponseWriter, r *http.Request, id Id, _ ConfirmPurchaseParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, reasonRequestTooLarge)
		} else {
			writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		}
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		err = purchases.ConfirmIn(r.Context(), q, s.clock.Now(), owner, id)
	} else {
		var in ConfirmPurchaseJSONRequestBody
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !decodeJSON(w, r, &in) {
			return
		}
		if s.withdrawals == nil {
			writeError(w, http.StatusServiceUnavailable, reasonChainUnavailable)
			return
		}
		err = s.withdrawals.ConfirmSignedIn(r.Context(), q, s.clock.Now(), owner, id, in.ValidBefore, in.Signature)
	}
	if err != nil {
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
	case errors.Is(err, purchases.ErrSignatureRequired):
		writeError(w, http.StatusUnprocessableEntity, reasonSignatureRequired)
	case errors.Is(err, purchases.ErrSignatureNotExpected):
		writeError(w, http.StatusUnprocessableEntity, reasonSignatureNotExpected)
	case errors.Is(err, purchases.ErrSignatureInvalid):
		writeError(w, http.StatusUnprocessableEntity, reasonSignatureInvalid)
	case errors.Is(err, purchases.ErrChainUnavailable):
		writeError(w, http.StatusServiceUnavailable, reasonChainUnavailable)
	default:
		writeInternal(w, r, what, err)
	}
}

// GetPurchasePayment is the payment an owner-held wallet signs for a waiting purchase, as EIP-712 typed data (ADR 0100).
func (s *server) GetPurchasePayment(w http.ResponseWriter, r *http.Request, id Id) {
	if s.withdrawals == nil {
		writeError(w, http.StatusServiceUnavailable, reasonChainUnavailable)
		return
	}
	owner, _ := ownerFrom(r.Context())
	td, err := s.withdrawals.PaymentToSign(r.Context(), s.q(r), s.clock.Now(), owner, id)
	if err != nil {
		s.confirmFailed(w, r, "purchase payment", err)
		return
	}
	writeJSON(w, http.StatusOK, td)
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
