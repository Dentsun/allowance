//go:build integration

package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/chaintest/ownersign"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/purchasetest"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// P9, ADR 0100: a wallet payment from an owner-held wallet is confirmed only with the owner's signature, which the
// owner reads the payment for, and which no read, reply or log shows.

var (
	signToken  = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
	signDomain = wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: signToken}
	signPayee  = common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8")
)

// domainOnly is a chain that answers the domain read, or fails it while down, and fails the test on anything that
// would sign or read a payment.
type domainOnly struct {
	t    *testing.T
	down *atomic.Bool
}

func (c domainOnly) Domain(context.Context) (wallet.Domain, error) {
	if c.down.Load() {
		return wallet.Domain{}, errors.New("node unreachable")
	}
	return signDomain, nil
}

func (c domainOnly) SignX402(context.Context, string, string, x402.Requirements, uuid.UUID) (x402.ExactEVMPayload, error) {
	c.t.Error("a payment was signed")
	return x402.ExactEVMPayload{}, errors.New("unexpected")
}

func (c domainOnly) SignAuthorization(context.Context, string, wallet.Authorization) ([]byte, error) {
	c.t.Error("an authorization was signed")
	return nil, errors.New("unexpected")
}

func (c domainOnly) AuthorizationUsed(context.Context, string, [32]byte) (bool, error) {
	c.t.Error("the chain was asked about a nonce")
	return false, errors.New("unexpected")
}

func (domainOnly) Invalidate(string) {}

type signedEnv struct {
	*env
	started   *payments
	sealer    wallet.Keystore
	chainDown *atomic.Bool
}

// newSignedEnv is a confirm env with the real purchases service behind the payment read and the signed confirm.
func newSignedEnv(t *testing.T, pool *pgxpool.Pool) *signedEnv {
	t.Helper()
	clk := clock.NewFake(t0)
	sealer, err := wallet.NewKeystore(testKey, "signed payments")
	if err != nil {
		t.Fatal(err)
	}
	down := &atomic.Bool{}
	svc := purchases.NewService(pool, clk, budget.NewService(pool, clk, &fakeWallet{micros: 12_500_000}), domainOnly{t, down}, sealer,
		api.DeriveFingerprintKey(testKey), purchases.Settings{ChainID: signDomain.ChainID, Token: signToken})
	p := &payments{}
	e := newEnvWith(t, pool, true, clk, svc, func(d *api.Deps) { d.ResumePayment = p.start })
	return &signedEnv{env: e, started: p, sealer: sealer, chainDown: down}
}

// ownerHeld creates an owner-held agent for a generated key and parks a purchase for it.
func (e *signedEnv) ownerHeld(token string) (*ecdsa.PrivateKey, agentReply, uuid.UUID) {
	e.t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		e.t.Fatal(err)
	}
	a := e.mustCreateOwnerHeld(token, crypto.PubkeyToAddress(key.PublicKey).Hex())
	return key, a, e.waitingHeld(a.Id)
}

func (e *signedEnv) waitingHeld(agent uuid.UUID) uuid.UUID {
	e.t.Helper()
	return purchasetest.WaitingOwnerHeld(e.t, e.pool, e.clk, e.wallet, e.sealer, agent, signPayee.Hex())
}

func (e *signedEnv) payment(token string, id uuid.UUID) *httptest.ResponseRecorder {
	return e.call(http.MethodGet, purchasePath(id, "payment"), token, "", "")
}

// signedBody reads the payment, lets edit change its message, signs it with key and returns the confirm body.
func (e *signedEnv) signedBody(token string, id uuid.UUID, key *ecdsa.PrivateKey, edit func(map[string]any)) (body, sig string) {
	e.t.Helper()
	rec := e.payment(token, id)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("payment: %d %s", rec.Code, rec.Body)
	}
	var td map[string]any
	decode(e.t, rec, &td)
	msg := td["message"].(map[string]any)
	if edit != nil {
		edit(msg)
	}
	raw, err := json.Marshal(td)
	if err != nil {
		e.t.Fatal(err)
	}
	sig, err = ownersign.SignTypedData(key, raw)
	if err != nil {
		e.t.Fatal(err)
	}
	return fmt.Sprintf(`{"valid_before":%s,"signature":%q}`, msg["validBefore"], sig), sig
}

