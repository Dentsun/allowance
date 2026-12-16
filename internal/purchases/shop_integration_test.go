//go:build integration

package purchases_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/issuer/fake"
)

// shopMerchant is the merchant ID the double's descriptor and sessions carry, as Shop3's do.
const shopMerchant = "shop3"

// testShop is a double of Shop3's ACP checkout routes and its mock payment provider, shaped after Shop3's own sources
// so the card path meets the same wire as the real shop:
//   - the session follows internal/api/checkout_wire.go SessionBody;
//   - complete follows internal/api/complete.go completeReply and notReadyBody;
//   - the token call follows internal/api/acquirer.openapi.yaml PaymentTokenRequest and PaymentToken;
//   - the update follows internal/checkout/shipto.go: a goods session is not ready for payment until it has an address,
//     the reply does not echo the buyer or the address, and a key reused with another body is a 422.
//
// It models these rules of Shop3's: only a 200 complete is stored, under its key and the fingerprint handler_id plus
// token; a 409 is answered before any payment is recorded and carries the order once the session has completed; a
// pending payment survives a 503, and the next complete for the session, whatever its key, resolves it with its own
// stored token (internal/orders/service.go Complete and recordIntent); a token's expires_at must be in the future and at
// most five minutes ahead, and an expired token is token_rejected. It decides a payment by the card number, and it reads
// time from the rig's fake clock.
type testShop struct {
	t   *testing.T
	clk *clock.Fake
	srv *httptest.Server

	mu           sync.Mutex
	descMerchant string
	sessions     map[string]*shopSessionState
	minted       map[string]mintedToken  // token to its card and bounds
	tokenReplies map[string]tokenReplied // idempotency key to the request and the token it got
	stored       map[string]storedReply  // complete's idempotency key to its stored 200
	orders       int
	refunded     map[string]bool // order IDs the shop has refunded
	orderReads   []string        // order IDs read through GET /v1/orders/{id}
	ordersDown   bool            // the order route answers 503
	orderReply   string          // "other_order" or "not_json": a 200 that is not this order's own
	tokenKeys    []string
	tokenBodies  []tokenBody
	completeKeys []string
	droppedKeys  []string
	sessionReads int
	seq          int
	traced       map[string]string // "METHOD /path" to the traceparent that request carried
	updateKeys   []string
	updateBodies [][]byte
	updateSeen   map[string][]byte // the update's idempotency key to the body it first came with
	calls        []string          // read, update, token and complete, in the order the shop saw them

	priceBumpAfter  int    // the total rises by 100 cents after this read of a session; 0 means never
	updateStatus    int    // a status the update answers instead of 200; 0 means 200
	ignoreAddress   bool   // an update's address does not make the session ready
	psp             string // the provider the sessions name; empty means mock
	handlerID       string // the payment handler's ID the sessions name; empty means card_tokenized
	merchantID      string // the merchant ID the sessions name; empty means shopMerchant
	readStatus      int    // a status a session read answers instead of the session, once readStatusAfter reads were served
	readStatusAfter int
	code            string              // a response code that overrides the card's own
	timeouts        int                 // completes left that authorize, keep the payment pending and answer 503
	drop            int                 // completes left that are cut off mid-reply, unprocessed
	tokenStatus     int                 // a status the token call answers instead of minting; 0 means mint
	onToken         func(*http.Request) // runs before a 201 token reply is written
	onPaid          func(*http.Request) // runs after a complete is processed and before its reply is written
	onRead          func(*http.Request) // runs before a session read is served, outside the lock
}

type shopSessionState struct {
	id      string
	total   int64
	status  string
	address map[string]any // the fulfillment address of the last update, never echoed
	reads   int
	pending *pendingPayment
	orderID string
}

type pendingPayment struct {
	token  string
	amount int64
	auth   *authorization // set once the acquirer answered while the shop could not reply
}

type authorization struct {
	approved  bool
	refused   bool // the token did not fit: token_rejected
	code      string
	lifecycle string
}

type mintedToken struct {
	card      string
	merchant  string
	session   string
	max       int64
	expiresAt time.Time
}

type tokenReplied struct {
	body  []byte
	token string
}

type storedReply struct {
	fingerprint string
	body        []byte
}

// tokenBody is the token request as the shop saw it, without the card number.
type tokenBody struct {
	MerchantID        string
	CheckoutSessionID string
	MaxAmountMinor    int64
	Currency          string
	ExpiresAt         time.Time
}

