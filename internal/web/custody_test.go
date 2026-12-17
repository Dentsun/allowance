package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// ADR 0101: the pages choose the custody kind at creation, and an owner-held wallet's waiting payment is signed in the
// owner's browser wallet by sign.js before the confirm form is posted.

const (
	ownerAddress = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	takenAddress = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	paymentJSON  = `{"types":{},"primaryType":"TransferWithAuthorization","domain":{"name":"USDC","version":"2","chainId":31337,"verifyingContract":"0x5FbDB2315678afecb367f032d93F642f64180aa3"},"message":{"from":"0xabc","validBefore":"1765000300"}}`
	signature    = "0x" + "ab" + "cd" // the page passes it on unread; the API checks it
)

// ownerHeldAgent is the page's agent as an owner-held one: its rules always confirm.
func ownerHeldAgent() string {
	return strings.Replace(strings.Replace(agentJSON, `"key_prefix"`, `"wallet_custody":"owner","key_prefix"`, 1), `"version":3`, `"confirm":"always","version":3`, 1)
}

func custodyForm(custody, address string) url.Values {
	return url.Values{"name": {"own"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "confirm": {"never"}, "custody": {custody}, "wallet_address": {address}, "idem": {"k"}}
}

func TestCreateForm_Custody_OwnerNeedsAnAddress(t *testing.T) {
	g := newRig(t)
	rec := g.do(http.MethodPost, "/agents", custodyForm("owner", "  "), g.login(t))
	body := rec.Body.String()
	if len(g.api.created) != 0 {
		t.Fatalf("an owner-held agent with no address reached the API: %v", g.api.created)
	}
	if !strings.Contains(body, "enter your wallet&#39;s address") || !regexp.MustCompile(`value="owner" checked`).MatchString(body) {
		t.Errorf("want the sentence asking for the address and the choice kept: %s", body)
	}
}

func TestCreateForm_Custody_SendsTheWalletOnlyForTheOwnersOwn(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.do(http.MethodPost, "/agents", custodyForm("owner", " "+ownerAddress+" "), c)
	g.do(http.MethodPost, "/agents", custodyForm("gateway", ownerAddress), c)
	g.do(http.MethodPost, "/agents", custodyForm("", ""), c)
	if len(g.api.created) != 3 {
		t.Fatalf("%d creates reached the API, want 3", len(g.api.created))
	}
	own, _ := json.Marshal(g.api.created[0])
	if !strings.Contains(string(own), `"wallet":{"address":"`+ownerAddress+`","custody":"owner"}`) || strings.Contains(string(own), `"confirm"`) {
		t.Errorf("an owner-held create = %s, want the wallet and no confirm (the API makes it always)", own)
	}
	for _, i := range []int{1, 2} {
		if _, sent := g.api.created[i]["wallet"]; sent {
			t.Errorf("create %d sent a wallet: %v", i, g.api.created[i])
		}
	}
}

func TestCreateForm_Custody_RefusalsReadAsSentences(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	if body := g.do(http.MethodPost, "/agents", custodyForm("owner", takenAddress), c).Body.String(); !strings.Contains(body, "Another agent already uses that wallet address.") {
		t.Errorf("a taken address: %s", body)
	}
	if body := g.do(http.MethodPost, "/agents", custodyForm("owner", "0xnot-an-address"), c).Body.String(); !strings.Contains(body, "0x and 40 hex digits") || !strings.Contains(body, `value="0xnot-an-address"`) {
		t.Errorf("a bad address: %s", body)
	}
}

func TestCreateForm_Custody_OffersTheGatewayAndTheOwnersOwn(t *testing.T) {
	g := newRig(t)
	body := g.do(http.MethodGet, "/agents", nil, g.login(t)).Body.String()
	for _, want := range []string{`name="custody" value="gateway" checked`, `name="custody" value="owner"`, `name="wallet_address"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the create form lacks %s", want)
		}
	}
	if strings.Contains(body, `value="provider"`) {
		t.Error("no custody provider is offered, so the form has no provider choice")
	}
}

// providerDownName is the agent name the fake API answers 502 custody_unavailable for.
const providerDownName = "provider down"

// ADR 0102: with a custody provider on, the form offers a wallet there, and the agent keeps the rules it is given.
func TestCreateForm_Custody_ProviderOfferedWhenOn(t *testing.T) {
	g := newRigWith(t, func(d *Deps) { d.ProviderCustody = true })
	c := g.login(t)
	body := g.do(http.MethodGet, "/agents", nil, c).Body.String()
	for _, want := range []string{`name="custody" value="gateway" checked`, `name="custody" value="provider"`, "A new wallet at the custody provider", `name="custody" value="owner"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the create form lacks %s", want)
		}
	}
	rec := g.do(http.MethodPost, "/agents", custodyForm("provider", ""), c)
	if len(g.api.created) != 1 {
		t.Fatalf("%d creates reached the API", len(g.api.created))
	}
	sent, _ := json.Marshal(g.api.created[0])
	if !strings.Contains(string(sent), `"wallet":{"custody":"provider"}`) || !strings.Contains(string(sent), `"confirm":"never"`) {
		t.Errorf("a provider-held create = %s, want the provider wallet and the confirm fields", sent)
	}
	if !strings.Contains(rec.Body.String(), "now has a wallet at the custody provider and a key.") {
		t.Errorf("the key page does not say where the wallet is: %s", rec.Body)
	}
}

