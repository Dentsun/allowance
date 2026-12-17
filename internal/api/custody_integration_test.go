//go:build integration

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
)

// ADR 0099: the custody kind is fixed on the agent. An owner-held agent's wallet is the owner's address; the gateway
// holds no key for it.

// ownerHeldBody creates an owner-held agent for the address; extra goes inside the rules object.
func ownerHeldBody(address, extra string) string {
	return `{"name":"Held","rules":{"per_purchase":"1.5","daily":"10","allowed_sellers":["seller.test"]` + extra +
		`},"wallet":{"custody":"owner","address":"` + address + `"}}`
}

func (e *env) mustCreateOwnerHeld(token, address string) agentReply {
	e.t.Helper()
	rec, a := e.createAgent(token, address+"-create", ownerHeldBody(address, ""))
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create owner-held agent: %d %s", rec.Code, rec.Body)
	}
	return a
}

func TestCreateAgent_Custody_OwnerHeldStoresNoKey(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	address := newAddress(t)
	rec, a := e.createAgent(token, "k1", ownerHeldBody(strings.ToLower(address), ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if a.WalletAddress != address || a.WalletCustody != api.WalletCustodyOwner || !keyPattern.MatchString(a.Key) {
		t.Fatalf("agent %+v: want the checksummed owner address, custody owner and a key", a.Agent)
	}
	if a.Rules.Confirm != api.Always {
		t.Errorf("confirm %q: a new owner-held agent asks about every purchase", a.Rules.Confirm)
	}
	if n := e.count("select count(*) from agents where id = $1 and wallet_custody = 'owner' and wallet_key_ref is null", a.Id); n != 1 {
		t.Error("the row is not owner-held with no key reference")
	}
	if n := e.count("select count(*) from wallet_keys"); n != 0 {
		t.Errorf("%d wallet key rows, want none", n)
	}
	if err := e.authenticate(a.Key); err != nil {
		t.Errorf("the agent key does not authenticate: %v", err)
	}
}

func TestCreateAgent_Custody_BadChecksumRefused(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	address := newAddress(t)
	// Flip the case of one letter: still hex, but its EIP-55 checksum no longer holds.
	i := strings.IndexAny(address[2:], "abcdefABCDEF") + 2
	flipped := address[:i] + string(rune(address[i])^0x20) + address[i+1:]
	for name, addr := range map[string]string{
		"bad-checksum": flipped,
		"empty":        "",
		"no-0x":        address[2:],
		"short":        address[:41],
		"zero":         "0x0000000000000000000000000000000000000000",
	} {
		wantError(t, e.call(http.MethodPost, "/v1/agents", token, name, ownerHeldBody(addr, "")), http.StatusBadRequest, "invalid_request")
	}
	wantError(t, e.call(http.MethodPost, "/v1/agents", token, "no-address",
		`{"name":"a","rules":{"per_purchase":"1","daily":"2"},"wallet":{"custody":"owner"}}`), http.StatusBadRequest, "invalid_request")
	wantError(t, e.call(http.MethodPost, "/v1/agents", token, "unknown-kind",
		`{"name":"a","rules":{"per_purchase":"1","daily":"2"},"wallet":{"custody":"bank"}}`), http.StatusBadRequest, "invalid_request")
	if n := e.count("select count(*) from agents"); n != 0 {
		t.Errorf("%d agents created", n)
	}
}

func TestCreateAgent_Custody_AddressAlreadyUsed(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	_, other := e.signUp("b@example.com")
	address := newAddress(t)
	e.mustCreateOwnerHeld(token, address)
	// The same address in another case, and from another owner, is the same wallet.
	wantError(t, e.call(http.MethodPost, "/v1/agents", other, "again", ownerHeldBody(strings.ToLower(address), "")), http.StatusConflict, "wallet_address_taken")
	gateway := e.mustCreateAgent(token)
	wantError(t, e.call(http.MethodPost, "/v1/agents", token, "a-gateway-wallet", ownerHeldBody(gateway.WalletAddress, "")), http.StatusConflict, "wallet_address_taken")
	if n := e.count("select count(*) from agents"); n != 2 {
		t.Errorf("%d agents, want 2", n)
	}
}

func TestCreateAgent_Custody_AddressWithoutOwnerCustodyRefused(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	address := newAddress(t)
	for _, kind := range []string{"gateway", "provider"} {
		body := `{"name":"a","rules":{"per_purchase":"1","daily":"2"},"wallet":{"custody":"` + kind + `","address":"` + address + `"}}`
		wantError(t, e.call(http.MethodPost, "/v1/agents", token, kind, body), http.StatusBadRequest, "invalid_request")
	}
	rec, a := e.createAgent(token, "plain-gateway", `{"name":"a","rules":{"per_purchase":"1","daily":"2"},"wallet":{"custody":"gateway"}}`)
	if rec.Code != http.StatusCreated || a.WalletCustody != api.WalletCustodyGateway || a.WalletAddress == address {
		t.Fatalf("custody gateway with no address: %d %s", rec.Code, rec.Body)
	}
	if n := e.count("select count(*) from wallet_keys"); n != 1 {
		t.Errorf("%d wallet key rows, want the gateway-held agent's one", n)
	}
}

func TestCreateAgent_Custody_ProviderNotOffered(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	wantError(t, e.call(http.MethodPost, "/v1/agents", token, "p",
		`{"name":"a","rules":{"per_purchase":"1","daily":"2"},"wallet":{"custody":"provider"}}`), http.StatusConflict, "custody_not_offered")
	if n := e.count("select count(*) from agents"); n != 0 {
		t.Errorf("%d agents created", n)
	}
}

func TestCreateAgent_Custody_Duplicate(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	body := ownerHeldBody(newAddress(t), "")
	first, _ := e.createAgent(token, "same", body)
	second, _ := e.createAgent(token, "same", body)
	if first.Code != http.StatusCreated || second.Code != http.StatusCreated || first.Body.String() != second.Body.String() {
		t.Fatalf("replies differ:\n%d %s\n%d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.count("select count(*) from agents"); n != 1 {
		t.Errorf("%d agents, want 1", n)
	}
	if n := e.count("select count(*) from wallet_keys"); n != 0 {
		t.Errorf("%d wallet key rows, want none", n)
	}
}

func TestCreateAgent_Custody_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	body := ownerHeldBody(newAddress(t), "")
	same := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, "shared", body)
	})
	for i, rec := range same {
		if rec.Code != http.StatusCreated || rec.Body.String() != same[0].Body.String() {
			t.Errorf("same key, reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	// Twenty keys asking for one address: one agent gets it, and every other is told it is taken.
	address := newAddress(t)
	created := 0
	for i, rec := range burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, fmt.Sprintf("key-%d", i), ownerHeldBody(address, ""))
	}) {
		switch rec.Code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			wantError(t, rec, http.StatusConflict, "wallet_address_taken")
		default:
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if created != 1 {
		t.Errorf("%d agents got the address, want 1", created)
	}
	if n := e.count("select count(*) from agents"); n != 2 {
		t.Errorf("%d agents, want 2", n)
	}
	if n := e.count("select count(*) from wallet_keys"); n != 0 {
		t.Errorf("%d wallet key rows, want none", n)
	}
}

