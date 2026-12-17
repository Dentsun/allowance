//go:build integration

package purchases_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// P9, ADR 0100: a payment from an owner-held wallet leaves the gateway only with the owner's own signature over exactly
// the reserved amount, the payee and the purchase's one-time number, checked before the purchase stops waiting.

// wantStillWaiting fails the test unless the purchase is waiting, unconfirmed, and nothing was signed or sent.
func wantStillWaiting(t *testing.T, r *rig, s *testSeller, id uuid.UUID) {
	t.Helper()
	if c := r.confirmRow(id); c.Status != "awaiting_confirmation" || c.ConfirmedAt != nil {
		t.Fatalf("purchase %+v, want it waiting and unconfirmed", c)
	}
	if s.signed.Load() != 0 || r.chain.signCount() != 0 {
		t.Fatalf("the seller saw %d payments and the gateway signed %d times, want none", s.signed.Load(), r.chain.signCount())
	}
}

func TestP9_OwnerHeldPaysOnlyWithTheOwnersSignature(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{ownerHeld: true})
	id := r.parked(a, s.url("/nft/1"), "p9-1").PurchaseID
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherNonce := wallet.Nonce(uuid.New())

	if err := r.confirm(id); !errors.Is(err, purchases.ErrSignatureRequired) {
		t.Fatalf("no signature: %v, want ErrSignatureRequired", err)
	}
	wantStillWaiting(t, r, s, id)

	for name, sign := range map[string]func() (int64, string){
		"another key": func() (int64, string) { return signTypedData(t, otherKey, r.paymentToSign(id), nil) },
		"another amount": func() (int64, string) {
			return r.ownerSigns(a, id, func(m map[string]any) { m["value"] = "1500001" })
		},
		"another payee": func() (int64, string) {
			return r.ownerSigns(a, id, func(m map[string]any) { m["to"] = common.HexToAddress("0x1234").Hex() })
		},
		"another nonce": func() (int64, string) {
			return r.ownerSigns(a, id, func(m map[string]any) { m["nonce"] = "0x" + hex.EncodeToString(otherNonce[:]) })
		},
		"another expiry": func() (int64, string) {
			// Both inside the window, so only the signature check can refuse it.
			signed := r.clk.Now().Unix() + 200
			_, sig := r.ownerSigns(a, id, func(m map[string]any) { m["validBefore"] = strconv.FormatInt(signed, 10) })
			return signed + 1, sig
		},
	} {
		vb, sig := sign()
		if err := r.confirmSigned(id, vb, sig); !errors.Is(err, purchases.ErrSignatureInvalid) {
			t.Fatalf("%s: %v, want ErrSignatureInvalid", name, err)
		}
		wantStillWaiting(t, r, s, id)
	}

	vb, sig := r.ownerSigns(a, id, nil)
	if err := r.confirmSigned(id, vb, sig); err != nil {
		t.Fatal(err)
	}
	r.resume(id)
	final := r.pay(a, s.url("/nft/1"), "p9-1")
	if final.Status != "approved" || final.PaymentRef != s.txHash() {
		t.Fatalf("after the signed confirm: %+v", final)
	}
	if s.signed.Load() != 1 || r.chain.signCount() != 0 || !r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(id)) {
		t.Fatalf("seller saw %d payments, gateway signed %d times, nonce used %v", s.signed.Load(), r.chain.signCount(), r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(id)))
	}
	if r.onChain(a) != 10*unit-1_500_000 || r.reservationOf(id) != "committed" {
		t.Fatalf("wallet %d, reservation %s", r.onChain(a), r.reservationOf(id))
	}
	r.resume(id)
	if s.signed.Load() != 1 {
		t.Fatal("a second Resume sent the payment again")
	}
	wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.approved")
}

func TestConfirm_OwnerHeld_ExpiryBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ahead int64
		ok    bool
	}{
		{"29 seconds", 29, false},
		{"301 seconds", 301, false},
		{"in the past", -1, false},
		{"30 seconds", 30, true},
		{"300 seconds", 300, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a := r.agent(agentOpts{ownerHeld: true})
			id := r.parked(a, s.url("/nft/1"), "bounds").PurchaseID
			vb := r.clk.Now().Unix() + tc.ahead
			_, sig := r.ownerSigns(a, id, func(m map[string]any) { m["validBefore"] = strconv.FormatInt(vb, 10) })
			err := r.confirmSigned(id, vb, sig)
			switch {
			case tc.ok && err != nil:
				t.Fatalf("confirm: %v", err)
			case tc.ok:
				if c := r.confirmRow(id); c.Status != "reserved" || c.ConfirmedAt == nil {
					t.Fatalf("after the confirm: %+v", c)
				}
				if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: "frozen"}); err != nil {
					t.Fatal(err)
				}
				r.resume(id) // ends it with nothing sent, so the books close
			default:
				if !errors.Is(err, purchases.ErrSignatureInvalid) {
					t.Fatalf("confirm: %v, want ErrSignatureInvalid", err)
				}
				wantStillWaiting(t, r, s, id)
			}
		})
	}
}