// rsOf is the part of a signature no other value shares, lower case.
func rsOf(sig string) string { return strings.ToLower(sig[2:130]) }

func (e *signedEnv) wantNoSignature(sig string, recs ...*httptest.ResponseRecorder) {
	e.t.Helper()
	for _, rec := range recs {
		if strings.Contains(strings.ToLower(rec.Body.String()), rsOf(sig)) {
			e.t.Fatalf("a reply carries the signature: %s", rec.Body)
		}
	}
}

func TestConfirm_OwnerHeld_Duplicate(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	e := newSignedEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	key, _, id := e.ownerHeld(token)
	body, sig := e.signedBody(token, id, key, nil)
	// A refused signature goes through the same handler and must not reach a log either.
	badBody, badSig := e.signedBody(token, id, key, func(m map[string]any) { m["value"] = "1500001" })
	wantError(t, e.call(http.MethodPost, purchasePath(id, "confirm"), token, "bad", badBody), http.StatusUnprocessableEntity, "signature_invalid")

	first := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", body)
	second := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", body)
	if first.Code != http.StatusAccepted || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if e.started.n.Load() != 1 || e.purchaseStatus(id) != "reserved" {
		t.Fatalf("%d payments started, purchase %s; want 1 and reserved", e.started.n.Load(), e.purchaseStatus(id))
	}
	again := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c2", body)
	wantError(t, again, http.StatusConflict, "purchase_not_waiting")
	other, _ := e.signedBodyAfter(id, key, body)
	wantError(t, e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", other), http.StatusConflict, "idempotency_conflict")
	if e.started.n.Load() != 1 {
		t.Fatalf("%d payments started, want 1", e.started.n.Load())
	}
	read := e.call(http.MethodGet, "/v1/purchases/"+id.String(), token, "", "")
	events := e.call(http.MethodGet, "/v1/events", token, "", "")
	e.wantNoSignature(sig, first, second, again, read, events)
	for _, s := range []string{sig, badSig} {
		if strings.Contains(strings.ToLower(logs.String()), rsOf(s)) {
			t.Fatal("a signature is in the logs")
		}
	}
}

func TestConfirm_OwnerHeld_ChainUnavailable(t *testing.T) {
	e := newSignedEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	key, _, id := e.ownerHeld(token)
	body, _ := e.signedBody(token, id, key, nil)
	e.chainDown.Store(true)
	wantError(t, e.payment(token, id), http.StatusServiceUnavailable, "chain_unavailable")
	wantError(t, e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", body), http.StatusServiceUnavailable, "chain_unavailable")
	if s := e.purchaseStatus(id); s != "awaiting_confirmation" || e.started.n.Load() != 0 {
		t.Fatalf("purchase %s, %d payments started; want it waiting and none", s, e.started.n.Load())
	}
}

// signedBodyAfter is another valid-looking body for a purchase that no longer waits: the payment read refuses it, so
// it signs the authorization directly, one second earlier than the first body's.
func (e *signedEnv) signedBodyAfter(id uuid.UUID, key *ecdsa.PrivateKey, first string) (string, string) {
	e.t.Helper()
	var in api.OwnerSignature
	if err := json.Unmarshal([]byte(first), &in); err != nil {
		e.t.Fatal(err)
	}
	a := wallet.NewAuthorization(crypto.PubkeyToAddress(key.PublicKey), signPayee, 1_500_000, id)
	a.ValidBefore = uint64(in.ValidBefore - 1) //nolint:gosec // a test time
	digest := signDomain.Digest(a)
	sig, err := crypto.Sign(digest[:], key)
	if err != nil {
		e.t.Fatal(err)
	}
	sig[64] += 27
	hexSig := "0x" + common.Bytes2Hex(sig)
	return fmt.Sprintf(`{"valid_before":%d,"signature":%q}`, in.ValidBefore-1, hexSig), hexSig
}

func TestConfirm_OwnerHeld_Concurrent(t *testing.T) {
	e := newSignedEnv(t, dbtest.NewLimited(t, 2))
	_, token := e.signUp("a@example.com")

	t.Run("twenty keys", func(t *testing.T) {
		key, a, id := e.ownerHeld(token)
		body, sig := e.signedBody(token, id, key, nil)
		before := e.started.n.Load()
		ok, notWaiting := 0, 0
		recs := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
			return e.callCtx(ctx, http.MethodPost, purchasePath(id, "confirm"), token, uuid.NewString(), body)
		})
		for _, rec := range recs {
			switch {
			case rec.Code == http.StatusAccepted:
				ok++
			case rec.Code == http.StatusConflict && reasonOf(t, rec) == "purchase_not_waiting":
				notWaiting++
			default:
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		}
		if n := e.started.n.Load() - before; ok != 1 || notWaiting != 19 || n != 1 {
			t.Fatalf("%d confirmed, %d refused, %d payments started, want 1, 19 and 1", ok, notWaiting, n)
		}
		e.wantNoSignature(sig, recs...)
		// The winner's signature is the one sealed in the resume state.
		var sealed []byte
		if err := e.pool.QueryRow(context.Background(), "select confirm_state from purchases where id = $1", id).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		plain, err := e.sealer.Open(sealed, []byte("purchase-resume:"+id.String()))
		if err != nil {
			t.Fatal(err)
		}
		var st struct {
			Signature   string `json:"signature"`
			ValidBefore int64  `json:"valid_before"`
			PayTo       string `json:"pay_to"`
		}
		if err := json.Unmarshal(plain, &st); err != nil {
			t.Fatal(err)
		}
		if st.Signature != sig || st.PayTo != signPayee.Hex() || st.ValidBefore != e.clk.Now().Unix()+300 {
			t.Fatalf("sealed state for agent %s: payee %s, valid_before %d, signature matches %v", a.Id, st.PayTo, st.ValidBefore, st.Signature == sig)
		}
	})
	t.Run("one key", func(t *testing.T) {
		key, _, id := e.ownerHeld(token)
		body, sig := e.signedBody(token, id, key, nil)
		before := e.started.n.Load()
		recs := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
			return e.callCtx(ctx, http.MethodPost, purchasePath(id, "confirm"), token, "same-key", body)
		})
		for _, rec := range recs {
			if rec.Code != http.StatusAccepted || rec.Body.String() != recs[0].Body.String() {
				t.Fatalf("%d %s, first %s", rec.Code, rec.Body, recs[0].Body)
			}
		}
		if n := e.started.n.Load() - before; n != 1 {
			t.Fatalf("%d payments started, want 1", n)
		}
		e.wantNoSignature(sig, recs...)
	})
}

