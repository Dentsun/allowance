//go:build integration

package purchases_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
)

// An address nobody here owns, for what a seller or a model might name.
const (
	otherPayee = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	deliveryTo = "0x90F79bf6EB2c4f870365E785982E1f101E93b906"
	attacker   = "0x15d34AAf54267DB7D7c367839AAf71A00a2C6A65"
)

func (r *rig) descriptorRow(host string) (db.SellerDescriptor, bool) {
	r.t.Helper()
	d, err := r.q.GetSellerDescriptor(context.Background(), host)
	return d, err == nil
}

// B15: the first payment to a host reads its descriptor; the next ones, and the other agents', reuse the stored row.
func TestDescriptor_FetchedOnceAndCached(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), true)
	a := r.agent(agentOpts{})
	b := r.agent(agentOpts{})

	for i, agent := range []db.Agent{a, a, b} {
		if res := r.pay(agent, s.url("/nft/1"), fmt.Sprintf("cache-%d", i)); res.Status != "approved" {
			t.Fatalf("payment %d: %+v", i, res)
		}
	}
	if n := s.descriptorHits.Load(); n != 1 {
		t.Fatalf("the descriptor was fetched %d times, want once", n)
	}
	d, ok := r.descriptorRow(s.descriptorKey())
	if !ok || d.MerchantID != "SHOP0000001" || d.Category != "5651" || !strings.EqualFold(d.PayeeAddress, payTo.Hex()) || !d.DeliverTo || d.ApiVersion != "2026-04-17" {
		t.Fatalf("stored descriptor = %+v (found %v)", d, ok)
	}
}

// B4, B15: a seller with no descriptor (404) is allowed by its host alone, and the miss is remembered too.
func TestDescriptor_MissIsCachedAndPaymentGoesOnByHost(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	for i := range 2 {
		if res := r.pay(a, s.url("/nft/1"), fmt.Sprintf("miss-%d", i)); res.Status != "approved" {
			t.Fatalf("payment %d: %+v", i, res)
		}
	}
	if n := s.descriptorHits.Load(); n != 1 {
		t.Fatalf("a 404 was fetched %d times, want once", n)
	}
	if d, ok := r.descriptorRow(s.descriptorKey()); !ok || d.MerchantID != "" || d.PayeeAddress != "" || d.Category != "" || d.DeliverTo {
		t.Fatalf("a miss should be stored empty: %+v (found %v)", d, ok)
	}
}

// B7, B15: the stored row is fresh for an hour; after that the next payment reads the seller again and picks up a new payee.
func TestDescriptor_RefetchedAfterTheCacheExpires(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", otherPayee, false)
	a := r.agent(agentOpts{})

	if res := r.pay(a, s.url("/nft/1"), "ttl-1"); res.Status != "declined" || res.Reason != reasons.PaymentMismatch {
		t.Fatalf("the descriptor names another payee, so the first payment must be refused: %+v", res)
	}
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), false)
	if res := r.pay(a, s.url("/nft/1"), "ttl-2"); res.Reason != reasons.PaymentMismatch {
		t.Fatalf("the stored row is still fresh, so the old payee still counts: %+v", res)
	}
	r.clk.Advance(time.Hour + time.Minute)
	if res := r.pay(a, s.url("/nft/1"), "ttl-3"); res.Status != "approved" {
		t.Fatalf("after the cache expired the new payee should match: %+v", res)
	}
	if n := s.descriptorHits.Load(); n != 2 {
		t.Fatalf("the descriptor was fetched %d times, want 2", n)
	}
}

// B7: the 402 offer must pay the descriptor's payee. Nothing is signed or sent when it does not.
func TestDescriptor_PayeeMismatch_PaymentMismatch(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", otherPayee, false)
	a := r.agent(agentOpts{})

	res := r.pay(a, s.url("/nft/1"), "mismatch-1")
	if res.Status != "declined" || res.Reason != reasons.PaymentMismatch || res.Retryable {
		t.Fatalf("result = %+v", res)
	}
	p := r.purchase(a, "mismatch-1")
	if p.Status != "declined" || p.ReservationStatus != "released" || len(p.Signed) != 0 || r.used(a) != 0 || s.signed.Load() != 0 || r.onChain(a) != 10*unit {
		t.Fatalf("purchase %+v, counter %d, signed requests %d, wallet %d", p, r.used(a), s.signed.Load(), r.onChain(a))
	}
}

// B7: the payee the owner has on file for the host wins over the descriptor's.
func TestDescriptor_OwnersPayeeOnFileWins(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", otherPayee, false)
	a := r.agent(agentOpts{payee: strings.ToLower(payTo.Hex())})

	if res := r.pay(a, s.url("/nft/1"), "onfile-1"); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
}