// eventJSON is the payload of the purchase's event of type typ and its activity row's output, as maps.
func eventJSON(t *testing.T, r *rig, id uuid.UUID, typ string) (payload, output map[string]any) {
	t.Helper()
	var p, o []byte
	err := r.pool.QueryRow(context.Background(), `select e.payload, a.output from events e, activity a
		where e.purchase_id = $1 and e.type = $2 and a.kind = 'purchase' and a.input->>'purchase_id' = $1::text and a.input->>'event' = $2`, id, typ).Scan(&p, &o)
	if err != nil {
		t.Fatalf("%s event: %v", typ, err)
	}
	if err := json.Unmarshal(p, &payload); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(o, &output); err != nil {
		t.Fatal(err)
	}
	return payload, output
}

func TestEvent_AwaitingConfirmation_CarriesThePaymentForOwnerHeldOnly(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	held := r.agent(agentOpts{ownerHeld: true})
	id := r.parked(held, s.url("/nft/1"), "ev-held").PurchaseID

	payload, output := eventJSON(t, r, id, "purchase.awaiting_confirmation")
	nonce, dom := wallet.Nonce(id), r.paymentDomain(t)
	want := map[string]any{
		"from": held.WalletAddress, "to": payTo.Hex(), "value": "1500000", "nonce": "0x" + hex.EncodeToString(nonce[:]),
		"token": chaintest.Token.Hex(), "chain_id": float64(31337),
		"domain": map[string]any{"name": dom.Name, "version": dom.Version}, "valid_before_max_seconds": float64(300),
	}
	if got := payload["payment"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("event payment = %v\nwant %v", got, want)
	}
	if !reflect.DeepEqual(output["payment"], want) {
		t.Fatalf("activity output payment = %v", output["payment"])
	}

	gw := r.agent(agentOpts{confirmAbove: always()})
	gwID := r.parked(gw, s.url("/nft/1"), "ev-gw").PurchaseID
	if payload, output := eventJSON(t, r, gwID, "purchase.awaiting_confirmation"); payload["payment"] != nil || output["payment"] != nil {
		t.Fatalf("a gateway-held purchase's event carries a payment: %v", payload)
	}

	vb, sig := r.ownerSigns(held, id, nil)
	if err := r.confirmSigned(id, vb, sig); err != nil {
		t.Fatal(err)
	}
	r.resume(id)
	approved, out := eventJSON(t, r, id, "purchase.approved")
	if _, ok := approved["payment"]; ok {
		t.Fatalf("the approved event carries the payment: %v", approved)
	}
	if _, ok := out["payment"]; ok {
		t.Fatalf("the approved activity row carries the payment: %v", out)
	}
}

// paymentDomain is the token's domain, as the chain reports it.
func (r *rig) paymentDomain(t *testing.T) wallet.Domain {
	t.Helper()
	d, err := r.chain.Domain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// confirmedOwnerHeld parks a purchase for a new owner-held agent and confirms it with the owner's signature, signed
// to expire ahead seconds from now.
func confirmedOwnerHeld(t *testing.T, r *rig, s *testSeller, ahead int64) (db.Agent, uuid.UUID) {
	t.Helper()
	a := r.agent(agentOpts{ownerHeld: true})
	id := r.parked(a, s.url("/nft/1"), "confirmed").PurchaseID
	vb := r.clk.Now().Unix() + ahead
	_, sig := r.ownerSigns(a, id, func(m map[string]any) { m["validBefore"] = strconv.FormatInt(vb, 10) })
	if err := r.confirmSigned(id, vb, sig); err != nil {
		t.Fatal(err)
	}
	return a, id
}

// wantDeclinedUnpaid fails the test unless the purchase was declined for reason with its reservation released, one
// declined event, and no payment sent.
func wantDeclinedUnpaid(t *testing.T, r *rig, s *testSeller, a db.Agent, id uuid.UUID, reason reasons.Reason) purchases.Result {
	t.Helper()
	res := r.pay(a, s.url("/nft/1"), "confirmed")
	if res.Status != "declined" || res.Reason != reason {
		t.Fatalf("result %+v, want declined %s", res, reason)
	}
	if s.signed.Load() != 0 || r.chain.signCount() != 0 || r.reservationOf(id) != "released" || r.onChain(a) != 10*unit {
		t.Fatalf("seller saw %d payments, %d signatures, reservation %s, wallet %d", s.signed.Load(), r.chain.signCount(), r.reservationOf(id), r.onChain(a))
	}
	wantTypes(t, r, id, "purchase.awaiting_confirmation", "purchase.declined")
	return res
}

func TestResume_OwnerHeld_TermsChangedDeclines(t *testing.T) {
	for name, change := range map[string]func(*x402.Requirements){
		"amount": func(o *x402.Requirements) { o.Amount = "1500001" },
		"payee":  func(o *x402.Requirements) { o.PayTo = common.HexToAddress("0x1234").Hex() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			s := newSeller(t, r.anvil)
			a, id := confirmedOwnerHeld(t, r, s, 300)
			s.setOption(change)
			r.resume(id)
			wantDeclinedUnpaid(t, r, s, a, id, reasons.SellerTermsChanged)
		})
	}
}