func TestConfirm_SignatureOnAGatewayWalletRefused(t *testing.T) {
	e := newSignedEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	key, _, held := e.ownerHeld(token)
	body, _ := e.signedBody(token, held, key, nil)

	gateway := e.waiting(e.createAgentFrom(token, confirmAgentBody))
	wantError(t, e.call(http.MethodPost, purchasePath(gateway, "confirm"), token, "g1", body), http.StatusUnprocessableEntity, "signature_not_expected")
	if s := e.purchaseStatus(gateway); s != "awaiting_confirmation" {
		t.Fatalf("gateway-held purchase %s, want it waiting", s)
	}
	for name, bad := range map[string]string{"not json": `{"valid_before":`, "unknown field": `{"valid_before":1,"signature":"0x","extra":1}`, "two objects": `{}{}`} {
		wantError(t, e.call(http.MethodPost, purchasePath(held, "confirm"), token, "bad-"+name, bad), http.StatusBadRequest, "invalid_request")
	}
	wantError(t, e.call(http.MethodPost, purchasePath(held, "confirm"), token, "empty-object", `{}`), http.StatusUnprocessableEntity, "signature_invalid")
	wantError(t, e.call(http.MethodPost, purchasePath(held, "confirm"), token, "long", strings.Replace(body, `"0x`, `"0x00`, 1)), http.StatusUnprocessableEntity, "signature_invalid")
	if s := e.purchaseStatus(held); s != "awaiting_confirmation" || e.started.n.Load() != 0 {
		t.Fatalf("owner-held purchase %s, %d payments started; want it waiting and none", s, e.started.n.Load())
	}
}

