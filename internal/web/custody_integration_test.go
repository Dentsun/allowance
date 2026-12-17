//go:build integration

package web_test

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest/ownersign"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/purchasetest"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// ADR 0101 on the pages, over the real API and purchases service: the create form makes an owner-held agent, and the
// confirm form carries the owner's signature to the API's signed confirm.

var (
	signToken  = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	signDomain = wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: signToken}
	signPayee  = common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
)

// domainChain answers the domain read and fails the test on anything that would sign or read a payment: the page's
// confirm only starts the payment, which the rig counts.
type domainChain struct{ t *testing.T }

func (domainChain) Domain(context.Context) (wallet.Domain, error) { return signDomain, nil }

func (c domainChain) SignX402(context.Context, string, string, x402.Requirements, uuid.UUID) (x402.ExactEVMPayload, error) {
	c.t.Error("a payment was signed")
	return x402.ExactEVMPayload{}, errors.New("unexpected")
}

func (c domainChain) SignAuthorization(context.Context, string, wallet.Authorization) ([]byte, error) {
	c.t.Error("an authorization was signed")
	return nil, errors.New("unexpected")
}

func (c domainChain) AuthorizationUsed(context.Context, string, [32]byte) (bool, error) {
	c.t.Error("the chain was asked about a nonce")
	return false, errors.New("unexpected")
}

func (domainChain) Invalidate(string) {}

// signingRig is a rig whose API has the purchases service behind the payment read and the signed confirm.
func signingRig(t *testing.T, maxConns int) (*rig, wallet.Keystore) {
	t.Helper()
	sealer, err := wallet.NewKeystore(testKey, "signed payments")
	if err != nil {
		t.Fatal(err)
	}
	r := newRigGateway(t, maxConns, nil, false, true, func(d *api.Deps) {
		d.Withdrawals = purchases.NewService(d.Pool, clock.System{}, budget.NewService(d.Pool, clock.System{}, fixedBalance(12_500_000)), domainChain{t}, sealer,
			d.FingerprintKey, purchases.Settings{ChainID: signDomain.ChainID, Token: signToken})
	})
	return r, sealer
}