func TestCreateForm_Custody_ProviderDownReadsAsASentence(t *testing.T) {
	g := newRigWith(t, func(d *Deps) { d.ProviderCustody = true })
	form := custodyForm("provider", "")
	form.Set("name", providerDownName)
	body := g.do(http.MethodPost, "/agents", form, g.login(t)).Body.String()
	if !strings.Contains(body, "The agent was not created. The custody provider did not answer. Try again.") {
		t.Errorf("a provider outage: %s", body)
	}
	if !regexp.MustCompile(`value="provider" checked`).MatchString(body) || strings.Contains(body, `value="gateway" checked`) {
		t.Error("the form does not keep the provider choice, and only it, after the failure")
	}
}

func signForm(body string) string {
	return regexp.MustCompile(`(?s)<form[^>]*action="/agents/` + agentID + `/purchases/` + waitingID + `/confirm"[^>]*>.*?</form>`).FindString(body)
}

func TestAgentPage_OwnerHeld_ShowsSignAndConfirm(t *testing.T) {
	g := newAgentRig(t)
	g.api.agent = ownerHeldAgent()
	g.api.purchases = "[" + waitingJSON(time.Now().Add(10*time.Minute)) + "]"
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	form := signForm(body)
	for _, want := range []string{
		`data-payment="/agents/` + agentID + `/purchases/` + waitingID + `/payment"`, `data-wallet="0xabc"`, `data-purchase="` + waitingID + `"`,
		`<input type="hidden" name="valid_before" value="">`, `<input type="hidden" name="signature" value="">`, ">Sign and confirm</button>",
	} {
		if !strings.Contains(form, want) {
			t.Errorf("the confirm form lacks %s: %s", want, form)
		}
	}
	if !regexp.MustCompile(`<form[^>]*/confirm"[^>]*>\s*<input type="hidden" name="idem" value="[^"]+">`).MatchString(form) {
		t.Error("the form's key is not its first field")
	}
	for _, want := range []string{`<script src="/static/sign.js" defer></script>`, `id="sign-message" role="alert" hidden`, "allowancectl purchase payment", `/purchases/` + waitingID + `/reject"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}

func TestAgentPage_OwnerHeld_GatewayHeldKeepsConfirm(t *testing.T) {
	card := strings.Replace(waitingJSON(time.Now().Add(10*time.Minute)), `"source":"wallet"`, `"source":"card"`, 1)
	for name, tc := range map[string]struct{ agent, purchase string }{
		"a gateway-held wallet":      {agentJSON, waitingJSON(time.Now().Add(10 * time.Minute))},
		"an owner-held agent's card": {ownerHeldAgent(), card},
	} {
		g := newAgentRig(t)
		g.api.agent, g.api.purchases = tc.agent, "["+tc.purchase+"]"
		form := signForm(g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String())
		if !strings.Contains(form, ">Confirm</button>") || strings.Contains(form, "Sign and confirm") || strings.Contains(form, "data-payment") || strings.Contains(form, "signature") {
			t.Errorf("%s: want the plain Confirm form: %s", name, form)
		}
	}
}

func TestAgentPage_OwnerHeld_NoWithdrawForm(t *testing.T) {
	g := newAgentRig(t)
	g.api.agent = ownerHeldAgent()
	body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String()
	if regexp.MustCompile(`(?i)<form[^>]*withdraw`).MatchString(body) {
		t.Error("an owner-held wallet's page has a withdraw form")
	}
	if !strings.Contains(body, "the gateway cannot withdraw from it") {
		t.Error("the page does not say why there is no withdrawal")
	}
}

func TestAgentPage_OwnerHeld_RulesFormFixesConfirmAtAlways(t *testing.T) {
	g := newAgentRig(t)
	g.api.agent = ownerHeldAgent()
	rules := regexp.MustCompile(`(?s)<section class="panel" id="edit-rules">.*?</section>`).FindString(g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String())
	if !strings.Contains(rules, `<option value="always" selected>`) || strings.Contains(rules, `value="never"`) || strings.Contains(rules, `value="above"`) || strings.Contains(rules, `name="confirm_above"`) {
		t.Errorf("the rules form should offer always alone: %s", rules)
	}
}

func TestAgentPage_OwnerHeld_PaymentRoute(t *testing.T) {
	path := "/agents/" + agentID + "/purchases/" + waitingID + "/payment"
	g := newAgentRig(t)
	rec := g.do(http.MethodGet, path, nil, g.cookie)
	if rec.Code != http.StatusOK || rec.Body.String() != paymentJSON || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("the payment read = %d %q %s", rec.Code, rec.Header(), rec.Body)
	}

	g = newAgentRig(t)
	g.api.paymentRefusal = "purchase_not_waiting"
	if rec := g.do(http.MethodGet, path, nil, g.cookie); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "purchase_not_waiting") {
		t.Errorf("a refused read = %d %s, want the API's 409 and reason", rec.Code, rec.Body)
	}

	g = newAgentRig(t)
	g.api.purchaseAgent = "0190a000-0000-7000-8000-0000000000ff"
	if rec := g.do(http.MethodGet, path, nil, g.cookie); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "TransferWithAuthorization") || slices.Contains(g.api.calls, "GET /v1/purchases/"+waitingID+"/payment") {
		t.Errorf("another agent's purchase = %d %s", rec.Code, rec.Body)
	}
	if rec := g.do(http.MethodGet, path, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no session = %d, want 401", rec.Code)
	}
	if rec := g.do(http.MethodGet, "/agents/"+agentID+"/purchases/not-a-uuid/payment", nil, g.cookie); rec.Code != http.StatusNotFound {
		t.Errorf("a purchase that is no UUID = %d, want 404", rec.Code)
	}
}

func TestAgentPage_OwnerHeld_ConfirmSendsTheSignature(t *testing.T) {
	path := "/agents/" + agentID + "/purchases/" + waitingID + "/confirm"
	call := "POST /v1/purchases/" + waitingID + "/confirm"

	g := newAgentRig(t)
	rec := g.do(http.MethodPost, path, url.Values{"idem": {"k"}, "valid_before": {"1765000300"}, "signature": {signature}}, g.cookie)
	if !strings.Contains(rec.Body.String(), "Confirmed.") || strings.TrimSpace(g.api.bodies[call]) != `{"signature":"`+signature+`","valid_before":1765000300}` || g.api.keys[call] != "k" {
		t.Errorf("a signed confirm sent %q with key %q: %s", g.api.bodies[call], g.api.keys[call], rec.Body)
	}

	g = newAgentRig(t)
	g.do(http.MethodPost, path, url.Values{"idem": {"k"}, "valid_before": {""}, "signature": {""}}, g.cookie)
	if g.api.bodies[call] != "" {
		t.Errorf("empty signature fields sent %q, want no body", g.api.bodies[call])
	}

	for name, form := range map[string]url.Values{
		"no signature":        {"idem": {"k"}, "valid_before": {"1765000300"}},
		"no expiry":           {"idem": {"k"}, "signature": {signature}},
		"an expiry no number": {"idem": {"k"}, "valid_before": {"soon"}, "signature": {signature}},
	} {
		g = newAgentRig(t)
		body := g.do(http.MethodPost, path, form, g.cookie).Body.String()
		if _, sent := g.api.keys[call]; sent || !strings.Contains(body, "The purchase was not confirmed.") {
			t.Errorf("%s: reached the API %v: %s", name, sent, body)
		}
	}
}

func TestAgentPage_OwnerHeld_RefusedSignatureReadsAsASentence(t *testing.T) {
	for reason, want := range map[string]string{
		"signature_invalid":      "did not match this payment",
		"signature_not_expected": "pays from a wallet the gateway holds",
	} {
		g := newAgentRig(t)
		g.api.confirmRefusal = reason
		body := g.do(http.MethodPost, "/agents/"+agentID+"/purchases/"+waitingID+"/confirm", url.Values{"idem": {"k"}, "valid_before": {"1"}, "signature": {signature}}, g.cookie).Body.String()
		if !strings.Contains(body, want) || strings.Contains(body, reason) || strings.Contains(body, "Confirmed.") {
			t.Errorf("%s: want a sentence with %q: %s", reason, want, body)
		}
	}
}

func TestAgentPage_LoadsTheSignScriptFromSelf(t *testing.T) {
	g := newAgentRig(t)
	if body := g.do(http.MethodGet, "/agents/"+agentID, nil, g.cookie).Body.String(); !strings.Contains(body, `<script src="/static/sign.js" defer></script>`) {
		t.Error("the agent page does not load sign.js")
	}
	rec := g.do(http.MethodGet, "/static/sign.js", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || !strings.Contains(rec.Body.String(), "eth_signTypedData_v4") {
		t.Errorf("sign.js = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, banned := range []string{"eval(", "innerHTML", "new Function", "http://", "https://"} {
		if strings.Contains(rec.Body.String(), banned) {
			t.Errorf("sign.js uses %s", banned)
		}
	}
}

func TestWalletsPage_ShowsTheCustodyKind(t *testing.T) {
	owned := strings.Replace(agentRow("2", "own", `{"wallet":`+walletOf2+`,"card":{"connected":false}}`), `"key_prefix"`, `"wallet_custody":"owner","key_prefix"`, 1)
	gateway := strings.Replace(agentRow("1", "held", `{"wallet":`+walletOf10+`,"card":{"connected":false}}`), `"key_prefix"`, `"wallet_custody":"gateway","key_prefix"`, 1)
	_, body := pageWith(t, "/wallets", gateway, owned)
	for _, want := range []string{"Held by the gateway", "Your own wallet"} {
		if !strings.Contains(body, want) {
			t.Errorf("the wallets page lacks %q", want)
		}
	}
}