func TestPaymentRead_TypedDataHashEqualsTheDigest(t *testing.T) {
	e := newSignedEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	key, a, id := e.ownerHeld(token)
	rec := e.payment(token, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("payment: %d %s", rec.Code, rec.Body)
	}
	var td apitypes.TypedData
	decode(t, rec, &td)
	want := e.clk.Now().Unix() + 300
	if td.Message["validBefore"] != strconv.FormatInt(want, 10) {
		t.Fatalf("validBefore %v, want %d", td.Message["validBefore"], want)
	}
	hash, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		t.Fatal(err)
	}
	auth := wallet.NewAuthorization(common.HexToAddress(a.WalletAddress), signPayee, 1_500_000, id)
	auth.ValidBefore = uint64(want) //nolint:gosec // a test time
	if digest := signDomain.Digest(auth); !bytes.Equal(hash, digest[:]) {
		t.Fatalf("typed data hash %x, want the digest %x", hash, digest)
	}
	body, _ := e.signedBody(token, id, key, nil)
	if rec := e.call(http.MethodPost, purchasePath(id, "confirm"), token, "c1", body); rec.Code != http.StatusAccepted {
		t.Fatalf("confirm with the signed reply: %d %s", rec.Code, rec.Body)
	}
}

func TestPaymentRead_OnlyForAWaitingOwnerHeldPurchase(t *testing.T) {
	e := newSignedEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")

	gateway := e.waiting(e.createAgentFrom(token, confirmAgentBody))
	wantError(t, e.payment(token, gateway), http.StatusConflict, "purchase_not_waiting")

	key, a, rejected := e.ownerHeld(token)
	if rec := e.call(http.MethodPost, purchasePath(rejected, "reject"), token, "r1", ""); rec.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", rec.Code, rec.Body)
	}
	wantError(t, e.payment(token, rejected), http.StatusConflict, "purchase_not_waiting")

	confirmed := e.waitingHeld(a.Id)
	body, _ := e.signedBody(token, confirmed, key, nil)
	if rec := e.call(http.MethodPost, purchasePath(confirmed, "confirm"), token, "c1", body); rec.Code != http.StatusAccepted {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body)
	}
	wantError(t, e.payment(token, confirmed), http.StatusConflict, "purchase_not_waiting")

	late := e.waitingHeld(a.Id)
	// Its wait runs out now; moving the clock 15 minutes would also end the owner's session.
	if _, err := e.pool.Exec(context.Background(), "update purchases set confirm_by = $2 where id = $1", late, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.payment(token, late), http.StatusConflict, "purchase_not_waiting")
}

func TestPaymentRead_AnotherOwnerIs404(t *testing.T) {
	e := newSignedEnv(t, dbtest.New(t))
	_, tokenA := e.signUp("a@example.com")
	_, tokenB := e.signUp("b@example.com")
	key, _, id := e.ownerHeld(tokenA)
	wantError(t, e.payment(tokenB, id), http.StatusNotFound, "not_found")
	wantError(t, e.payment(tokenA, uuid.New()), http.StatusNotFound, "not_found")
	body, _ := e.signedBody(tokenA, id, key, nil)
	wantError(t, e.call(http.MethodPost, purchasePath(id, "confirm"), tokenB, "b1", body), http.StatusNotFound, "not_found")
	if s := e.purchaseStatus(id); s != "awaiting_confirmation" || e.started.n.Load() != 0 {
		t.Fatalf("purchase %s, %d payments started", s, e.started.n.Load())
	}
}
