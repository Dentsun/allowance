package x402_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/x402"
)

const asset = "0x5FbDB2315678afecb367f032d93F642f64180aa3"

func header(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func required(accepts ...map[string]any) map[string]any {
	return map[string]any{
		"x402Version": 2,
		"error":       "PAYMENT-SIGNATURE header is required",
		"resource":    map[string]any{"url": "https://seller.example/nft/stamp-01", "description": "a stamp", "mimeType": "application/json"},
		"accepts":     accepts,
	}
}

func option(over map[string]any) map[string]any {
	o := map[string]any{
		"scheme": "exact", "network": "eip155:31337", "amount": "1500000", "asset": asset,
		"payTo": "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", "maxTimeoutSeconds": 60,
		"extra": map[string]any{"name": "USDC", "version": "2"},
	}
	for k, v := range over {
		o[k] = v
	}
	return o
}

func TestParsePaymentRequired_ReadsTheV2Shape(t *testing.T) {
	pr, err := x402.ParsePaymentRequired(header(t, required(option(nil))))
	if err != nil {
		t.Fatal(err)
	}
	if pr.Resource.URL != "https://seller.example/nft/stamp-01" || len(pr.Accepts) != 1 {
		t.Fatalf("parsed %+v", pr)
	}
	o := pr.Accepts[0]
	if o.Scheme != "exact" || o.Network != "eip155:31337" || o.Amount != "1500000" || o.MaxTimeoutSeconds != 60 {
		t.Fatalf("option %+v", o)
	}
}

func TestParsePaymentRequired_Rejects(t *testing.T) {
	v1 := required(option(nil))
	v1["x402Version"] = 1
	noAccepts := required()
	big := base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"error":"` + strings.Repeat("a", 70<<10) + `"}`))
	for name, h := range map[string]string{
		"empty":       "",
		"not base64":  "%%%not base64%%%",
		"not json":    base64.StdEncoding.EncodeToString([]byte("nope")),
		"version 1":   header(t, v1),
		"no accepts":  header(t, noAccepts),
		"trailing":    base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2,"accepts":[{}]} x`)),
		"oversize":    big,
		"null accept": header(t, map[string]any{"x402Version": 2, "accepts": nil}),
	} {
		if _, err := x402.ParsePaymentRequired(h); err == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
}

func TestSelect_FirstExactOptionOnTheConfiguredChainAndAsset(t *testing.T) {
	pr, err := x402.ParsePaymentRequired(header(t, required(
		option(map[string]any{"scheme": "upto"}),
		option(map[string]any{"network": "eip155:8453"}),
		option(map[string]any{"asset": "0x0000000000000000000000000000000000000001"}),
		option(map[string]any{"extra": map[string]any{"name": "USDC", "version": "2", "assetTransferMethod": "permit2"}}),
		option(map[string]any{"amount": "7", "asset": strings.ToLower(asset)}),
		option(map[string]any{"amount": "8"}),
	)))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := pr.Select("eip155:31337", asset)
	if !ok || got.Amount != "7" {
		t.Fatalf("Select = %+v, %v; want the amount 7 option", got, ok)
	}
	if _, ok := pr.Select("eip155:1", asset); ok {
		t.Fatal("selected an option on another chain")
	}
}

func TestAmountMicro(t *testing.T) {
	for in, want := range map[string]int64{"1": 1, "1500000": 1500000, "9223372036854775807": 9223372036854775807} {
		got, err := (x402.Requirements{Amount: in}).AmountMicro()
		if err != nil || got != want {
			t.Errorf("AmountMicro(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "0", "-1", "+1", "1.5", "1e6", " 1", "0x10", "9223372036854775808", "01"} {
		if _, err := (x402.Requirements{Amount: in}).AmountMicro(); err == nil {
			t.Errorf("AmountMicro(%q) accepted", in)
		}
	}
}

func TestPayment_RoundTripsThroughTheHeader(t *testing.T) {
	pr, _ := x402.ParsePaymentRequired(header(t, required(option(nil))))
	want := x402.PaymentPayload{
		X402Version: 2,
		Resource:    &pr.Resource,
		Accepted:    pr.Accepts[0],
		Payload: x402.ExactEVMPayload{
			Signature:     "0xabcd",
			Authorization: x402.Authorization{From: "0x1", To: "0x2", Value: "1500000", ValidAfter: "0", ValidBefore: "1740672154", Nonce: "0x" + strings.Repeat("ab", 32)},
		},
	}
	h, err := x402.EncodePayment(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := x402.ParsePayment(h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Payload != want.Payload || got.Accepted.Amount != "1500000" || string(got.Accepted.Extra) != string(want.Accepted.Extra) || got.X402Version != 2 {
		t.Fatalf("round trip lost data: %+v", got)
	}
	raw, _ := base64.StdEncoding.DecodeString(h)
	if !strings.Contains(string(raw), `"validBefore":"1740672154"`) {
		t.Fatalf("validBefore is not a decimal string: %s", raw)
	}
}

func TestParsePayment_Rejects(t *testing.T) {
	for name, h := range map[string]string{
		"empty":      "",
		"not base64": "***",
		"version 1":  header(t, map[string]any{"x402Version": 1, "accepted": option(nil), "payload": map[string]any{}}),
		"no payload": header(t, map[string]any{"x402Version": 2, "accepted": option(nil)}),
	} {
		if _, err := x402.ParsePayment(h); err == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
}

func TestSettlement_RoundTripAndNetwork(t *testing.T) {
	h, err := x402.EncodeSettlement(x402.Settlement{Success: true, Transaction: "0xabc", Network: x402.Network(31337), Payer: "0x1"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := x402.ParseSettlement(h)
	if err != nil || !s.Success || s.Transaction != "0xabc" || s.Network != "eip155:31337" {
		t.Fatalf("settlement %+v, %v", s, err)
	}
	if _, err := x402.ParseSettlement("***"); err == nil {
		t.Fatal("garbage parsed")
	}
}

func TestSelect_TransferMethodDefaultsOnlyWhenExtraIsAbsentOrUnnamed(t *testing.T) {
	for name, tc := range map[string]struct {
		extra any
		want  bool
	}{
		"no extra":            {nil, true},
		"extra without field": {map[string]any{"name": "USDC"}, true},
		"eip3009":             {map[string]any{"assetTransferMethod": "eip3009"}, true},
		"permit2":             {map[string]any{"assetTransferMethod": "permit2"}, false},
		"field not a string":  {map[string]any{"assetTransferMethod": 5}, false},
		"extra not an object": {"USDC", false},
	} {
		o := option(nil)
		if tc.extra == nil {
			delete(o, "extra")
		} else {
			o["extra"] = tc.extra
		}
		pr, err := x402.ParsePaymentRequired(header(t, required(o)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := pr.Select("eip155:31337", asset); ok != tc.want {
			t.Errorf("%s: Select ok = %v, want %v", name, ok, tc.want)
		}
	}
}
