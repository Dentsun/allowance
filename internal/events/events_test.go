package events

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
)

func TestPayload_B26_CarriesTheDecliningRuleAndNoSellerReply(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	p := db.Purchase{
		ID: uuid.New(), AgentID: uuid.New(), SellerHost: "shop.example", Rail: "x402", Source: "wallet", AmountMicro: 1_500_000, Currency: "USDC",
		Status: "declined", Reason: "limit_exceeded", CreatedAt: at, UpdatedAt: at,
		Raw: []byte(`{"decline":{"reason":"limit_exceeded","rule":"per_purchase_cap","values":{"amount_micro":1500000,"cap_micro":1000000}},
			"seller_response":{"status":500,"body":"echo of the delivery address"},"settlement":{"reply_status":500},"checkout":{"origin":"https://shop.example"}}`),
		SignedPayment: []byte("sealed"),
	}
	raw, err := Payload(p)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	d, _ := got["decline"].(map[string]any)
	if got["amount"] != "1.50" || got["status"] != "declined" || got["reason"] != "limit_exceeded" || d["rule"] != "per_purchase_cap" {
		t.Fatalf("payload = %s", raw)
	}
	for _, leak := range []string{"echo", "seller_response", "settlement", "checkout", "sealed", "signed"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the payload carries %q: %s", leak, raw)
		}
	}
}

// B25: the waiting event says when the wait runs out, and an event of a purchase that never waited has no such field.
func TestPayload_B25_CarriesTheConfirmDeadlineOnlyWhenSet(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	by := at.Add(15 * time.Minute)
	p := db.Purchase{ID: uuid.New(), AgentID: uuid.New(), Status: "awaiting_confirmation", CreatedAt: at, UpdatedAt: at, Raw: []byte(`{}`), ConfirmBy: &by, ConfirmState: []byte("sealed-resume")}
	raw, err := Payload(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"confirm_by":"2026-12-13T10:15:00Z"`) || strings.Contains(string(raw), "sealed") {
		t.Fatalf("payload = %s", raw)
	}
	p.ConfirmBy = nil
	if raw, err = Payload(p); err != nil || strings.Contains(string(raw), "confirm_by") {
		t.Fatalf("payload = %s (%v)", raw, err)
	}
}

func TestRecord_B26_NoEventForAStatusThatIsNotAnEnding(t *testing.T) {
	for _, status := range []string{"reserved", "paying"} {
		if err := Record(t.Context(), nil, time.Now(), db.Purchase{Status: status}); err == nil {
			t.Errorf("Record accepted status %q", status)
		}
	}
}