// The descriptor's category goes into the rules: a blocked category declines before anything is signed.
func TestDescriptor_CategoryFeedsTheBlockedCategoryRule(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), false)
	a := r.agent(agentOpts{blocked: []string{"5651"}})

	res := r.pay(a, s.url("/nft/1"), "cat-1")
	if res.Status != "declined" || res.Reason != reasons.SellerNotAllowed || s.signed.Load() != 0 {
		t.Fatalf("result = %+v, signed requests %d", res, s.signed.Load())
	}
	if p := r.purchase(a, "cat-1"); !strings.Contains(p.Raw, "blocked_category") {
		t.Fatalf("raw = %s, want the blocked_category rule", p.Raw)
	}
}

// B7, B15: a descriptor that cannot be read stops the payment before anything is stored, and is not remembered.
func TestDescriptor_UnreadableDescriptorRefusesAndIsNotCached(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		body          string
		wantReason    reasons.Reason
		wantRetryable bool
	}{
		{"server error", http.StatusInternalServerError, "", reasons.SellerError, true},
		{"gateway timeout", http.StatusGatewayTimeout, "", reasons.ProcessorUnavailable, true},
		{"bad payee", http.StatusOK, `{"x402":{"pay_to":"not-an-address"}}`, reasons.SellerError, true},
		{"deliver_to as a string", http.StatusOK, `{"x402":{"deliver_to":"yes"}}`, reasons.SellerError, true},
		{"category as a number", http.StatusOK, `{"category":5651}`, reasons.SellerError, true},
		{"cut short", http.StatusOK, `{"x402":{"pay_to":"0x`, reasons.SellerError, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			s.setDescriptor(c.status, c.body)
			a := r.agent(agentOpts{})

			res := r.pay(a, s.url("/nft/1"), "bad-desc")
			if res.Status != "declined" || res.Reason != c.wantReason || res.Retryable != c.wantRetryable {
				t.Fatalf("result = %+v", res)
			}
			if r.purchaseCount(a) != 0 || s.probes.Load() != 0 || s.signed.Load() != 0 {
				t.Fatalf("nothing should be written or sent: %d purchases, %d probes, %d payments", r.purchaseCount(a), s.probes.Load(), s.signed.Load())
			}
			if _, ok := r.descriptorRow(s.descriptorKey()); ok {
				t.Fatal("a failed fetch was cached")
			}
		})
	}
}

// B4, B15: a site that answers every path with a page is not publishing a descriptor: it is a seller known by its host.
func TestDescriptor_PageThatIsNotJSONCountsAsNoDescriptor(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptor(http.StatusOK, "<html>welcome</html>")
	a := r.agent(agentOpts{})
	if res := r.pay(a, s.url("/nft/1"), "page-1"); res.Status != "approved" {
		t.Fatalf("result = %+v", res)
	}
	if d, ok := r.descriptorRow(s.descriptorKey()); !ok || d.PayeeAddress != "" || d.DeliverTo {
		t.Fatalf("stored descriptor = %+v (found %v), want an empty row", d, ok)
	}
}

// B7: a descriptor with a category the rules cannot take refuses the payment instead of being stored.
func TestDescriptor_LongCategoryIsRefused(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", strings.Repeat("x", 65), payTo.Hex(), false)
	a := r.agent(agentOpts{})
	if res := r.pay(a, s.url("/nft/1"), "long-cat"); res.Reason != reasons.SellerError || r.purchaseCount(a) != 0 {
		t.Fatalf("result = %+v, purchases %d", res, r.purchaseCount(a))
	}
}

// B15: many first payments at once store one row and all go through.
func TestDescriptor_ConcurrentFirstContactStoresOneRow(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), false)
	const n = 5
	agents := make([]db.Agent, n)
	for i := range agents {
		agents[i] = r.agent(agentOpts{})
	}
	var wg sync.WaitGroup
	results := make([]purchases.Result, n)
	for i := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = <-r.payAsync(context.Background(), agents[i], s.url("/nft/1"), "first-contact")
		}()
	}
	wg.Wait()
	for i, res := range results {
		if res.Status != "approved" {
			t.Fatalf("payment %d: %+v", i, res)
		}
	}
	var rows int
	if err := r.pool.QueryRow(context.Background(), "select count(*) from seller_descriptors").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("%d descriptor rows (%v), want 1", rows, err)
	}
}