func newTestShop(t *testing.T, clk *clock.Fake) *testShop {
	t.Helper()
	s := &testShop{
		t: t, clk: clk, descMerchant: shopMerchant, sessions: map[string]*shopSessionState{}, minted: map[string]mintedToken{},
		tokenReplies: map[string]tokenReplied{}, stored: map[string]storedReply{}, refunded: map[string]bool{}, updateSeen: map[string][]byte{},
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

// url is the shop's URL under a host name, because the gateway refuses IP literals.
func (s *testShop) url(path string) string {
	return strings.Replace(s.srv.URL, "127.0.0.1", "localhost", 1) + path
}

func (s *testShop) set(fn func(*testShop)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// newSession opens a goods session with the total in cents. Like Shop3's, it is not ready for payment until an update
// brings an address.
func (s *testShop) newSession(totalCents int64) string {
	return s.openSession(totalCents, "not_ready_for_payment", nil)
}

// newReadySession opens a goods session that already holds an address, as when the model set one through the shop's
// own update tool, so it reads ready for payment.
func (s *testShop) newReadySession(totalCents int64, address map[string]any) string {
	return s.openSession(totalCents, "ready_for_payment", address)
}

func (s *testShop) openSession(totalCents int64, status string, address map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("cs_%032x", s.seq)
	s.sessions[id] = &shopSessionState{id: id, total: totalCents, status: status, address: address}
	return id
}

// completeByOther completes the session for another buyer, as if they had paid it first.
func (s *testShop) completeByOther(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.makeOrder(s.sessions[id])
}

// cancelSession cancels the session, as when it expires unpaid.
func (s *testShop) cancelSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[id].status = "canceled"
}

// resolvePending settles a pending payment by what the acquirer answered, as Shop3's own reconciler does.
func (s *testShop) resolvePending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess.pending == nil {
		s.t.Fatalf("session %s has no pending payment", id)
	}
	s.apply(sess, s.authorizeLocked(sess))
}

func (s *testShop) counts() (tokens, completes, orders int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokenKeys), len(s.completeKeys), s.orders
}

func (s *testShop) seenTokenKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tokenKeys...)
}

func (s *testShop) seenCompleteKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.completeKeys...)
}

func (s *testShop) seenTokenBodies() []tokenBody {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]tokenBody(nil), s.tokenBodies...)
}

func (s *testShop) seenDroppedKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.droppedKeys...)
}

// tokenFor is the token minted for the idempotency key, or "".
func (s *testShop) tokenFor(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenReplies[key].token
}

func (s *testShop) mintedTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.minted))
	for tok := range s.minted {
		out = append(out, tok)
	}
	return out
}

func (s *testShop) updates() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updateKeys)
}

func (s *testShop) seenUpdateKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.updateKeys...)
}

// seenUpdateBodies is each update's body as parsed JSON.
func (s *testShop) seenUpdateBodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, 0, len(s.updateBodies))
	for _, b := range s.updateBodies {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			s.t.Errorf("update body %q: %v", b, err)
		}
		out = append(out, m)
	}
	return out
}

// addressOf is the address the session holds.
func (s *testShop) addressOf(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id].address
}

// callOrder lists the calls the shop saw: read, update, token and complete.
func (s *testShop) callOrder() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *testShop) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionReads
}

// traceparents returns the traceparent header of each request the shop has seen, by method and path.
func (s *testShop) traceparents() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.traced)
}

