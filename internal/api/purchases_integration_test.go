//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

const sealedMarker = "sealed-payment-marker-0123456789"

// seed inserts a purchase with the given request ID, status and raw detail. Its signed_payment holds a marker
// that no reply may ever carry.
func (e *env) seed(agent uuid.UUID, requestID, status, reason, raw string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status, reason, payment_ref, raw, signed_payment)
		 values ($1, 'seller.test', 'x402', 'wallet', $2, 1500000, 'USDC', $3, $4, '0xabc', $5::jsonb, $6) returning id`,
		agent, requestID, status, reason, raw, []byte(sealedMarker)).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestGetPurchase_ShowsReasonRuleValuesAndDetail(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	declined := e.seed(agent, "r-declined", "declined", "limit_exceeded",
		`{"decline":{"reason":"limit_exceeded","rule":"per_purchase_cap","subject":"seller.test","values":{"amount_micro":1500000,"cap_micro":1000000}}}`)
	approved := e.seed(agent, "r-approved", "approved", "", `{"seller_response":{"status":200,"content_type":"text/plain","body":"nft"},"payment":{"from":"0x1","to":"0x2","nonce":"0x3","valid_before":1800000000}}`)

	rec := e.call(http.MethodGet, "/v1/purchases/"+declined.String(), token, "", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s (Cache-Control %q)", rec.Code, rec.Body, rec.Header().Get("Cache-Control"))
	}
	var p api.Purchase
	decode(t, rec, &p)
	if p.Id != declined || p.AgentId != agent || p.Status != api.PurchaseStatus("declined") || p.Reason != "limit_exceeded" || p.Rule != "per_purchase_cap" ||
		p.Subject != "seller.test" || p.Values["cap_micro"] != 1_000_000 || p.Amount != "1.50" || p.Currency != "USDC" || p.SellerHost != "seller.test" ||
		p.Rail != "x402" || p.Source != "wallet" || p.CreatedAt.IsZero() || p.UpdatedAt.IsZero() {
		t.Fatalf("declined purchase = %+v", p)
	}
	detail, _ := json.Marshal(p.Detail)
	if !strings.Contains(string(detail), `"decline"`) || !strings.Contains(string(detail), `"cap_micro":1000000`) {
		t.Fatalf("detail = %s", detail)
	}

	rec = e.call(http.MethodGet, "/v1/purchases/"+approved.String(), token, "", "")
	var ok api.Purchase
	decode(t, rec, &ok)
	if ok.Status != api.PurchaseStatus("approved") || ok.PaymentRef != "0xabc" || ok.Rule != "" || ok.Values == nil || len(ok.Values) != 0 {
		t.Fatalf("approved purchase = %+v", ok)
	}
	if !strings.Contains(rec.Body.String(), `"valid_before":1800000000`) || strings.Contains(rec.Body.String(), sealedMarker) || strings.Contains(strings.ToLower(rec.Body.String()), "signed_payment") {
		t.Fatalf("the detail was altered or the sealed payment leaked: %s", rec.Body)
	}
}

func TestGetPurchase_ShowsRefunded(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	id := e.seed(agent, "r-refunded", "refunded", "", `{"refund":{"seen_at":"2026-12-06T10:00:00Z"}}`)

	rec := e.call(http.MethodGet, "/v1/purchases/"+id.String(), token, "", "")
	var p api.Purchase
	decode(t, rec, &p)
	if rec.Code != http.StatusOK || p.Status != api.PurchaseStatus("refunded") || p.Reason != "" || !strings.Contains(rec.Body.String(), `"seen_at"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	list := e.call(http.MethodGet, "/v1/agents/"+agent.String()+"/purchases", token, "", "")
	if !strings.Contains(list.Body.String(), `"status":"refunded"`) {
		t.Fatalf("the list does not show it: %s", list.Body)
	}
}

func TestListAgentPurchases_Scoped(t *testing.T) {
	e := newEnv(t)
	aOwner, a := e.signUp("a@example.com")
	bOwner, b := e.signUp("b@example.com")
	aAgent, aOther, bAgent := e.insertAgent(aOwner), e.insertAgent(aOwner), e.insertAgent(bOwner)
	mine := []uuid.UUID{e.seed(aAgent, "m1", "approved", "", "{}"), e.seed(aAgent, "m2", "declined", "agent_frozen", "{}"), e.seed(aAgent, "m3", "expired", "payment_expired", "{}")}
	e.seed(aOther, "other-agent", "approved", "", "{}")
	e.seed(bAgent, "b1", "approved", "", "{}")

	rec := e.call(http.MethodGet, "/v1/agents/"+aAgent.String()+"/purchases", a, "", "")
	var list []api.Purchase
	decode(t, rec, &list)
	if rec.Code != http.StatusOK || len(list) != 3 {
		t.Fatalf("%d, %d purchases: %s", rec.Code, len(list), rec.Body)
	}
	// Newest first by ID (UUIDv7 grows with time).
	for i, want := range []uuid.UUID{mine[2], mine[1], mine[0]} {
		if list[i].Id != want {
			t.Errorf("position %d is %s, want %s", i, list[i].Id, want)
		}
	}
	if strings.Contains(rec.Body.String(), sealedMarker) || strings.Contains(strings.ToLower(rec.Body.String()), "signed_payment") {
		t.Fatalf("the sealed payment leaked: %s", rec.Body)
	}

	rec = e.call(http.MethodGet, "/v1/agents/"+bAgent.String()+"/purchases", b, "", "")
	decode(t, rec, &list)
	if len(list) != 1 {
		t.Fatalf("B sees %d purchases of its own agent", len(list))
	}
	rec = e.call(http.MethodGet, "/v1/agents/"+e.insertAgent(aOwner).String()+"/purchases", a, "", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("an agent with no purchases: %d %s", rec.Code, rec.Body)
	}
}