// B15, ADR 0018: the delivery address is never the model's. The shop reads deliver_to from the body of a POST, so the
// gateway writes that body itself, from the owner's record, and sends the same one on both requests.
func TestPayX402_ModelDeliverToIgnored(t *testing.T) {
	for _, c := range []struct {
		name, ownerAddress, want string
	}{
		{"owner's delivery address", strings.ToLower(deliveryTo), strings.ToLower(deliveryTo)},
		{"agent's wallet when the owner has none", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), true)
			a := r.agent(agentOpts{})
			r.setDelivery(c.ownerAddress)
			want := c.want
			if want == "" {
				want = a.WalletAddress
			}

			r.syncClock()
			res, err := r.svc.Pay(context.Background(), a, purchases.Input{
				URL: s.url("/v1/nfts/1/purchase"), RequestID: "deliver-1", Method: http.MethodPost, Body: `{"deliver_to":"` + attacker + `","extra":1}`,
			})
			if err != nil || res.Status != "approved" {
				t.Fatalf("result = %+v, err %v", res, err)
			}
			seen := s.requestsSeen()
			wantBody := `{"deliver_to":"` + want + `"}`
			if len(seen) != 2 || !seen[1].signed || seen[0].signed {
				t.Fatalf("requests = %+v, want a probe and a paid request", seen)
			}
			for i, q := range seen {
				if q.method != http.MethodPost || q.body != wantBody {
					t.Errorf("request %d: %s %q, want POST %q", i, q.method, q.body, wantBody)
				}
				if strings.Contains(strings.ToLower(q.body), strings.ToLower(attacker)) {
					t.Errorf("request %d carries the model's address", i)
				}
			}
		})
	}
}

// A seller whose descriptor does not offer delivery, and a GET, are sent as the agent asked.
func TestPayX402_BodyUntouchedWithoutDeliverTo(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), false)
	a := r.agent(agentOpts{})

	res, err := r.svc.Pay(context.Background(), a, purchases.Input{URL: s.url("/nft/1"), RequestID: "plain-1", Method: http.MethodPost, Body: `{"note":"hi"}`})
	if err != nil || res.Status != "approved" {
		t.Fatalf("result = %+v, err %v", res, err)
	}
	for i, q := range s.requestsSeen() {
		if q.body != `{"note":"hi"}` {
			t.Errorf("request %d body = %q, want the agent's", i, q.body)
		}
	}
}

// B7, B15: the first payment by an any_seller agent, with nothing stored, reads the descriptor, checks the payee against it and
// replaces the body with the delivery address.
func TestDescriptor_AnySellerFirstPaymentFetches(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setDescriptorFields("SHOP0000001", "5651", otherPayee, true)
	a := r.agent(agentOpts{sellers: []string{}, anySeller: true})

	if res := r.pay(a, s.url("/nft/1"), "any-1"); res.Status != "declined" || res.Reason != reasons.PaymentMismatch {
		t.Fatalf("the descriptor names another payee, so the payment must be refused: %+v", res)
	}
	if n := s.descriptorHits.Load(); n != 1 {
		t.Fatalf("the descriptor was fetched %d times, want once", n)
	}
	s.setDescriptorFields("SHOP0000001", "5651", payTo.Hex(), true)
	r.clk.Advance(time.Hour + time.Minute)
	r.setDelivery(deliveryTo)
	res, err := r.svc.Pay(context.Background(), a, purchases.Input{URL: s.url("/v1/nfts/1/purchase"), RequestID: "any-2", Method: http.MethodPost, Body: `{"deliver_to":"` + attacker + `"}`})
	if err != nil || res.Status != "approved" {
		t.Fatalf("result = %+v, err %v", res, err)
	}
	for i, q := range s.requestsSeen() {
		if q.method == http.MethodPost && strings.Contains(strings.ToLower(q.body), strings.ToLower(attacker)) {
			t.Errorf("request %d carries the model's address", i)
		}
	}
}

// B7, B15: another port on the shop's host name has its own row, so whatever answers there cannot switch off the payee check
// for the real shop.
func TestDescriptor_OtherPortCannotOverwriteTheShopsRow(t *testing.T) {
	r := newRig(t)
	shop := newSeller(t, r.anvil)
	shop.setDescriptorFields("SHOP0000001", "5651", otherPayee, false)
	other := newSeller(t, r.anvil)
	a := r.agent(agentOpts{})

	if res := r.pay(a, other.url("/nft/1"), "port-1"); res.Status != "approved" {
		t.Fatalf("a seller with no descriptor is paid on its host: %+v", res)
	}
	if res := r.pay(a, shop.url("/nft/1"), "port-2"); res.Reason != reasons.PaymentMismatch {
		t.Fatalf("the shop's own descriptor must still apply: %+v", res)
	}
}