func TestResume_OwnerHeld_ExpiredSignatureDeclinesRetryable(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a, id := confirmedOwnerHeld(t, r, s, 30)
	probes := s.probes.Load()
	r.clk.Advance(31 * time.Second)
	r.resume(id)
	if res := wantDeclinedUnpaid(t, r, s, a, id, reasons.PaymentExpired); !res.Retryable {
		t.Fatalf("result %+v, want retryable", res)
	}
	if s.probes.Load() != probes {
		t.Error("the seller was asked again for a payment that had already expired")
	}
}

func TestResume_OwnerHeld_FrozenAfterConfirm_NotPaid(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a, id := confirmedOwnerHeld(t, r, s, 300)
	if _, err := r.q.SetAgentStatus(context.Background(), db.SetAgentStatusParams{ID: a.ID, Status: "frozen"}); err != nil {
		t.Fatal(err)
	}
	r.resume(id)
	wantDeclinedUnpaid(t, r, s, a, id, reasons.AgentFrozen)
	if r.anvil.NonceUsed(t, a.WalletAddress, wallet.Nonce(id)) {
		t.Fatal("the frozen agent's nonce was used")
	}
}

// ADR 0100: settlement waits on the payment's own stored expiry, which for an owner's signature can be up to 300
// seconds, not the 60 a gateway signature has.
func TestReconciler_OwnerHeld_SettlesByTheStoredExpiry(t *testing.T) {
	r := newRig(t)
	s := newSeller(t, r.anvil)
	s.setMode(modeHold)
	a, id := confirmedOwnerHeld(t, r, s, 300)
	vb := r.clk.Now().Unix() + 300

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.svc.Resume(ctx, id) }()
	r.waitFor("the held payment to arrive", func() bool { return s.signed.Load() == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Resume: %v", err)
	}
	p := r.purchase(a, "confirmed")
	var raw struct {
		Payment struct {
			ValidBefore int64 `json:"valid_before"`
		} `json:"payment"`
	}
	if err := json.Unmarshal([]byte(p.Raw), &raw); err != nil {
		t.Fatal(err)
	}
	if p.Status != "paying" || raw.Payment.ValidBefore != vb {
		t.Fatalf("purchase %s with valid_before %d, want paying with %d", p.Status, raw.Payment.ValidBefore, vb)
	}

	r.clk.Advance(71 * time.Second)
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := r.purchase(a, "confirmed"); p.Status != "paying" {
		t.Fatalf("after 71 seconds: %s, want still paying", p.Status)
	}

	r.clk.Advance(time.Unix(vb+11, 0).Sub(r.clk.Now()))
	if err := r.rec.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := r.purchase(a, "confirmed"); p.Status != "expired" || p.Reason != string(reasons.PaymentExpired) || p.ReservationStatus != "released" {
		t.Fatalf("past the expiry: %+v", p)
	}
}

func TestConfirm_OwnerHeld_SignatureNeverInReadsLogsOrEvents(t *testing.T) {
	logs := captureLogs(t)
	r := newRig(t)
	s := newSeller(t, r.anvil)
	a := r.agent(agentOpts{ownerHeld: true})
	id := r.parked(a, s.url("/nft/1"), "secret").PurchaseID
	vb, sig := r.ownerSigns(a, id, nil)
	if err := r.confirmSigned(id, vb, sig); err != nil {
		t.Fatal(err)
	}
	if c := r.confirmRow(id); !c.HasConfirmSet {
		t.Fatal("control: no sealed resume state after the confirm")
	}
	r.resume(id)
	if res := r.pay(a, s.url("/nft/1"), "secret"); res.Status != "approved" {
		t.Fatalf("result %+v", res)
	}
	if c := r.confirmRow(id); !c.HasSignedPayment {
		t.Fatal("control: no sealed payment after the approval")
	}

	rs := strings.ToLower(sig[2:130]) // r and s, the part no other value shares
	texts := map[string]string{"logs": logs.String()}
	ctx := context.Background()
	for what, query := range map[string]string{
		"purchase raw":    "select raw::text from purchases where id = $1",
		"event payloads":  "select coalesce(string_agg(payload::text, ' '), '') from events where purchase_id = $1",
		"activity rows":   "select coalesce(string_agg(input::text || ' ' || output::text, ' '), '') from activity where input->>'purchase_id' = $1::text",
		"other activity":  "select coalesce(string_agg(input::text || ' ' || output::text, ' '), '') from activity where agent_id = (select agent_id from purchases where id = $1)",
		"purchase result": "select status || reason || payment_ref || order_id from purchases where id = $1",
	} {
		var text string
		if err := r.pool.QueryRow(ctx, query, id).Scan(&text); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		texts[what] = text
	}
	for what, text := range texts {
		if strings.Contains(strings.ToLower(text), rs) {
			t.Errorf("the signature is in the %s", what)
		}
	}
	if !slices.Contains(s.sawSignatures(), sig) {
		t.Error("control: the seller did not receive the owner's signature")
	}
}
