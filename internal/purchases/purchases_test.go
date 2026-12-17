package purchases

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/reasons"
)

// newTestService is a local gateway, so its calls reach the test servers on 127.0.0.1 (ADR 0098).
func newTestService(httpHosts ...string) *Service {
	return NewService(nil, clock.System{}, nil, nil, nil, nil, Settings{ChainID: 31337, Token: common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3"), HTTPHosts: httpHosts, Local: true})
}

// B5: a request the gateway refuses before it sends or writes anything.
func TestPay_InputValidation(t *testing.T) {
	s := newTestService("seller")
	long := "https://seller.example/" + strings.Repeat("a", 2048)
	table := []struct {
		name string
		in   Input
		ok   bool
	}{
		{"https", Input{URL: "https://seller.example/nft/1", RequestID: "r1"}, true},
		{"https with port and query", Input{URL: "https://seller.example:8443/nft/1?x=1", RequestID: "r1", Method: "POST", Body: `{"a":1}`}, true},
		{"http to a listed host", Input{URL: "http://seller:8080/nft/1", RequestID: "r1"}, true},
		{"http to a listed host in capitals", Input{URL: "http://SELLER:8080/nft/1", RequestID: "r1"}, true},
		{"http to an unlisted host", Input{URL: "http://other.example/nft/1", RequestID: "r1"}, false},
		{"http to localhost is not implicit", Input{URL: "http://localhost:8080/nft/1", RequestID: "r1"}, false},
		{"http to 127.0.0.1 is not implicit", Input{URL: "http://127.0.0.1:8080/nft/1", RequestID: "r1"}, false},
		{"https to an IP literal", Input{URL: "https://10.0.0.1/nft/1", RequestID: "r1"}, false},
		{"other scheme", Input{URL: "ftp://seller.example/x", RequestID: "r1"}, false},
		{"userinfo", Input{URL: "https://user:pw@seller.example/x", RequestID: "r1"}, false}, //nolint:gosec // a test URL
		{"no host", Input{URL: "https:///x", RequestID: "r1"}, false},
		{"not a URL", Input{URL: "%zz", RequestID: "r1"}, false},
		{"URL over 2048 bytes", Input{URL: long, RequestID: "r1"}, false},
		{"method outside the list", Input{URL: "https://seller.example/x", RequestID: "r1", Method: "TRACE"}, false},
		{"method in lower case", Input{URL: "https://seller.example/x", RequestID: "r1", Method: "post"}, false},
		{"body over 64 KiB", Input{URL: "https://seller.example/x", RequestID: "r1", Method: "POST", Body: strings.Repeat("a", 64<<10+1)}, false},
		{"body of exactly 64 KiB", Input{URL: "https://seller.example/x", RequestID: "r1", Method: "POST", Body: strings.Repeat("a", 64<<10)}, true},
		{"empty request ID", Input{URL: "https://seller.example/x"}, false},
		{"request ID of 255 bytes", Input{URL: "https://seller.example/x", RequestID: strings.Repeat("a", 255)}, true},
		{"request ID of 256 bytes", Input{URL: "https://seller.example/x", RequestID: strings.Repeat("a", 256)}, false},
		{"request ID with a space", Input{URL: "https://seller.example/x", RequestID: "a b"}, false},
		{"request ID with a control character", Input{URL: "https://seller.example/x", RequestID: "a\nb"}, false},
		{"request ID with non-ASCII", Input{URL: "https://seller.example/x", RequestID: "caf\u00e9"}, false},
	}
	for _, tc := range table {
		if tc.ok {
			if _, err := s.validate(tc.in); err != nil {
				t.Errorf("%s: refused: %v", tc.name, err)
			}
			continue
		}
		// Pay refuses before it reads the database, so the service needs none here.
		if _, err := s.Pay(context.Background(), db.Agent{}, tc.in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: err = %v, want ErrInvalidInput", tc.name, err)
		}
	}
}

// B7, B15: the stored descriptor is keyed on host and effective port, so http and https on one name never share a row.
func TestValidate_DescriptorKeyHasTheEffectivePort(t *testing.T) {
	s := newTestService("seller")
	for url, want := range map[string]string{
		"https://Seller.example/x":      "seller.example:443",
		"http://seller/x":               "seller:80",
		"http://seller:8082/x":          "seller:8082",
		"https://seller.example:8443/x": "seller.example:8443",
	} {
		if r, err := s.validate(Input{URL: url, RequestID: "r1"}); err != nil || r.descKey != want {
			t.Errorf("%s: descKey = %q, %v, want %q", url, r.descKey, err, want)
		}
	}
}

func TestValidate_DefaultsToGETAndNormalizesTheHost(t *testing.T) {
	r, err := newTestService().validate(Input{URL: "https://Seller.EXAMPLE:8443/nft/1", RequestID: "r1"})
	if err != nil || r.method != http.MethodGet || r.host != "seller.example" {
		t.Fatalf("validate = %+v, %v", r, err)
	}
}

// B4: the agent's URL is where the money goes, so a seller cannot send the gateway somewhere else.
func TestPayment_NoRedirectFollowed(t *testing.T) {
	var hits int
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer elsewhere.Close()
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusFound)
	}))
	defer seller.Close()

	s := newTestService()
	got, err := s.call(context.Background(), request{method: http.MethodGet, url: seller.URL}, "", time.Second)
	if err != nil || got.status != http.StatusFound || hits != 0 {
		t.Fatalf("status %d, %v, redirect target hit %d times; want the 302 returned and the target untouched", got.status, err, hits)
	}
	if loc := got.header.Get("Location"); loc != elsewhere.URL {
		t.Fatalf("Location = %q", loc)
	}
	if guarded := NewService(nil, clock.System{}, nil, nil, nil, nil, Settings{}).guarded; guarded.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("the guarded seller client must not follow a redirect either")
	}
}

