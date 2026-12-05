package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

var (
	asset = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	payTo = common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
)

type fakeSettler struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeSettler) Settle(context.Context, wallet.Authorization, []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return "0xabc", f.err
}

func (f *fakeSettler) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func testConfig() config {
	return config{chainID: 31337, asset: asset, payTo: payTo, priceMicros: 1_500_000}
}

func get(t *testing.T, h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// payment signs the first option of the seller's 402 the way a client would, then lets mutate break it.
func payment(t *testing.T, h http.Handler, mutate func(*x402.PaymentPayload)) string {
	t.Helper()
	rec := get(t, h, "/nft/stamp-01", nil)
	pr, err := x402.ParsePaymentRequired(rec.Header().Get(x402.HeaderRequired))
	if err != nil {
		t.Fatal(err)
	}
	opt, ok := pr.Select(x402.Network(31337), asset.Hex())
	if !ok {
		t.Fatal("no usable option")
	}
	priv := crypto.Keccak256([]byte("seller test buyer"))
	k, _ := crypto.ToECDSA(priv)
	from := crypto.PubkeyToAddress(k.PublicKey)
	a := wallet.Authorization{From: from, To: payTo, Value: 1_500_000, ValidBefore: uint64(time.Now().Unix()) + 60, Nonce: wallet.Nonce(uuid.UUID{15: 1})} //nolint:gosec // positive
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: asset}
	d := dom.Digest(a)
	sig, err := crypto.Sign(d[:], k)
	if err != nil {
		t.Fatal(err)
	}
	sig[64] += 27
	p := x402.PaymentPayload{X402Version: 2, Resource: &pr.Resource, Accepted: opt, Payload: x402.ExactEVMPayload{Signature: "0x" + hex.EncodeToString(sig), Authorization: a.Wire()}}
	if mutate != nil {
		mutate(&p)
	}
	h2, err := x402.EncodePayment(p)
	if err != nil {
		t.Fatal(err)
	}
	return h2
}

func TestSeller_AnswersWith402AndAReadableOffer(t *testing.T) {
	h := newSeller(testConfig(), &fakeSettler{}).handler()
	rec := get(t, h, "/nft/stamp-01", nil)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", rec.Code)
	}
	pr, err := x402.ParsePaymentRequired(rec.Header().Get(x402.HeaderRequired))
	if err != nil {
		t.Fatal(err)
	}
	o := pr.Accepts[0]
	if o.Scheme != "exact" || o.Network != "eip155:31337" || o.Amount != "1500000" || !strings.EqualFold(o.Asset, asset.Hex()) || !strings.EqualFold(o.PayTo, payTo.Hex()) || o.MaxTimeoutSeconds != 60 {
		t.Fatalf("offer %+v", o)
	}
	if !strings.HasSuffix(pr.Resource.URL, "/nft/stamp-01") {
		t.Fatalf("resource %+v", pr.Resource)
	}
}

