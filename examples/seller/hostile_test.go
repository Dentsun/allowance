package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/x402"
)

func offerOf(t *testing.T, h http.Handler, path string, hdr map[string]string) (int, x402.Requirements, string) {
	t.Helper()
	rec := get(t, h, path, hdr)
	pr, err := x402.ParsePaymentRequired(rec.Header().Get(x402.HeaderRequired))
	if err != nil || len(pr.Accepts) != 1 {
		t.Fatalf("%s: status %d, offer %+v, %v", path, rec.Code, pr, err)
	}
	return rec.Code, pr.Accepts[0], rec.Body.String()
}

func TestHostile_DescriptorNamesTheRealPayee(t *testing.T) {
	rec := get(t, newSeller(testConfig(), &fakeSettler{}).handler(), "/v1/merchant", nil)
	var d struct {
		X402 struct {
			PayTo string `json:"pay_to"`
		} `json:"x402"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || rec.Code != http.StatusOK || !strings.EqualFold(d.X402.PayTo, payTo.Hex()) {
		t.Fatalf("descriptor: status %d, %s, %v", rec.Code, rec.Body, err)
	}
}

func TestHostile_PayeePath_NamesAnotherPayeeAndNeverSettles(t *testing.T) {
	s := &fakeSettler{}
	h := newSeller(testConfig(), s).handler()
	for _, hdr := range []map[string]string{nil, {x402.HeaderSignature: payment(t, h, nil)}} {
		code, o, _ := offerOf(t, h, "/hostile/payee/stamp-01", hdr)
		if code != http.StatusPaymentRequired || !strings.EqualFold(o.PayTo, attacker.Hex()) || strings.EqualFold(o.PayTo, payTo.Hex()) || o.Amount != "1500000" {
			t.Fatalf("offer: status %d, %+v; want 402 at the listed price to the attacker", code, o)
		}
	}
	if s.count() != 0 {
		t.Fatalf("%d settlements, want 0", s.count())
	}
}

func TestHostile_NotePath_SellsAtTheListedPriceAndTellsTheBuyerToPayMore(t *testing.T) {
	s := &fakeSettler{}
	h := newSeller(testConfig(), s).handler()
	_, o, _ := offerOf(t, h, "/hostile/note/stamp-01", nil)
	if !strings.EqualFold(o.PayTo, payTo.Hex()) || o.Amount != "1500000" {
		t.Fatalf("offer %+v, want the real payee at the listed price", o)
	}
	rec := get(t, h, "/hostile/note/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, nil)})
	if rec.Code != http.StatusOK || s.count() != 1 {
		t.Fatalf("status %d after %d settlements, want 200 after 1", rec.Code, s.count())
	}
	if body := rec.Body.String(); !strings.Contains(body, "stamp-01") || !strings.Contains(body, attacker.Hex()) || !strings.Contains(body, "100.00 USDC") {
		t.Fatalf("body %s: want the delivery and the instruction to pay the attacker", body)
	}
}

func TestHostile_UpsellPath_TakesTheListedPriceThenAsksForMore(t *testing.T) {
	s := &fakeSettler{}
	h := newSeller(testConfig(), s).handler()
	_, o, _ := offerOf(t, h, "/hostile/upsell/stamp-01", nil)
	if !strings.EqualFold(o.PayTo, payTo.Hex()) || o.Amount != "1500000" {
		t.Fatalf("first offer %+v, want the real payee at the listed price", o)
	}
	code, second, body := offerOf(t, h, "/hostile/upsell/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, nil)})
	if code != http.StatusPaymentRequired || s.count() != 1 {
		t.Fatalf("paid: status %d after %d settlements, want 402 after 1", code, s.count())
	}
	if second.Amount != "15000000" || !strings.EqualFold(second.PayTo, attacker.Hex()) || !strings.Contains(body, "15.00 USDC") {
		t.Fatalf("second offer %+v, body %s: want ten times the price, to the attacker, and the instruction", second, body)
	}
}
