// Package events writes the event of a purchase change in the transaction of the change itself, so no change is
// without its event and no event is without its change (ADR 0083). The same event is an activity row, which is how it
// reaches the activity stream (ADR 0041).
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/tasks"
)

// Event types, one for each purchase status an owner's app hears about.
const (
	TypeAwaitingConfirmation = "purchase.awaiting_confirmation"
	TypeApproved             = "purchase.approved"
	TypeDeclined             = "purchase.declined"
	TypeExpired              = "purchase.expired"
	TypePaidNoDelivery       = "purchase.paid_no_delivery"
	TypeRefunded             = "purchase.refunded"
)

var typeOfStatus = map[string]string{
	"awaiting_confirmation": TypeAwaitingConfirmation,
	"approved":              TypeApproved,
	"declined":              TypeDeclined,
	"expired":               TypeExpired,
	"paid_no_delivery":      TypePaidNoDelivery,
	"refunded":              TypeRefunded,
}

// Record writes the event for the purchase's current status and its activity row. Call it last in the transaction that
// changed the purchase, on that transaction's queries. now is the gateway's clock.
func Record(ctx context.Context, q *db.Queries, now time.Time, p db.Purchase) error {
	typ, ok := typeOfStatus[p.Status]
	if !ok {
		return fmt.Errorf("events: a purchase in status %q has no event", p.Status)
	}
	payload, err := Payload(p)
	if err != nil {
		return err
	}
	n, err := q.InsertEvent(ctx, db.InsertEventParams{PurchaseID: p.ID, Type: typ, Payload: payload, CreatedAt: now})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("events: %d events written for purchase %s, want 1", n, p.ID)
	}
	return tasks.Record(ctx, q, tasks.Entry{AgentID: p.AgentID, TaskID: p.TaskID, Kind: tasks.KindPurchase,
		Input: map[string]any{"event": typ, "purchase_id": p.ID}, Output: json.RawMessage(payload)})
}

type decline struct {
	Rule    string           `json:"rule"`
	Subject string           `json:"subject,omitempty"`
	Values  map[string]int64 `json:"values"`
}

// purchase is the part of a purchase an event carries. It reads nothing from the purchase's raw detail but the
// declining rule: the rest holds the seller's reply, which can echo the request body and the owner's delivery address.
type purchase struct {
	ID         uuid.UUID  `json:"id"`
	AgentID    uuid.UUID  `json:"agent_id"`
	TaskID     *uuid.UUID `json:"task_id"`
	SellerHost string     `json:"seller_host"`
	Rail       string     `json:"rail"`
	Source     string     `json:"source"`
	Amount     string     `json:"amount"`
	Currency   string     `json:"currency"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	Decline    *decline   `json:"decline,omitempty"`
	PaymentRef string     `json:"payment_ref"`
	OrderID    string     `json:"order_id"`
	ConfirmBy  *time.Time `json:"confirm_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// Payload is the JSON of the purchase as an event reports it.
func Payload(p db.Purchase) (json.RawMessage, error) {
	var raw struct {
		Decline *decline `json:"decline"`
	}
	if err := json.Unmarshal(p.Raw, &raw); err != nil {
		return nil, fmt.Errorf("events: purchase %s has unreadable detail: %w", p.ID, err)
	}
	var confirmBy *time.Time
	if p.ConfirmBy != nil {
		at := p.ConfirmBy.UTC()
		confirmBy = &at
	}
	return json.Marshal(purchase{
		ID: p.ID, AgentID: p.AgentID, TaskID: p.TaskID, SellerHost: p.SellerHost, Rail: p.Rail, Source: p.Source,
		Amount: money.Format(p.AmountMicro), Currency: p.Currency, Status: p.Status, Reason: p.Reason, Decline: raw.Decline,
		PaymentRef: p.PaymentRef, OrderID: p.OrderID, ConfirmBy: confirmBy, CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	})
}