func TestSeller_ASignedPaymentGets200WithASettlement(t *testing.T) {
	s := &fakeSettler{}
	h := newSeller(testConfig(), s).handler()
	rec := get(t, h, "/nft/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, nil)})
	if rec.Code != http.StatusOK || s.count() != 1 {
		t.Fatalf("status %d after %d settlements, want 200 after 1: %s", rec.Code, s.count(), rec.Body)
	}
	st, err := x402.ParseSettlement(rec.Header().Get(x402.HeaderResponse))
	if err != nil || !st.Success || st.Transaction != "0xabc" || st.Network != "eip155:31337" {
		t.Fatalf("settlement %+v, %v", st, err)
	}
	if !strings.Contains(rec.Body.String(), "stamp-01") {
		t.Fatalf("body %s", rec.Body)
	}
}

func TestSeller_RefusesWhatDoesNotMatchTheOffer(t *testing.T) {
	cases := map[string]struct {
		mutate func(*x402.PaymentPayload)
		status int
	}{
		"a lower amount":     {func(p *x402.PaymentPayload) { p.Accepted.Amount = "1" }, http.StatusPaymentRequired},
		"another payee":      {func(p *x402.PaymentPayload) { p.Accepted.PayTo = asset.Hex() }, http.StatusPaymentRequired},
		"another network":    {func(p *x402.PaymentPayload) { p.Accepted.Network = "eip155:1" }, http.StatusPaymentRequired},
		"authorized to else": {func(p *x402.PaymentPayload) { p.Payload.Authorization.To = asset.Hex() }, http.StatusPaymentRequired},
		"authorized less":    {func(p *x402.PaymentPayload) { p.Payload.Authorization.Value = "1" }, http.StatusPaymentRequired},
		"a broken nonce":     {func(p *x402.PaymentPayload) { p.Payload.Authorization.Nonce = "0x1" }, http.StatusBadRequest},
		"a short signature":  {func(p *x402.PaymentPayload) { p.Payload.Signature = "0x1234" }, http.StatusBadRequest},
	}
	for name, c := range cases {
		s := &fakeSettler{}
		h := newSeller(testConfig(), s).handler()
		rec := get(t, h, "/nft/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, c.mutate)})
		if rec.Code != c.status || s.count() != 0 {
			t.Errorf("%s: status %d after %d settlements, want %d after 0", name, rec.Code, s.count(), c.status)
		}
	}
	h := newSeller(testConfig(), &fakeSettler{}).handler()
	if rec := get(t, h, "/nft/stamp-01", map[string]string{x402.HeaderSignature: "***"}); rec.Code != http.StatusBadRequest {
		t.Errorf("garbage header: status %d, want 400", rec.Code)
	}
}

func TestSeller_ASettlementFailureIs402WithAReason(t *testing.T) {
	h := newSeller(testConfig(), &fakeSettler{err: errors.New("execution reverted")}).handler()
	rec := get(t, h, "/nft/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, nil)})
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", rec.Code)
	}
	st, err := x402.ParseSettlement(rec.Header().Get(x402.HeaderResponse))
	if err != nil || st.Success || st.ErrorReason == "" || strings.Contains(st.ErrorReason, "reverted") {
		t.Fatalf("settlement %+v, %v: the reason must be a fixed word, not the node's text", st, err)
	}
}

func TestSeller_HealthzIsOpen(t *testing.T) {
	h := newSeller(testConfig(), &fakeSettler{}).handler()
	if rec := get(t, h, "/healthz", nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestLoadConfig(t *testing.T) {
	env := map[string]string{"SELLER_ASSET": asset.Hex(), "SELLER_PAY_TO": payTo.Hex()}
	c, err := loadConfig(func(k string) string { return env[k] })
	if err != nil || c.chainID != 31337 || c.priceMicros != 1_500_000 || c.listen != "127.0.0.1:8080" || c.rpcURL != "http://localhost:8546" {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	for name, over := range map[string]map[string]string{
		"no asset":   {"SELLER_ASSET": ""},
		"bad payee":  {"SELLER_PAY_TO": "seller"},
		"bad chain":  {"SELLER_CHAIN_ID": "x"},
		"zero price": {"SELLER_PRICE_MICROS": "0"},
		"bad price":  {"SELLER_PRICE_MICROS": strconv.Itoa(-5)},
	} {
		e := map[string]string{}
		for k, v := range env {
			e[k] = v
		}
		for k, v := range over {
			e[k] = v
		}
		if _, err := loadConfig(func(k string) string { return e[k] }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSeller_HoldPathOffersAShortWindowAndNeverSettles(t *testing.T) {
	s := &fakeSettler{}
	h := newSeller(testConfig(), s).handler()
	rec := get(t, h, "/hold/stamp-01", nil)
	pr, err := x402.ParsePaymentRequired(rec.Header().Get(x402.HeaderRequired))
	if rec.Code != http.StatusPaymentRequired || err != nil || pr.Accepts[0].MaxTimeoutSeconds != holdTimeoutSeconds {
		t.Fatalf("offer: status %d, %+v, %v; want 402 with a %d-second window", rec.Code, pr, err, holdTimeoutSeconds)
	}
	rec = get(t, h, "/hold/stamp-01", map[string]string{x402.HeaderSignature: payment(t, h, nil)})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(x402.HeaderResponse) != "" || s.count() != 0 {
		t.Fatalf("paid: status %d, settlement header %q, %d settlements; want 503, none, 0", rec.Code, rec.Header().Get(x402.HeaderResponse), s.count())
	}
}
