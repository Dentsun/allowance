package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/purchases"
)

const (
	defaultPurchaseLimit = 50
	maxPurchaseLimit     = 100
)

// purchaseBody maps a stored purchase to the reply. The row type has no signed_payment, so the sealed payment
// cannot reach a reply by accident.
func purchaseBody(p db.GetPurchaseRow) Purchase {
	body := Purchase{
		Id: p.ID, AgentId: p.AgentID, SellerHost: p.SellerHost, Rail: PurchaseRail(p.Rail), Source: PurchaseSource(p.Source),
		Amount: money.Format(p.AmountMicro), Currency: p.Currency, Status: PurchaseStatus(p.Status), Reason: p.Reason,
		PaymentRef: p.PaymentRef, Values: map[string]int64{}, Detail: json.RawMessage(p.Raw),
		CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	}
	if p.ConfirmBy != nil {
		by := p.ConfirmBy.UTC()
		body.ConfirmBy = &by
	}
	if d := purchases.DeclineOf(p.Raw); d != nil {
		body.Rule, body.Subject = d.Rule, d.Subject
		if d.Values != nil {
			body.Values = d.Values
		}
	}
	return body
}

// ListAgentPurchases returns one of the owner's agents' purchases, newest first.
func (s *server) ListAgentPurchases(w http.ResponseWriter, r *http.Request, id Id, params ListAgentPurchasesParams) {
	limit := defaultPurchaseLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 || limit > maxPurchaseLimit {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	var status *string
	if params.Status != nil {
		if !params.Status.Valid() {
			writeError(w, http.StatusBadRequest, reasonInvalidRequest)
			return
		}
		status = (*string)(params.Status)
	}
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListPurchasesForAgent(r.Context(), db.ListPurchasesForAgentParams{AgentID: id, OwnerID: owner, Status: status, RowLimit: int32(limit)}) //nolint:gosec // limit is 1 to 100
	if err != nil {
		writeInternal(w, r, "list purchases", err)
		return
	}
	out := make([]Purchase, 0, len(rows))
	for _, row := range rows {
		out = append(out, purchaseBody(db.GetPurchaseRow(row)))
	}
	writeJSON(w, http.StatusOK, out)
}

// GetPurchase returns one purchase of the owner's, with the decision detail.
func (s *server) GetPurchase(w http.ResponseWriter, r *http.Request, id Id) {
	owner, _ := ownerFrom(r.Context())
	row, err := s.q(r).GetPurchaseForOwner(r.Context(), db.GetPurchaseForOwnerParams{ID: id, OwnerID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, reasonNotFound)
		return
	}
	if err != nil {
		writeInternal(w, r, "get purchase", err)
		return
	}
	writeJSON(w, http.StatusOK, purchaseBody(db.GetPurchaseRow(row)))
}
