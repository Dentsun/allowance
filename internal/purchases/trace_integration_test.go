//go:build integration

package purchases_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
)

// ADR 0043: a card checkout and a call to the issuer, made under one span, carry that span's trace ID to every system
// they reach: the seller's descriptor, session and profile update, the payment provider's token, the shop's complete,
// and the issuer.
// The issuer leg is the adapter's own call, because a checkout opens the card from the database and calls no issuer.
func TestTrace_PayCheckout_OneTraceAcrossSellerProviderIssuer(t *testing.T) {
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetTextMapPropagator(prop) })
	rec := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	c := newCheckoutRig(t) // builds the Service, and so its clients, after the provider is set
	a := c.cardAgent(agentOpts{})
	session := c.shop.newSession(sessionCents)

	var mu sync.Mutex
	issuerSaw := map[string]string{}
	issuerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		issuerSaw[r.Method+" "+r.URL.Path] = r.Header.Get("traceparent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/oauth/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900, "scope": "sub-accounts"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "acct", "available_minor": 100})
	}))
	t.Cleanup(issuerSrv.Close)

	ctx, root := provider.Tracer("test").Start(context.Background(), "pay_checkout")
	res := c.checkoutCtx(ctx, a, session)
	if res.Status != "approved" {
		t.Fatalf("checkout = %s %s", res.Status, res.Reason)
	}
	if _, err := drizzle.New(c.clk).Account(ctx, issuer.Connection{BaseURL: issuerSrv.URL, ClientID: "c", Secret: "s", AccountID: "acct"}); err != nil {
		t.Fatal(err)
	}
	root.End()

	want := root.SpanContext().TraceID().String()
	mu.Lock()
	seen := map[string]string{}
	for k, v := range issuerSaw {
		seen["issuer "+k] = v
	}
	mu.Unlock()
	for k, v := range c.shop.traceparents() {
		seen["shop "+k] = v
	}
	legs := map[string]bool{"descriptor": false, "session": false, "profile update": false, "provider token": false, "complete": false, "issuer token": false, "issuer account": false}
	for k, v := range seen {
		switch {
		case strings.HasSuffix(k, "/v1/merchant"):
			legs["descriptor"] = true
		case k == "shop GET /checkout_sessions/"+session:
			legs["session"] = true
		case k == "shop POST /checkout_sessions/"+session:
			legs["profile update"] = true
		case strings.HasSuffix(k, "/payment_tokens"):
			legs["provider token"] = true
		case strings.HasSuffix(k, "/complete"):
			legs["complete"] = true
		case k == "issuer POST /v1/oauth/token":
			legs["issuer token"] = true
		case k == "issuer GET /v1/accounts/acct":
			legs["issuer account"] = true
		default:
			continue
		}
		if !strings.HasPrefix(v, "00-"+want+"-") {
			t.Errorf("%s carried traceparent %q, want trace %s", k, v, want)
		}
	}
	for leg, ok := range legs {
		if !ok {
			t.Errorf("no traceparent seen on the %s call: %v", leg, seen)
		}
	}
	clients := 0
	for _, s := range rec.Ended() {
		if s.SpanKind() == trace.SpanKindClient && s.SpanContext().TraceID() == root.SpanContext().TraceID() {
			clients++
		}
	}
	if clients < len(legs) {
		t.Errorf("%d client spans in the trace, want at least %d, one per call", clients, len(legs))
	}
}