func (s *testShop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.traced == nil {
		s.traced = map[string]string{}
	}
	s.traced[r.Method+" "+r.URL.Path] = r.Header.Get("traceparent")
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/merchant":
		s.mu.Lock()
		merchant := s.descMerchant
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"name": "Test shop", "merchant_id": merchant, "category": "5651", "payment_provider": "mock",
			"checkout": map[string]string{"base_url": s.url(""), "api_version": "2026-04-17"},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/mock-acquirer/v1/acquirer/payment_tokens":
		s.paymentToken(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/orders/"):
		s.getOrder(w, strings.TrimPrefix(r.URL.Path, "/v1/orders/"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/checkout_sessions/"):
		s.getSession(w, r, strings.TrimPrefix(r.URL.Path, "/checkout_sessions/"))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/checkout_sessions/") && strings.HasSuffix(r.URL.Path, "/complete"):
		s.complete(w, r, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/checkout_sessions/"), "/complete"))
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/checkout_sessions/"):
		s.update(w, r, strings.TrimPrefix(r.URL.Path, "/checkout_sessions/"))
	default:
		http.NotFound(w, r)
	}
}

// refundOrder is the shop refunding the order, as Shop3's refund route does.
func (s *testShop) refundOrder(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refunded[id] = true
}

// orderReadIDs lists the orders the gateway read, in order.
func (s *testShop) orderReadIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.orderReads...)
}

// getOrder follows Shop3's GET /v1/orders/{id} (internal/api/orders.go OrderJSON): an order is paid until refunded.
func (s *testShop) getOrder(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orderReads = append(s.orderReads, id)
	if s.ordersDown {
		acpError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !strings.HasPrefix(id, "ord_") {
		acpError(w, http.StatusNotFound, "not_found")
		return
	}
	status := "paid"
	if s.refunded[id] {
		status = "refunded"
	}
	switch s.orderReply {
	case "other_order":
		writeJSON(w, http.StatusOK, map[string]any{"id": "ord_other", "kind": "goods", "status": "refunded", "currency": "usd"})
		return
	case "not_json":
		writeRaw(w, http.StatusOK, []byte("<html>refunded</html>"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "kind": "goods", "status": status, "currency": "usd"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	writeRaw(w, status, b)
}

func writeRaw(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func acpError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"type": "invalid_request", "code": code, "message": code})
}

// sessionBody is the ACP session as SessionBody writes it.
func (s *testShop) sessionBody(sess *shopSessionState) map[string]any {
	psp, handler, merchant := cmp.Or(s.psp, "mock"), cmp.Or(s.handlerID, "card_tokenized"), cmp.Or(s.merchantID, shopMerchant)
	totals := []map[string]any{
		{"type": "subtotal", "display_text": "Subtotal", "amount": sess.total},
		{"type": "total", "display_text": "Total", "amount": sess.total},
	}
	lineItems := []any{map[string]any{
		"id": "li_1", "item": map[string]any{"id": "tee-black-m", "quantity": 1}, "quantity": 1,
		"totals": []map[string]any{{"type": "total", "display_text": "Total", "amount": sess.total}},
	}}
	messages := []any{}
	if sess.address == nil {
		messages = append(messages, map[string]any{
			"type": "error", "code": "missing", "content": "add a fulfillment address to ship the goods to", "param": "$.fulfillment_details.address",
		})
	}
	return map[string]any{
		"id": sess.id, "protocol": map[string]string{"version": "2026-04-17"}, "status": sess.status, "currency": "usd",
		"line_items": lineItems, "totals": totals, "messages": messages, "fulfillment_options": []any{}, "links": []any{},
		"capabilities": map[string]any{"payment": map[string]any{"handlers": []map[string]any{{
			"id": handler, "name": "dev.acp.tokenized.card", "version": "2026-01-22", "spec": "https://acp.dev/handlers/tokenized.card",
			"requires_delegate_payment": true, "requires_pci_compliance": false, "psp": psp,
			"config_schema": "https://acp.dev/schemas/handlers/tokenized.card/config.json", "instrument_schemas": []string{"https://acp.dev/schemas/handlers/tokenized.card/instrument.json"},
			"config": map[string]string{"merchant_id": merchant, "psp": psp},
		}}}},
	}
}

func (s *testShop) getSession(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	onRead := s.onRead
	s.mu.Unlock()
	if onRead != nil {
		onRead(r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("API-Version") != "2026-04-17" {
		acpError(w, http.StatusBadRequest, "unsupported_api_version")
		return
	}
	sess := s.sessions[id]
	if sess == nil {
		acpError(w, http.StatusNotFound, "not_found")
		return
	}
	if s.readStatus != 0 && s.sessionReads >= s.readStatusAfter {
		acpError(w, s.readStatus, "read_refused")
		return
	}
	s.sessionReads++
	s.calls = append(s.calls, "read")
	writeJSON(w, http.StatusOK, s.sessionBody(sess))
	sess.reads++
	if s.priceBumpAfter != 0 && sess.reads == s.priceBumpAfter {
		sess.total += 100
	}
}

// update takes the buyer and the address. It is not a read, so it never moves priceBumpAfter's count.
func (s *testShop) update(w http.ResponseWriter, r *http.Request, id string) {
	raw := new(bytes.Buffer)
	_, _ = raw.ReadFrom(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	key := r.Header.Get("Idempotency-Key")
	s.updateKeys = append(s.updateKeys, key)
	s.updateBodies = append(s.updateBodies, raw.Bytes())
	s.calls = append(s.calls, "update")
	if r.Header.Get("API-Version") != "2026-04-17" || key == "" {
		acpError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if s.updateStatus != 0 {
		acpError(w, s.updateStatus, "update_refused")
		return
	}
	if prev, ok := s.updateSeen[key]; ok && !bytes.Equal(prev, raw.Bytes()) {
		acpError(w, http.StatusUnprocessableEntity, "idempotency_conflict")
		return
	}
	var req struct {
		Buyer              map[string]any `json:"buyer"`
		FulfillmentDetails struct {
			Address map[string]any `json:"address"`
		} `json:"fulfillment_details"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw.Bytes()))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil {
		acpError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	sess := s.sessions[id]
	if sess == nil {
		acpError(w, http.StatusNotFound, "not_found")
		return
	}
	s.updateSeen[key] = raw.Bytes()
	if req.FulfillmentDetails.Address != nil {
		sess.address = req.FulfillmentDetails.Address
		if !s.ignoreAddress && sess.status == "not_ready_for_payment" {
			sess.status = "ready_for_payment"
		}
	}
	writeJSON(w, http.StatusOK, s.sessionBody(sess))
}

func (s *testShop) paymentToken(w http.ResponseWriter, r *http.Request) {
	raw := new(bytes.Buffer)
	_, _ = raw.ReadFrom(r.Body)
	s.mu.Lock()
	key := r.Header.Get("Idempotency-Key")
	s.tokenKeys = append(s.tokenKeys, key)
	s.calls = append(s.calls, "token")
	var req struct {
		Card struct {
			Number string `json:"number"`
			Expiry string `json:"expiry"`
		} `json:"card"`
		Allowance struct {
			MerchantID        string    `json:"merchant_id"`
			CheckoutSessionID string    `json:"checkout_session_id"`
			MaxAmountMinor    int64     `json:"max_amount_minor"`
			Currency          string    `json:"currency"`
			ExpiresAt         time.Time `json:"expires_at"`
		} `json:"allowance"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || key == "" {
		s.mu.Unlock()
		acpError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	a := req.Allowance
	s.tokenBodies = append(s.tokenBodies, tokenBody{a.MerchantID, a.CheckoutSessionID, a.MaxAmountMinor, a.Currency, a.ExpiresAt})
	if status := s.tokenStatus; status != 0 {
		s.mu.Unlock()
		acpError(w, status, "acquirer_unavailable")
		return
	}
	now := s.clk.Now()
	if !a.ExpiresAt.After(now) || a.ExpiresAt.Sub(now) > 5*time.Minute || a.Currency != "USD" || a.MaxAmountMinor < 1 {
		s.mu.Unlock()
		acpError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if prev, ok := s.tokenReplies[key]; ok {
		s.mu.Unlock()
		if !bytes.Equal(prev.body, raw.Bytes()) {
			acpError(w, http.StatusConflict, "idempotency_conflict")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"token": prev.token, "expires_at": a.ExpiresAt})
		return
	}
	if outcomeOf(req.Card.Number) == "" {
		s.mu.Unlock()
		acpError(w, http.StatusUnprocessableEntity, "invalid_card")
		return
	}
	if a.MerchantID != shopMerchant {
		s.mu.Unlock()
		acpError(w, http.StatusUnprocessableEntity, "unknown_merchant")
		return
	}
	token := "pt_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.minted[token] = mintedToken{card: req.Card.Number, merchant: a.MerchantID, session: a.CheckoutSessionID, max: a.MaxAmountMinor, expiresAt: a.ExpiresAt}
	s.tokenReplies[key] = tokenReplied{body: raw.Bytes(), token: token}
	hook := s.onToken
	s.mu.Unlock()
	if hook != nil {
		hook(r)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": token, "expires_at": a.ExpiresAt})
}

// outcomeOf is the response code Shop3's mock acquirer gives the card, or "" for a card it does not know.
func outcomeOf(card string) string {
	return map[string]string{
		fake.CardApproved: "00", fake.CardInsufficientFunds: "51", fake.CardOverLimit: "61",
		fake.CardNotPermitted: "57", fake.CardRestricted: "62", fake.CardTimeout: "91",
	}[card]
}

func (s *testShop) complete(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	if s.drop > 0 {
		s.drop--
		s.droppedKeys = append(s.droppedKeys, r.Header.Get("Idempotency-Key"))
		s.mu.Unlock()
		// Headers first, so the client has a reply and cannot resend the request; then the body is cut short.
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{")
			_ = buf.Flush()
			_ = conn.Close()
		}
		return
	}
	key := r.Header.Get("Idempotency-Key")
	s.completeKeys = append(s.completeKeys, key)
	s.calls = append(s.calls, "complete")
	var req struct {
		PaymentData struct {
			HandlerID  string `json:"handler_id"`
			Instrument struct {
				Type       string `json:"type"`
				Credential struct {
					Type  string `json:"type"`
					Token string `json:"token"`
				} `json:"credential"`
			} `json:"instrument"`
		} `json:"payment_data"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if r.Header.Get("API-Version") != "2026-04-17" || dec.Decode(&req) != nil || key == "" ||
		req.PaymentData.HandlerID != "card_tokenized" || req.PaymentData.Instrument.Credential.Token == "" {
		s.mu.Unlock()
		acpError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	token := req.PaymentData.Instrument.Credential.Token
	fingerprint := req.PaymentData.HandlerID + "\n" + token
	if prev, ok := s.stored[key]; ok {
		s.mu.Unlock()
		if prev.fingerprint != fingerprint {
			acpError(w, http.StatusUnprocessableEntity, "idempotency_conflict")
			return
		}
		writeRaw(w, http.StatusOK, prev.body)
		return
	}
	sess := s.sessions[id]
	if sess == nil {
		s.mu.Unlock()
		acpError(w, http.StatusNotFound, "not_found")
		return
	}
	if sess.status != "ready_for_payment" {
		body := s.sessionBody(sess)
		if sess.orderID != "" {
			body["order"] = s.orderRef(sess)
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, body)
		return
	}
	if sess.pending == nil {
		sess.pending = &pendingPayment{token: token, amount: sess.total}
	}
	auth := s.authorizeLocked(sess)
	if s.timeouts > 0 {
		s.timeouts--
		sess.pending.auth = &auth
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"type": "service_unavailable", "code": "acquirer_unavailable", "message": "the card acquirer did not answer"})
		return
	}
	body := s.apply(sess, auth)
	s.stored[key] = storedReply{fingerprint: fingerprint, body: body}
	hook := s.onPaid
	s.mu.Unlock()
	if hook != nil {
		hook(r)
	}
	writeRaw(w, http.StatusOK, body)
}

// authorizeLocked is the acquirer's answer for the session's pending payment, with its own stored token and amount.
func (s *testShop) authorizeLocked(sess *shopSessionState) authorization {
	p := sess.pending
	if p.auth != nil {
		return *p.auth
	}
	m, ok := s.minted[p.token]
	if !ok || !s.clk.Now().Before(m.expiresAt) || m.merchant != shopMerchant || m.session != sess.id || p.amount > m.max {
		return authorization{refused: true}
	}
	code := outcomeOf(m.card)
	if s.code != "" {
		code = s.code
	}
	if code != "00" {
		return authorization{code: code}
	}
	s.seq++
	return authorization{approved: true, code: "00", lifecycle: fmt.Sprintf("2026120%08d", s.seq)}
}

// apply settles the pending payment by the authorization and returns the 200 body, as completeReply writes it.
func (s *testShop) apply(sess *shopSessionState, a authorization) []byte {
	sess.pending = nil
	result := map[string]any{"approved": a.approved}
	if a.code != "" {
		result["response_code"] = a.code
	}
	body := map[string]any{}
	switch {
	case a.refused:
		result["error"] = "token_rejected"
	case a.approved:
		result["lifecycle_id"], result["approval_code"] = a.lifecycle, "A1B2C3"
		s.makeOrder(sess)
	}
	for k, v := range s.sessionBody(sess) {
		body[k] = v
	}
	if sess.orderID != "" {
		body["order"] = s.orderRef(sess)
	}
	body["payment_result"] = result
	b, _ := json.Marshal(body)
	return b
}

func (s *testShop) makeOrder(sess *shopSessionState) {
	s.orders++
	sess.status, sess.orderID = "completed", fmt.Sprintf("ord_%d", s.orders)
}

func (s *testShop) orderRef(sess *shopSessionState) map[string]string {
	return map[string]string{"id": sess.orderID, "checkout_session_id": sess.id, "permalink_url": s.url("/orders/" + sess.orderID)}
}