func TestListAgentPurchases_LimitParameter(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	for i := range 55 {
		e.seed(agent, fmt.Sprintf("r%d", i), "approved", "", "{}")
	}
	path := "/v1/agents/" + agent.String() + "/purchases"
	count := func(query string) (int, int) {
		rec := e.call(http.MethodGet, path+query, token, "", "")
		var list []api.Purchase
		if rec.Code == http.StatusOK {
			decode(t, rec, &list)
		}
		return rec.Code, len(list)
	}
	for _, tc := range []struct {
		query string
		code  int
		n     int
	}{
		{"", 200, 50}, {"?limit=1", 200, 1}, {"?limit=100", 200, 55}, {"?limit=0", 400, 0}, {"?limit=101", 400, 0}, {"?limit=-1", 400, 0}, {"?limit=abc", 400, 0},
	} {
		if code, n := count(tc.query); code != tc.code || n != tc.n {
			t.Errorf("%q: status %d with %d purchases, want %d with %d", tc.query, code, n, tc.code, tc.n)
		}
	}
}

func TestP6_AnotherOwnersPurchaseIs404Body(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("a@example.com")
	bOwner, _ := e.signUp("b@example.com")
	foreign := e.seed(e.insertAgent(bOwner), "b1", "approved", "", "{}")

	rec := e.call(http.MethodGet, "/v1/purchases/"+foreign.String(), a, "", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) || strings.Contains(rec.Body.String(), foreign.String()) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestP6_AnotherOwnersAgentPurchasesIs404(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("a@example.com")
	bOwner, _ := e.signUp("b@example.com")
	bAgent := e.insertAgent(bOwner)
	e.seed(bAgent, "b1", "approved", "", "{}")

	rec := e.call(http.MethodGet, "/v1/agents/"+bAgent.String()+"/purchases", a, "", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) || strings.Contains(rec.Body.String(), "b1") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestGetPurchase_FieldsAreStable(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	id := e.seed(e.insertAgent(owner), "r1", "paying", "", `{"payment":{"valid_before":1}}`)
	rec := e.call(http.MethodGet, "/v1/purchases/"+id.String(), token, "", "")
	var m map[string]any
	decode(t, rec, &m)
	for _, k := range []string{"id", "agent_id", "seller_host", "rail", "source", "amount", "currency", "status", "reason", "rule", "subject", "values", "payment_ref", "detail", "created_at", "updated_at"} {
		if _, ok := m[k]; !ok {
			t.Errorf("field %q is missing from %s", k, rec.Body)
		}
	}
	if created, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(m["created_at"])); created.IsZero() {
		t.Errorf("created_at = %v", m["created_at"])
	}
}

func TestListPurchases_StatusFilter(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	other, otherToken := e.signUp("b@example.com")
	agent, otherAgent := e.insertAgent(owner), e.insertAgent(other)
	waitingOld := e.seed(agent, "w1", "awaiting_confirmation", "", "{}")
	for i := range 120 { // newer rows that would push the waiting one past the newest 100
		e.seed(agent, fmt.Sprintf("d%d", i), "declined", "limit_exceeded", "{}")
	}
	waitingNew := e.seed(agent, "w2", "awaiting_confirmation", "", "{}")
	e.seed(otherAgent, "bw", "awaiting_confirmation", "", "{}")
	path := "/v1/agents/" + agent.String() + "/purchases"

	rec := e.call(http.MethodGet, path+"?status=awaiting_confirmation&limit=100", token, "", "")
	var list []api.Purchase
	decode(t, rec, &list)
	if rec.Code != http.StatusOK || len(list) != 2 || list[0].Id != waitingNew || list[1].Id != waitingOld {
		t.Fatalf("waiting list = %d, %d purchases: %s", rec.Code, len(list), rec.Body)
	}
	for _, p := range list {
		if p.Status != api.AwaitingConfirmation {
			t.Errorf("purchase %s has status %s", p.Id, p.Status)
		}
	}
	rec = e.call(http.MethodGet, path+"?status=declined&limit=100", token, "", "")
	decode(t, rec, &list)
	if len(list) != 100 {
		t.Errorf("declined with limit 100: %d purchases, want 100", len(list))
	}
	rec = e.call(http.MethodGet, path+"?status=approved", token, "", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("a status with no purchases: %d %s", rec.Code, rec.Body)
	}
	// No status is every status, as before.
	rec = e.call(http.MethodGet, path+"?limit=100", token, "", "")
	decode(t, rec, &list)
	if len(list) != 100 {
		t.Errorf("no status: %d purchases, want the newest 100", len(list))
	}
	// Another owner's agent stays a 404, filter or not.
	rec = e.call(http.MethodGet, path+"?status=awaiting_confirmation", otherToken, "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("another owner's agent with a status: %d, want 404", rec.Code)
	}
	for _, bad := range []string{"?status=bogus", "?status=", "?status=APPROVED"} {
		if rec := e.call(http.MethodGet, path+bad, token, "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", bad, rec.Code)
		}
	}
}