// ownerHeldAgent signs an owner up and creates an owner-held agent for a generated key through the create form.
func ownerHeldAgent(t *testing.T, r *rig, email string) (*http.Cookie, string, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cookie := signUp(t, r.site, email)
	form := url.Values{"name": {"own wallet"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.test"}, "confirm": {"never"},
		"custody": {"owner"}, "wallet_address": {crypto.PubkeyToAddress(key.PublicKey).Hex()}, "idem": {"create-" + email}}
	created := post(r.site, "/agents", form, cookie)
	m := agentLink.FindStringSubmatch(get(r.site, "/agents", cookie).Body.String())
	if !agentKeyPattern.MatchString(created.Body.String()) || m == nil {
		t.Fatalf("create = %d: %s", created.Code, created.Body)
	}
	return cookie, m[1], key
}

// signedForm reads the payment through the page route, as sign.js does, signs it with key and returns the confirm form.
func signedForm(t *testing.T, r *rig, cookie *http.Cookie, agent string, purchase uuid.UUID, key *ecdsa.PrivateKey, idem string) url.Values {
	t.Helper()
	rec := get(r.site, "/agents/"+agent+"/purchases/"+purchase.String()+"/payment", cookie)
	var td struct {
		Message map[string]any `json:"message"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &td) != nil {
		t.Fatalf("payment = %d %s", rec.Code, rec.Body)
	}
	sig, err := ownersign.SignTypedData(key, rec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return url.Values{"idem": {idem}, "valid_before": {td.Message["validBefore"].(string)}, "signature": {sig}}
}

func TestCreateForm_Custody_OwnerNeedsAnAddress_Stored(t *testing.T) {
	r, _ := signingRig(t, 4)
	cookie := signUp(t, r.site, "no-address@example.com")
	form := url.Values{"name": {"no address"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "custody": {"owner"}, "idem": {"create-none"}}
	if body := post(r.site, "/agents", form, cookie).Body.String(); !strings.Contains(body, "enter your wallet&#39;s address") || r.count("agents") != 0 {
		t.Fatalf("no address: %d agents: %s", r.count("agents"), body)
	}
	_, id, key := ownerHeldAgent(t, r, "own@example.com")
	want := "owner " + crypto.PubkeyToAddress(key.PublicKey).Hex() + " 0"
	if got := r.text(t, "select a.wallet_custody || ' ' || a.wallet_address || ' ' || r.confirm_above_micro::text from agents a join rules r on r.agent_id = a.id where a.id = $1", id); got != want {
		t.Errorf("stored %s, want %s (the form's never is not sent: an owner-held agent always confirms)", got, want)
	}
}

func TestAgentPage_OwnerHeld_ConfirmRoute_DuplicateAndConcurrent(t *testing.T) {
	t.Run("the same form twice and twenty times starts one payment", func(t *testing.T) {
		r, sealer := signingRig(t, 2)
		cookie, id, key := ownerHeldAgent(t, r, "sign-dup@example.com")
		pid := purchasetest.WaitingOwnerHeld(t, r.pool, clock.System{}, fixedBalance(12_500_000), sealer, uuid.MustParse(id), signPayee.Hex())
		page := get(r.site, "/agents/"+id, cookie).Body.String()
		if !strings.Contains(page, "Sign and confirm") || !strings.Contains(page, `/purchases/`+pid.String()+`/payment"`) {
			t.Fatalf("the page offers no Sign and confirm for the waiting purchase: %s", page)
		}
		form := signedForm(t, r, cookie, id, pid, key, "sign-form")
		twice, burst := submitTwiceAndTwentyAtOnce(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", form, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Confirmed.") {
				t.Fatalf("submit %d = %d, want the page saying Confirmed.: %s", i+1, rec.Code, rec.Body)
			}
			if strings.Contains(strings.ToLower(rec.Body.String()), strings.ToLower(form.Get("signature")[2:130])) {
				t.Fatal("the reply page shows the signature")
			}
		}
		if n := r.started.Load(); n != 1 {
			t.Errorf("%d payments started, want 1", n)
		}
		if got := r.text(t, "select status || ' ' || (confirmed_at is not null)::text from purchases where id = $1", pid); got != "reserved true" {
			t.Errorf("purchase = %s, want reserved and confirmed", got)
		}
	})

	t.Run("twenty forms with their own keys make one winner", func(t *testing.T) {
		r, sealer := signingRig(t, 2)
		cookie, id, key := ownerHeldAgent(t, r, "sign-race@example.com")
		pid := purchasetest.WaitingOwnerHeld(t, r.pool, clock.System{}, fixedBalance(12_500_000), sealer, uuid.MustParse(id), signPayee.Hex())
		form := signedForm(t, r, cookie, id, pid, key, "")
		recs := make([]*httptest.ResponseRecorder, 20)
		var wg sync.WaitGroup
		for i := range recs {
			wg.Go(func() {
				f := url.Values{"idem": {"race-" + uuid.NewString()}, "valid_before": form["valid_before"], "signature": form["signature"]}
				recs[i] = post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", f, cookie)
			})
		}
		wg.Wait()
		won := 0
		for _, rec := range recs {
			switch {
			case strings.Contains(rec.Body.String(), "Confirmed."):
				won++
			case !strings.Contains(rec.Body.String(), "no longer waiting"):
				t.Errorf("%d: neither a win nor the refusal sentence: %s", rec.Code, rec.Body)
			}
		}
		if won != 1 || r.started.Load() != 1 {
			t.Errorf("%d winners and %d payments, want 1 and 1", won, r.started.Load())
		}
	})

	t.Run("a signature by another key is refused and the purchase keeps waiting", func(t *testing.T) {
		r, sealer := signingRig(t, 4)
		cookie, id, _ := ownerHeldAgent(t, r, "sign-wrong@example.com")
		pid := purchasetest.WaitingOwnerHeld(t, r.pool, clock.System{}, fixedBalance(12_500_000), sealer, uuid.MustParse(id), signPayee.Hex())
		other, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		body := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", signedForm(t, r, cookie, id, pid, other, "wrong-key"), cookie).Body.String()
		if !strings.Contains(body, "did not match this payment") || strings.Contains(body, "Confirmed.") {
			t.Errorf("a signature by another key: %s", body)
		}
		plain := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"no-signature"}}, cookie).Body.String()
		if !strings.Contains(plain, "allowancectl purchase payment") {
			t.Errorf("a confirm with no signature should name the CLI: %s", plain)
		}
		if got := r.text(t, "select status from purchases where id = $1", pid); got != "awaiting_confirmation" || r.started.Load() != 0 {
			t.Errorf("purchase %s, %d payments started, want it waiting and none", got, r.started.Load())
		}
	})
}
