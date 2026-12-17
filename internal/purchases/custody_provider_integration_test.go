//go:build integration

package purchases_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
)

// ADR 0102: a provider-held agent pays unattended, its custody provider signing, and a provider that does not answer
// declines the purchase with a retryable reason before anything is sent.

func TestPay_ProviderHeld_PaysUnattended(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{providerHeld: true}) // the rules never ask

	res := r.pay(a, s.url("/nft/1"), "provider-1")
	if res.Status != "approved" || res.PaymentRef == "" {
		t.Fatalf("result = %+v, want approved", res)
	}
	if s.signed.Load() != 1 || r.cdp.Signs() != 1 {
		t.Fatalf("the seller saw %d payments and the provider signed %d times, want 1 and 1", s.signed.Load(), r.cdp.Signs())
	}
	if !r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(res.PurchaseID)) {
		t.Error("the purchase's authorization was not used on the chain")
	}
	if got := r.onChain(a); got != 10*unit-1_500_000 {
		t.Errorf("wallet holds %d, want exactly 1.50 less than 10", got)
	}
}

func TestCDP_ProviderDown_PaymentDeclinesRetryable(t *testing.T) {
	for name, fault := range map[string]func(*cdpfake.Fake){
		"fails":  func(f *cdpfake.Fake) { f.Fail(http.StatusServiceUnavailable) },
		"stalls": func(f *cdpfake.Fake) { f.Stall(10 * time.Second) }, // well past the client's timeout
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })

			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{providerHeld: true})
			fault(r.cdp)

			res := r.pay(a, s.url("/nft/1"), "down")
			if res.Status != "declined" || res.Reason != reasons.ProcessorUnavailable || !res.Retryable {
				t.Fatalf("result = %+v, want declined processor_unavailable, retryable", res)
			}
			if s.signed.Load() != 0 || r.cdp.Signs() != 0 || r.reservationOf(res.PurchaseID) != "released" || r.onChain(a) != 10*unit {
				t.Fatalf("seller saw %d payments, provider signed %d times, reservation %s, wallet %d", s.signed.Load(), r.cdp.Signs(), r.reservationOf(res.PurchaseID), r.onChain(a))
			}
			if p := r.purchase(a, "down"); p.Status != "declined" || len(p.Signed) != 0 {
				t.Fatalf("purchase %s with %d bytes of signed payment, want declined with none", p.Status, len(p.Signed))
			}
			wantTypes(t, r, res.PurchaseID, "purchase.declined")
			if strings.Contains(res.Message, cdpfake.LeakMarker) || strings.Contains(logs.String(), cdpfake.LeakMarker) {
				t.Error("the provider's text reached the result or the logs")
			}
		})
	}
}