// ADR 0102: with a custody provider configured, custody provider makes the agent an account at the provider, named by
// its ID, before anything is written.

func providerBody(extra string) string {
	return `{"name":"Held","rules":{"per_purchase":"1.5","daily":"10","allowed_sellers":["seller.test"]` + extra + `},"wallet":{"custody":"provider"}}`
}

// newProviderEnv is an env whose gateway offers provider custody through a CDP client in front of the fake. The fake,
// the client and the env share one clock.
func newProviderEnv(t *testing.T, pool *pgxpool.Pool) (*env, *cdpfake.Fake, *cdp.Client) {
	t.Helper()
	clk := clock.NewFake(t0)
	f, client := cdpfake.Serve(t, clk)
	client.Timeout = 300 * time.Millisecond
	return newEnvWith(t, pool, true, clk, nil, func(d *api.Deps) { d.Custody = client }), f, client
}

func TestCreateAgent_ProviderHeld_StoresAddressAndReference(t *testing.T) {
	e, f, _ := newProviderEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	rec, a := e.createAgent(token, "p1", providerBody(`,"confirm":"never"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if a.WalletCustody != api.WalletCustodyProvider || a.WalletAddress == "" || a.WalletAddress != f.Address(a.Id.String()) {
		t.Fatalf("agent %+v: want custody provider and the address of the provider's account named by the agent ID", a.Agent)
	}
	if a.Rules.Confirm != api.Never {
		t.Errorf("confirm %q: a provider-held agent keeps the rules it was given", a.Rules.Confirm)
	}
	if n := e.count("select count(*) from agents where id = $1 and wallet_custody = 'provider' and wallet_key_ref = 'cdp:' || wallet_address", a.Id); n != 1 {
		t.Error("the row does not hold the reference cdp:<address>")
	}
	if n := e.count("select count(*) from wallet_keys"); n != 0 {
		t.Errorf("%d wallet key rows, want none", n)
	}
	if err := e.authenticate(a.Key); err != nil {
		t.Errorf("the agent key does not authenticate: %v", err)
	}
}

func TestCreateAgent_ProviderHeld_Duplicate(t *testing.T) {
	e, f, _ := newProviderEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	body := providerBody("")
	first, _ := e.createAgent(token, "same", body)
	second, _ := e.createAgent(token, "same", body)
	if first.Code != http.StatusCreated || first.Body.String() != second.Body.String() {
		t.Fatalf("replies differ:\n%d %s\n%d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.count("select count(*) from agents"); n != 1 || f.Creates() != 1 {
		t.Errorf("%d agents and %d provider accounts, want 1 and 1", n, f.Creates())
	}
}

func TestCreateAgent_ProviderHeld_Concurrent(t *testing.T) {
	e, f, _ := newProviderEnv(t, dbtest.NewLimited(t, 2))
	_, token := e.signUp("a@example.com")
	body := providerBody("")
	same := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, "shared", body)
	})
	for i, rec := range same {
		if rec.Code != http.StatusCreated || rec.Body.String() != same[0].Body.String() {
			t.Errorf("same key, reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents"); n != 1 || f.Creates() != 1 {
		t.Errorf("%d agents and %d provider accounts, want one of each", n, f.Creates())
	}
}

func TestCDP_ProviderDown_CreateAgentWritesNothing(t *testing.T) {
	e, f, _ := newProviderEnv(t, dbtest.New(t))
	_, token := e.signUp("a@example.com")
	body := providerBody("")
	for name, fault := range map[string]func(){
		"fails":  func() { f.Fail(http.StatusServiceUnavailable) },
		"stalls": func() { f.Stall(5 * time.Second) },
	} {
		before := e.count("select count(*) from agents")
		fault()
		rec := e.call(http.MethodPost, "/v1/agents", token, "down-"+name, body)
		wantError(t, rec, http.StatusBadGateway, "custody_unavailable")
		if strings.Contains(rec.Body.String(), cdpfake.LeakMarker) {
			t.Errorf("%s: the reply holds the provider's text", name)
		}
		if n := e.count("select count(*) from agents") - before + e.count("select count(*) from wallet_keys"); n != 0 {
			t.Fatalf("%s: %d rows written", name, n)
		}
		f.Fail(0)
		f.Stall(0)
		// The failure was not stored under the key: the same request now succeeds.
		if rec := e.call(http.MethodPost, "/v1/agents", token, "down-"+name, body); rec.Code != http.StatusCreated {
			t.Errorf("%s: the retry got %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents"); n != 2 {
		t.Errorf("%d agents after the two retries, want 2", n)
	}
}

// Every agent reply carries the kind, and no request can change it.
func TestAgentReply_ShowsCustody(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	gateway := e.mustCreateAgent(token)
	owner := e.mustCreateOwnerHeld(token, newAddress(t))
	if gateway.WalletCustody != api.WalletCustodyGateway || owner.WalletCustody != api.WalletCustodyOwner {
		t.Fatalf("create replies: %q and %q", gateway.WalletCustody, owner.WalletCustody)
	}
	want := map[string]api.WalletCustody{gateway.Id.String(): api.WalletCustodyGateway, owner.Id.String(): api.WalletCustodyOwner}
	var list []api.Agent
	decode(t, e.call(http.MethodGet, "/v1/agents", token, "", ""), &list)
	if len(list) != 2 {
		t.Fatalf("%d agents listed", len(list))
	}
	for _, a := range list {
		if a.WalletCustody != want[a.Id.String()] {
			t.Errorf("list: agent %s custody %q", a.Id, a.WalletCustody)
		}
	}
	for id, kind := range want {
		path := "/v1/agents/" + id
		replies := map[string]*httptest.ResponseRecorder{
			"get":    e.call(http.MethodGet, path, token, "", ""),
			"patch":  e.call(http.MethodPatch, path, token, "patch-"+id, `{"rules":{"daily":"20"}}`),
			"rotate": e.call(http.MethodPost, path+"/key", token, "rotate-"+id, ""),
			"close":  e.call(http.MethodDelete, path, token, "close-"+id, ""),
		}
		for name, rec := range replies {
			var a api.Agent
			decode(t, rec, &a)
			if rec.Code != http.StatusOK || a.WalletCustody != kind {
				t.Errorf("%s %s: %d custody %q, want %q", name, id, rec.Code, a.WalletCustody, kind)
			}
		}
		wantError(t, e.call(http.MethodPatch, path, token, "kind-"+id, `{"wallet":{"custody":"gateway"}}`), http.StatusBadRequest, "invalid_request")
	}
}

func TestRules_OwnerHeld_ConfirmMustBeAlways(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	for name, extra := range map[string]string{"never": `,"confirm":"never"`, "above": `,"confirm":"above","confirm_above":"1"`} {
		wantError(t, e.call(http.MethodPost, "/v1/agents", token, name, ownerHeldBody(newAddress(t), extra)), http.StatusUnprocessableEntity, "confirm_must_be_always")
	}
	if n := e.count("select count(*) from agents"); n != 0 {
		t.Fatalf("%d agents created", n)
	}
	rec, a := e.createAgent(token, "always", ownerHeldBody(newAddress(t), `,"confirm":"always"`))
	if rec.Code != http.StatusCreated || a.Rules.Confirm != api.Always {
		t.Fatalf("confirm always: %d %s", rec.Code, rec.Body)
	}
	path := "/v1/agents/" + a.Id.String()
	for name, body := range map[string]string{"never": `{"rules":{"confirm":"never"}}`, "above": `{"rules":{"confirm":"above","confirm_above":"1"}}`} {
		wantError(t, e.call(http.MethodPatch, path, token, "patch-"+name, body), http.StatusUnprocessableEntity, "confirm_must_be_always")
	}
	for name, body := range map[string]string{"always": `{"rules":{"confirm":"always"}}`, "daily": `{"rules":{"daily":"20"}}`} {
		var got api.Agent
		rec := e.call(http.MethodPatch, path, token, "ok-"+name, body)
		decode(t, rec, &got)
		if rec.Code != http.StatusOK || got.Rules.Confirm != api.Always {
			t.Errorf("patch %s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// A gateway-held agent keeps every setting.
	gateway := e.mustCreateAgent(token)
	if rec := e.call(http.MethodPatch, "/v1/agents/"+gateway.Id.String(), token, "gw", `{"rules":{"confirm":"above","confirm_above":"1"}}`); rec.Code != http.StatusOK {
		t.Errorf("gateway-held confirm above: %d %s", rec.Code, rec.Body)
	}
}

func TestWithdraw_OwnerHeld_Refused(t *testing.T) {
	e, anvil, _ := newChainEnv(t, dbtest.New(t))
	_, token := e.signUp("w@example.com")
	a := e.mustCreateOwnerHeld(token, newAddress(t))
	anvil.Mint(t, a.WalletAddress, 5*usdc)
	syncToHead(t, anvil, e.clk)
	wantError(t, e.withdraw(context.Background(), token, a.Id, "w1", withdrawalBody(newAddress(t), "1.00")), http.StatusConflict, "wallet_not_gateway_held")
	if n := e.count("select count(*) from withdrawals"); n != 0 {
		t.Errorf("%d withdrawals recorded", n)
	}
	if got := anvil.BalanceOf(t, a.WalletAddress); got != 5*usdc {
		t.Errorf("the wallet holds %d, want it untouched", got)
	}
}

func TestFaucet_GrantsToAnOwnerHeldWallet(t *testing.T) {
	e := newFaucetEnv(t, dbtest.New(t), 50)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateOwnerHeld(token, newAddress(t))
	if n := e.count("select count(*) from faucet_grants g join agents a on a.id = g.agent_id where a.id = $1 and a.wallet_address = $2 and g.amount_micro = $3",
		a.Id, a.WalletAddress, faucetGrant); n != 1 {
		t.Fatalf("%d grants to the owner's address, want 1", n)
	}
}

// P9: a wallet payment from an owner-held wallet cannot be confirmed without the owner's signature: the gateway has
// nothing to sign it with, and the purchase keeps waiting.
func TestConfirm_OwnerHeld_RefusedAndKeepsWaiting(t *testing.T) {
	e, p := newConfirmEnv(t, false)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateOwnerHeld(token, newAddress(t))
	purchase := e.waiting(a.Id)
	wantError(t, e.call(http.MethodPost, "/v1/purchases/"+purchase.String()+"/confirm", token, "c1", ""), http.StatusUnprocessableEntity, "signature_required")
	if s := e.purchaseStatus(purchase); s != "awaiting_confirmation" || p.n.Load() != 0 {
		t.Fatalf("purchase %s, %d payments started; want it waiting and none", s, p.n.Load())
	}
	if rec := e.call(http.MethodPost, "/v1/purchases/"+purchase.String()+"/reject", token, "r1", ""); rec.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", rec.Code, rec.Body)
	}
}