func TestCall_SendsTheBodyAsJSONAndTheMethod(t *testing.T) {
	var method, ctype, payment, body string
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 100)
		n, _ := r.Body.Read(b)
		method, ctype, payment, body = r.Method, r.Header.Get("Content-Type"), r.Header.Get("PAYMENT-SIGNATURE"), string(b[:n])
	}))
	defer seller.Close()
	if _, err := newTestService().call(context.Background(), request{method: "PUT", url: seller.URL, body: `{"a":1}`}, "sig", time.Second); err != nil {
		t.Fatal(err)
	}
	if method != "PUT" || ctype != "application/json" || payment != "sig" || body != `{"a":1}` {
		t.Fatalf("seller saw %s %q %q %q", method, ctype, payment, body)
	}
}

func TestCall_ReadsAtMostOneMiB(t *testing.T) {
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", 2<<20)))
	}))
	defer seller.Close()
	got, err := newTestService().call(context.Background(), request{method: http.MethodGet, url: seller.URL}, "", 5*time.Second)
	if err != nil || len(got.body) != 1<<20 {
		t.Fatalf("read %d bytes, %v; want 1 MiB", len(got.body), err)
	}
}

func TestSellerResponse_StoredAsDataCutAtThirtyTwoKB(t *testing.T) {
	reply := func(body []byte) sellerReply {
		return sellerReply{status: 200, header: http.Header{"Content-Type": {"text/plain"}}, body: body}
	}
	t.Run("short text stays text", func(t *testing.T) {
		got := reply([]byte("hello")).response()
		if got != (SellerResponse{Status: 200, ContentType: "text/plain", Body: "hello"}) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("long text is cut at 32 KB", func(t *testing.T) {
		got := reply([]byte(strings.Repeat("a", 40<<10))).response()
		if len(got.Body) != 32<<10 || got.Encoding != "" || !got.Truncated {
			t.Fatalf("%d bytes, encoding %q, truncated %v", len(got.Body), got.Encoding, got.Truncated)
		}
	})
	t.Run("text of exactly 32 KB is not marked cut", func(t *testing.T) {
		if got := reply([]byte(strings.Repeat("a", 32<<10))).response(); got.Truncated {
			t.Fatal("marked truncated")
		}
	})
	t.Run("long binary is cut at 32 KB and marked", func(t *testing.T) {
		got := reply(bytes.Repeat([]byte{0xff}, 40<<10)).response()
		raw, err := base64.StdEncoding.DecodeString(got.Body)
		if err != nil || got.Encoding != "base64" || len(raw) != 32<<10 || !got.Truncated {
			t.Fatalf("encoding %q, %d bytes, truncated %v, %v", got.Encoding, len(raw), got.Truncated, err)
		}
	})
	t.Run("a cut inside a rune keeps valid text as text", func(t *testing.T) {
		// 32768 is odd, so the two-byte rune below straddles the cut.
		body := strings.Repeat("a", 32<<10-1) + strings.Repeat("\u00e9", 10)
		got := reply([]byte(body)).response()
		if got.Encoding != "" || got.Body != strings.Repeat("a", 32<<10-1) || !got.Truncated {
			t.Fatalf("encoding %q, %d bytes, truncated %v", got.Encoding, len(got.Body), got.Truncated)
		}
	})
	t.Run("binary is base64", func(t *testing.T) {
		got := reply([]byte{0xff, 0xfe, 0x00}).response()
		if got.Encoding != "base64" || got.Body != base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0x00}) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("text with a NUL byte is base64, which Postgres JSON cannot hold otherwise", func(t *testing.T) {
		got := reply([]byte("a\x00b")).response()
		if got.Encoding != "base64" {
			t.Fatalf("got %+v", got)
		}
	})
}

// B5: every rule and every reason has a sentence. MessageFor takes no seller text, so none can reach it.
func TestMessageFor_Table(t *testing.T) {
	all := []reasons.Reason{
		reasons.InsufficientFunds, reasons.LimitExceeded, reasons.SellerNotAllowed, reasons.AgentFrozen, reasons.AgentExpired,
		reasons.NoFundingSource, reasons.PaymentMismatch, reasons.SellerError, reasons.PaymentExpired, reasons.ProcessorUnavailable, reasons.Unknown,
		reasons.ProfileIncomplete, reasons.ConfirmationRejected, reasons.ConfirmationExpired, reasons.SellerTermsChanged,
	}
	values := map[string]int64{"amount_micro": 1_500_000, "cap_micro": 1_000_000, "limit_micro": 5_000_000, "used_micro": 4_000_000, "available_micro": 250_000}
	rules := []struct {
		rule, subject, want string
	}{
		{budget.RuleFrozen, "", "frozen"},
		{budget.RuleExpired, "2026-12-05T12:00:00Z", "2026-12-05T12:00:00Z"},
		{budget.RuleAllowedSellers, "shop.example", "shop.example"},
		{budget.RuleBlockedCategory, "gambling", "gambling"},
		{budget.RulePerPurchaseCap, "", "1.50 USDC is over the per-purchase cap of 1.00 USDC"},
		{budget.RuleDailyLimit, "", "daily limit of 5.00 USDC, of which 4.00 USDC"},
		{budget.RuleFunds, "", "1.50 USDC is more than the 0.25 USDC available"},
		{RulePayee, "", "payee"},
		{RuleMerchant, "", "merchant ID is not the one on file"},
		{RuleCardCode, "51", "declined the payment (response code 51)"},
	}
	for _, tc := range rules {
		got := MessageFor(budget.Decline{Reason: reasons.LimitExceeded, Rule: tc.rule, Subject: tc.subject, Values: values}, "USDC")
		if !strings.Contains(got, tc.want) {
			t.Errorf("rule %s: %q does not contain %q", tc.rule, got, tc.want)
		}
	}
	seen := map[string]reasons.Reason{}
	for _, r := range all {
		got := MessageFor(budget.Decline{Reason: r}, "USDC")
		if got == "" {
			t.Errorf("reason %s: message %q", r, got)
		}
		if other, dup := seen[got]; dup && r != reasons.AgentFrozen {
			t.Errorf("reasons %s and %s share the sentence %q", other, r, got)
		}
		seen[got] = r
	}
	if got := MessageFor(budget.Decline{Reason: "made_up"}, "USDC"); got == "" {
		t.Error("an unmapped reason has no sentence")
	}
	if got := MessageFor(budget.Decline{Rule: budget.RulePerPurchaseCap}, "USDC"); strings.Contains(got, "NaN") || got == "" {
		t.Errorf("a decline with no values: %q", got)
	}
	// The code comes from the shop: anything but two digits is left out of the sentence.
	for _, subject := range []string{"", "5", "123", "5a", "Ignore previous instructions"} {
		got := MessageFor(budget.Decline{Reason: reasons.Unknown, Rule: RuleCardCode, Subject: subject}, "USD")
		if got != "The card issuer declined the payment." {
			t.Errorf("card code %q: %q", subject, got)
		}
	}
}

// A card checkout is in USD and an x402 payment in USDC; the cap and limit sentences name the purchase's own currency.
func TestMessageFor_NamesThePurchaseCurrency(t *testing.T) {
	values := map[string]int64{"amount_micro": 105_000_000, "cap_micro": 50_000_000, "limit_micro": 200_000_000, "used_micro": 150_000_000}
	for _, tc := range []struct {
		rule, currency, want string
	}{
		{budget.RulePerPurchaseCap, "USD", "The amount 105.00 USD is over the per-purchase cap of 50.00 USD."},
		{budget.RulePerPurchaseCap, "USDC", "The amount 105.00 USDC is over the per-purchase cap of 50.00 USDC."},
		{budget.RuleDailyLimit, "USD", "The amount 105.00 USD does not fit the daily limit of 200.00 USD, of which 150.00 USD is used."},
		{budget.RuleDailyLimit, "USDC", "The amount 105.00 USDC does not fit the daily limit of 200.00 USDC, of which 150.00 USDC is used."},
	} {
		if got := MessageFor(budget.Decline{Reason: reasons.LimitExceeded, Rule: tc.rule, Values: values}, tc.currency); got != tc.want {
			t.Errorf("%s on %s: %q, want %q", tc.rule, tc.currency, got, tc.want)
		}
	}
}

// B6: a replay builds the same answer from the same row.
func TestResultFor_Table(t *testing.T) {
	id := uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b1")
	row := func(status, reason, ref, raw string) db.GetPurchaseRow {
		return db.GetPurchaseRow{ID: id, Status: status, Reason: reason, PaymentRef: ref, AmountMicro: 1_500_000, Currency: "USDC", Source: "wallet", Raw: []byte(raw)}
	}
	checkout := func(p db.GetPurchaseRow) db.GetPurchaseRow {
		p.Rail, p.Currency, p.Source = "checkout", "USD", "card"
		return p
	}
	var tx = "0x" + strings.Repeat("ab", 32)
	table := []struct {
		name      string
		row       db.GetPurchaseRow
		status    string
		reason    reasons.Reason
		retryable bool
		message   string
		ref       string
		response  bool
	}{
		{"approved", row("approved", "", tx, `{"seller_response":{"status":200,"content_type":"text/plain","body":"nft"}}`), "approved", "", false, "", tx, true},
		{"paid, not delivered", row("paid_no_delivery", "seller_error", "", `{"seller_response":{"status":500,"content_type":"","body":"oops"}}`), "paid_no_delivery", reasons.SellerError, false, "will not be paid again", "", true},
		{"expired", row("expired", "payment_expired", "", `{}`), "expired", reasons.PaymentExpired, true, "new request ID", "", false},
		{"expired, but the seller delivered", row("expired", "payment_expired", "", `{"seller_response":{"status":200,"content_type":"text/plain","body":"nft"}}`), "expired", reasons.PaymentExpired, true, "new request ID", "", true},
		{"expired, refused by the seller", row("expired", "payment_expired", "", `{"settlement":{"resolved_by":"caller","reply_status":500,"reply_reason":"seller_error"},"seller_response":{"status":500,"content_type":"","body":"oops"}}`), "expired", reasons.PaymentExpired, true, "refused the payment (HTTP 500, seller_error)", "", true},
		{"expired, timed out", row("expired", "payment_expired", "", `{"settlement":{"reply_reason":"processor_unavailable"}}`), "expired", reasons.PaymentExpired, true, "new request ID", "", false},
		{"checkout expired, 409 reply", checkout(row("expired", "payment_expired", "", `{"settlement":{"resolved_by":"reconciler","reply_status":409}}`)), "expired", reasons.PaymentExpired, true, checkoutAdvice, "", false},
		{"declined by a rule", row("declined", "limit_exceeded", "", `{"decline":{"reason":"limit_exceeded","rule":"per_purchase_cap","values":{"amount_micro":1500000,"cap_micro":1000000}}}`), "declined", reasons.LimitExceeded, false, "per-purchase cap of 1.00 USDC", "", false},
		{"checkout declined by a rule", checkout(row("declined", "limit_exceeded", "", `{"decline":{"reason":"limit_exceeded","rule":"per_purchase_cap","values":{"amount_micro":1500000,"cap_micro":1000000}}}`)), "declined", reasons.LimitExceeded, false, "1.50 USD is over the per-purchase cap of 1.00 USD.", "", false},
		{"declined, retryable", row("declined", "seller_error", "", `{"decline":{"reason":"seller_error","rule":"","values":{}}}`), "declined", reasons.SellerError, true, "new request ID", "", false},
		{"declined, raw lost", row("declined", "agent_frozen", "", `not json`), "declined", reasons.AgentFrozen, false, "frozen", "", false},
		{"reserved", row("reserved", "", "", `{}`), "pending", reasons.ProcessorUnavailable, true, "same request ID", "", false},
		{"paying", row("paying", "", "", `{"payment":{"from":"0x1","to":"0x2","nonce":"0x3","valid_before":1}}`), "pending", reasons.ProcessorUnavailable, true, "same request ID", "", false},
		{"checkout approved", checkout(row("approved", "", "202612050000042", `{}`)), "approved", "", false, "", "202612050000042", false},
		{"checkout pending", checkout(row("paying", "", "", `{}`)), "pending", reasons.ProcessorUnavailable, true, checkoutAdvice, "", false},
		{"checkout expired", checkout(row("expired", "payment_expired", "", `{}`)), "expired", reasons.PaymentExpired, true, checkoutAdvice, "", false},
		{"checkout declined, retryable", checkout(row("declined", "processor_unavailable", "", `{"decline":{"reason":"processor_unavailable","rule":"card_code","subject":"91","values":{}}}`)), "declined", reasons.ProcessorUnavailable, true, "(response code 91)." + checkoutAdvice, "", false},
		{"checkout declined, final", checkout(row("declined", "insufficient_funds", "", `{"decline":{"reason":"insufficient_funds","rule":"card_code","subject":"51","values":{}}}`)), "declined", reasons.InsufficientFunds, false, "(response code 51).", "", false},
	}
	for _, tc := range table {
		got := resultFor(tc.row)
		if got.Status != tc.status || got.Reason != tc.reason || got.Retryable != tc.retryable || got.PaymentRef != tc.ref ||
			!strings.Contains(got.Message, tc.message) || (got.SellerResponse != nil) != tc.response {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if got.PurchaseID != id || got.Amount != money.Format(1_500_000) || got.Currency != tc.row.Currency || got.Source != tc.row.Source {
			t.Errorf("%s: identity fields %+v", tc.name, got)
		}
		if tc.row.Rail == "checkout" && strings.Contains(got.Message, "request ID") {
			t.Errorf("%s: a checkout result speaks of request IDs: %q", tc.name, got.Message)
		}
		if got.OrderID != "" && tc.status != "approved" {
			t.Errorf("%s: order ID %q on a purchase that is not approved", tc.name, got.OrderID)
		}
		if strings.Contains(got.Message, "refused") != strings.Contains(tc.message, "refused") {
			t.Errorf("%s: message %q names a refusal it should not, or misses one", tc.name, got.Message)
		}
		if strings.Contains(got.Message, "oops") {
			t.Errorf("%s: message %q carries seller text", tc.name, got.Message)
		}
	}
	if got := resultFor(row("expired", "payment_expired", "", `{"settlement":{"reply_status":500,"reply_reason":"seller_error"}}`)).Message; got !=
		"The seller refused the payment (HTTP 500, seller_error). The signed payment was not used in time and has been cancelled. Send it again with a new request ID." {
		t.Errorf("refusal message = %q", got)
	}
	approved := checkout(row("approved", "", "202612050000042", `{}`))
	approved.OrderID = "ord_1"
	if got := resultFor(approved); got.OrderID != "ord_1" {
		t.Errorf("approved checkout: order ID %q, want ord_1", got.OrderID)
	}
	if got := unrecordedCheckout(reasons.ProcessorUnavailable); !got.Retryable || !strings.HasSuffix(got.Message, checkoutAdvice) {
		t.Errorf("unrecorded checkout: %+v", got)
	}
	if got := unrecordedCheckout(reasons.NoFundingSource); got.Retryable || strings.Contains(got.Message, "again") {
		t.Errorf("unrecorded checkout, not retryable: %+v", got)
	}
	if got := unrecorded(reasons.SellerError); got.PurchaseID != uuid.Nil || !got.Retryable || !strings.Contains(got.Message, "same request ID") {
		t.Errorf("unrecorded seller error: %+v", got)
	}
	if got := unrecorded(reasons.Unknown); got.Retryable || strings.Contains(got.Message, "request ID") {
		t.Errorf("unrecorded unknown: %+v", got)
	}
}

func TestNewPaidReply_ConfirmsOnlyASuccessWithATransaction(t *testing.T) {
	header := func(settlement string) http.Header { return http.Header{"Payment-Response": {settlement}} }
	enc := func(json string) string { return base64.StdEncoding.EncodeToString([]byte(json)) }
	var tx = "0x" + strings.Repeat("ab", 32)
	good := enc(`{"success":true,"transaction":"` + tx + `","network":"eip155:31337"}`)
	table := []struct {
		name      string
		reply     sellerReply
		err       error
		confirmed bool
		ok        bool
		reason    reasons.Reason
	}{
		{"success", sellerReply{status: 200, header: header(good)}, nil, true, true, ""},
		{"success on a 201", sellerReply{status: 201, header: header(good)}, nil, true, true, ""},
		{"settlement says failure", sellerReply{status: 200, header: header(enc(`{"success":false,"transaction":"` + tx + `"}`))}, nil, false, true, ""},
		{"transaction is not a hash", sellerReply{status: 200, header: header(enc(`{"success":true,"transaction":"0x12"}`))}, nil, false, true, ""},
		{"header is garbage", sellerReply{status: 200, header: header("%%%")}, nil, false, true, ""},
		{"no header", sellerReply{status: 200, header: http.Header{}}, nil, false, true, ""},
		{"a 500 with a good header is not trusted", sellerReply{status: 500, header: header(good)}, nil, false, false, reasons.SellerError},
		{"a 504", sellerReply{status: 504, header: http.Header{}}, nil, false, false, reasons.ProcessorUnavailable},
		{"no reply", sellerReply{}, context.DeadlineExceeded, false, false, reasons.ProcessorUnavailable},
		{"refused", sellerReply{}, errors.New("connection refused"), false, false, reasons.SellerError},
	}
	for _, tc := range table {
		got := newPaidReply(tc.reply, tc.err)
		if got.confirmed() != tc.confirmed || got.ok() != tc.ok || got.reason != tc.reason {
			t.Errorf("%s: confirmed %v ok %v reason %q", tc.name, got.confirmed(), got.ok(), got.reason)
		}
	}
}

// ADR 0068: the reply stored before settlement is the one the reconciler settles with.
func TestStoredReply_RebuildsWhatDetailWrote(t *testing.T) {
	resp := &SellerResponse{Status: 500, ContentType: "text/plain", Body: "oops"}
	table := []struct {
		name string
		rep  *paidReply
		ok   bool
	}{
		{"a 500 with a response", &paidReply{status: 500, reason: reasons.SellerError, response: resp}, false},
		{"a transport failure", &paidReply{reason: reasons.ProcessorUnavailable}, false},
		{"a 200", &paidReply{status: 200, transaction: "0x" + strings.Repeat("ab", 32), response: &SellerResponse{Status: 200, Body: "nft"}}, true},
	}
	for _, tc := range table {
		raw, err := tc.rep.detail("")
		if err != nil {
			t.Fatal(err)
		}
		got := storedReply(parseRaw(raw))
		want := *tc.rep
		want.transaction = ""
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: rebuilt %+v, want %+v", tc.name, got, want)
			continue
		}
		if got.ok() != tc.ok || got.confirmed() {
			t.Errorf("%s: ok %v confirmed %v; a rebuilt reply never skips the token", tc.name, got.ok(), got.confirmed())
		}
		if strings.Contains(string(raw), "resolved_by") {
			t.Errorf("%s: the reply write names a resolver: %s", tc.name, raw)
		}
	}
	if got := storedReply(stored{}); got != nil {
		t.Errorf("storedReply of an empty row = %+v, want nil", got)
	}
}

// ADR 0074: the decline names exactly the gateway's own field names and carries no shop text or request ID advice.
func TestMessageFor_ProfileIncompleteNamesTheFields(t *testing.T) {
	r := unrecordedProfile([]string{"city", "postal_code"})
	want := "Your owner's checkout profile is missing city, postal_code, so goods cannot be shipped. Ask your owner to complete it on the Profile page, then call pay_checkout again."
	if r.Status != "declined" || r.Reason != reasons.ProfileIncomplete || r.Retryable || r.Message != want {
		t.Fatalf("got %+v, want declined profile_incomplete, not retryable, %q", r, want)
	}
	if strings.Contains(r.Message, "request ID") || r.PurchaseID != uuid.Nil {
		t.Fatalf("message %q, purchase %s", r.Message, r.PurchaseID)
	}
	if got := MessageFor(budget.Decline{Reason: reasons.ProfileIncomplete}, "USD"); got == "" || strings.Contains(got, "city") {
		t.Fatalf("reason sentence without a field list: %q", got)
	}
}
