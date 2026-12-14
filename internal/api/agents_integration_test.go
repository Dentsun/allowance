//go:build integration

package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
)

const createBody = `{"name":"Scout","rules":{"per_purchase":"1.5","daily":"10","allowed_sellers":["Seller.Test","seller.test","api.example.org"],"blocked_categories":["Gambling"]}}`

var (
	keyPattern  = regexp.MustCompile(`^alw_[0-9A-Za-z]{43}$`)
	addrPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
)

// agentReply is the create and rotate reply: an agent plus the key shown once.
type agentReply struct {
	api.Agent
	Key string `json:"key"`
}

func (e *env) createAgent(token, key, body string) (*httptest.ResponseRecorder, agentReply) {
	e.t.Helper()
	rec := e.call(http.MethodPost, "/v1/agents", token, key, body)
	var a agentReply
	if rec.Code == http.StatusCreated {
		decode(e.t, rec, &a)
	}
	return rec, a
}

func (e *env) mustCreateAgent(token string) agentReply {
	e.t.Helper()
	rec, a := e.createAgent(token, uuid.NewString(), createBody)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("create agent: %d %s", rec.Code, rec.Body)
	}
	return a
}

func (e *env) authenticate(key string) error {
	_, err := agents.Authenticate(context.Background(), db.New(e.pool), key)
	return err
}

func TestCreateAgent_ReturnsKeyAndAddressOnce(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	rec, a := e.createAgent(token, "k1", createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !keyPattern.MatchString(a.Key) || !addrPattern.MatchString(a.WalletAddress) || a.Id.Version() != 7 {
		t.Fatalf("key %q address %q id %s", a.Key, a.WalletAddress, a.Id)
	}
	if a.Name != "Scout" || a.Status != "active" || a.KeyPrefix != a.Key[:8] || a.ExpiresAt != nil {
		t.Errorf("agent = %+v", a.Agent)
	}
	want := api.Rules{
		PerPurchase: "1.50", Daily: "10.00", BlockedCategories: []string{"gambling"},
		AllowedSellers: []string{"api.example.org", "seller.test"}, Confirm: api.Never, Version: 1,
	}
	if got, _ := json.Marshal(a.Rules); string(got) != mustJSON(want) {
		t.Errorf("rules = %s, want %s", got, mustJSON(want))
	}
	if err := e.authenticate(a.Key); err != nil {
		t.Errorf("the new key does not authenticate: %v", err)
	}

	for _, path := range []string{"/v1/agents/" + a.Id.String(), "/v1/agents"} {
		got := e.call(http.MethodGet, path, token, "", "")
		if got.Code != 200 || strings.Contains(got.Body.String(), a.Key) || strings.Contains(got.Body.String(), `"key"`) {
			t.Errorf("GET %s: %d, the key is shown again or the reply failed: %s", path, got.Code, got.Body)
		}
	}
	var one api.Agent
	decode(t, e.call(http.MethodGet, "/v1/agents/"+a.Id.String(), token, "", ""), &one)
	if one.WalletAddress != a.WalletAddress || one.KeyPrefix != a.KeyPrefix {
		t.Errorf("GET agent = %+v", one)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestCreateAgent_StoresHashAndCiphertextOnly(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)

	var keyHash, keyEnc []byte
	var ref, address string
	err := e.pool.QueryRow(context.Background(),
		`select a.key_hash, a.wallet_key_ref, a.wallet_address, w.key_enc from agents a join wallet_keys w on w.agent_id = a.id where a.id = $1`,
		a.Id).Scan(&keyHash, &ref, &address, &keyEnc)
	if err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256([]byte(a.Key)); string(keyHash) != string(want[:]) {
		t.Error("key_hash is not the SHA-256 of the key")
	}
	raw, err := newWalletKeystore(t).Open(keyEnc, []byte("wallet_keys:"+ref))
	if err != nil {
		t.Fatalf("the stored wallet key does not open with the master key: %v", err)
	}
	priv, err := crypto.ToECDSA(raw)
	if err != nil || crypto.PubkeyToAddress(priv.PublicKey).Hex() != address {
		t.Fatalf("the stored key is not the wallet's: %v", err)
	}
	if strings.Contains(string(keyEnc), string(raw)) || len(keyEnc) <= len(raw) {
		t.Error("key_enc holds the private key in the clear")
	}
	// no plaintext agent key in any stored reply (ADR 0014).
	if n := e.count("select count(*) from idempotency where position(convert_to('alw_', 'utf8') in response) > 0"); n != 0 {
		t.Errorf("%d stored replies hold a plaintext key", n)
	}
	if n := e.count("select count(*) from agents where position(convert_to($1, 'utf8') in key_hash) > 0", a.Key); n != 0 {
		t.Error("the key is in agents.key_hash")
	}
}

func TestCreateAgent_ReplayReturnsTheSameReplyAndMakesOneAgent(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	first, _ := e.createAgent(token, "same", createBody)
	second, _ := e.createAgent(token, "same", createBody)
	if first.Code != 201 || second.Code != 201 || first.Body.String() != second.Body.String() {
		t.Fatalf("replies differ:\n%d %s\n%d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.count("select count(*) from agents"); n != 1 {
		t.Errorf("%d agent rows", n)
	}
	if n := e.count("select count(*) from wallet_keys"); n != 1 {
		t.Errorf("%d wallet key rows", n)
	}
	if rec, _ := e.createAgent(token, "same", strings.Replace(createBody, "Scout", "Other", 1)); rec.Code != http.StatusConflict {
		t.Errorf("same key, different body = %d, want 409", rec.Code)
	}
}

func TestCreateAgent_ConcurrentSameKeyMakesOneAgent(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/agents", token, "shared", createBody)
	})
	for i, rec := range replies {
		if rec.Code != 201 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents"); n != 1 {
		t.Errorf("%d agent rows", n)
	}
	if n := e.count("select count(*) from wallet_keys"); n != 1 {
		t.Errorf("%d wallet key rows", n)
	}
}

func TestCreateAgent_RejectsBadInput(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	rules := func(extra string) string {
		return `"rules":{"per_purchase":"1","daily":"2"` + extra + `}`
	}
	past := t0.Add(-time.Hour).Format(time.RFC3339)
	cases := map[string]string{
		"no name":             `{` + rules("") + `}`,
		"blank name":          `{"name":"  ",` + rules("") + `}`,
		"name 101":            `{"name":"` + strings.Repeat("x", 101) + `",` + rules("") + `}`,
		"control in name":     `{"name":"a\u0000b",` + rules("") + `}`,
		"no rules":            `{"name":"a"}`,
		"no daily":            `{"name":"a","rules":{"per_purchase":"1"}}`,
		"negative":            `{"name":"a","rules":{"per_purchase":"-1","daily":"2"}}`,
		"7 decimals":          `{"name":"a","rules":{"per_purchase":"1.0000001","daily":"2"}}`,
		"exponent":            `{"name":"a","rules":{"per_purchase":"1e3","daily":"2"}}`,
		"number not string":   `{"name":"a","rules":{"per_purchase":1,"daily":"2"}}`,
		"overflow":            `{"name":"a","rules":{"per_purchase":"9223372036855","daily":"2"}}`,
		"host with scheme":    `{"name":"a",` + rules(`,"allowed_sellers":["https://x.test"]`) + `}`,
		"host with port":      `{"name":"a",` + rules(`,"allowed_sellers":["x.test:8080"]`) + `}`,
		"too many sellers":    `{"name":"a",` + rules(`,"allowed_sellers":[`+strings.TrimSuffix(strings.Repeat(`"a.test",`, 101), ",")+`]`) + `}`,
		"empty category":      `{"name":"a",` + rules(`,"blocked_categories":[" "]`) + `}`,
		"expiry in the past":  `{"name":"a",` + rules("") + `,"expires_at":"` + past + `"}`,
		"expiry now":          `{"name":"a",` + rules("") + `,"expires_at":"` + t0.Format(time.RFC3339) + `"}`,
		"unknown field":       `{"name":"a",` + rules("") + `,"status":"frozen"}`,
		"unknown rules field": `{"name":"a",` + rules(`,"version":9`) + `}`,
		"malformed":           `{"name":`,
	}
	for name, body := range cases {
		if rec, _ := e.createAgent(token, uuid.NewString(), body); rec.Code != 400 || !strings.Contains(rec.Body.String(), `"invalid_request"`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents"); n != 0 {
		t.Errorf("%d agents were created by bad requests", n)
	}
}

// pgx scans timestamptz into time.Local, so a non-UTC local zone must not leak into the reply.
func TestGetAgent_TimesAreUTC(t *testing.T) {
	prev := time.Local
	time.Local = time.FixedZone("test", 3*3600)
	t.Cleanup(func() { time.Local = prev })
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	body := `{"name":"a","rules":{"per_purchase":"1","daily":"2","any_seller":true},"expires_at":"` + t0.Add(time.Hour).Format(time.RFC3339) + `"}`
	rec, a := e.createAgent(token, "k", body)
	if rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{"create": rec, "get": e.call(http.MethodGet, "/v1/agents/"+a.Id.String(), token, "", "")} {
		var raw map[string]any
		decode(t, rec, &raw)
		for _, f := range []string{"created_at", "expires_at"} {
			if v, _ := raw[f].(string); !strings.HasSuffix(v, "Z") {
				t.Errorf("%s %s = %q, want UTC", name, f, v)
			}
		}
	}
}

func TestCreateAgent_ExpiryAndAnySeller(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	soon := t0.Add(time.Hour)
	body := `{"name":"a","rules":{"per_purchase":"0.000001","daily":"0","any_seller":true},"expires_at":"` + soon.Format(time.RFC3339) + `"}`
	rec, a := e.createAgent(token, "k", body)
	if rec.Code != 201 || a.ExpiresAt == nil || !a.ExpiresAt.Equal(soon) || !a.Rules.AnySeller {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if a.Rules.PerPurchase != "0.000001" || a.Rules.Daily != "0.00" || len(a.Rules.AllowedSellers) != 0 || a.Rules.BlockedCategories == nil {
		t.Errorf("rules = %+v", a.Rules)
	}
	if !strings.Contains(rec.Body.String(), `"allowed_sellers":[]`) || !strings.Contains(rec.Body.String(), `"blocked_categories":[]`) {
		t.Errorf("empty lists must be [] not null: %s", rec.Body)
	}
}

func TestRotateAgentKey_StopsTheOldKeyAtOnce(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	rec := e.call(http.MethodPost, "/v1/agents/"+a.Id.String()+"/key", token, "rot1", "")
	var rotated agentReply
	decode(t, rec, &rotated)
	if rec.Code != 200 || !keyPattern.MatchString(rotated.Key) || rotated.Key == a.Key {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rotated.Id != a.Id || rotated.WalletAddress != a.WalletAddress || rotated.KeyPrefix != rotated.Key[:8] {
		t.Errorf("rotated agent = %+v", rotated.Agent)
	}
	if err := e.authenticate(a.Key); err != agents.ErrInvalidKey {
		t.Errorf("old key after rotation: %v, want ErrInvalidKey", err)
	}
	if err := e.authenticate(rotated.Key); err != nil {
		t.Errorf("new key: %v", err)
	}
	if n := e.count("select count(*) from idempotency where position(convert_to('alw_', 'utf8') in response) > 0"); n != 0 {
		t.Errorf("%d stored replies hold a plaintext key", n)
	}
	if got := e.call(http.MethodGet, "/v1/agents/"+a.Id.String(), token, "", ""); strings.Contains(got.Body.String(), rotated.Key) {
		t.Error("GET shows the new key")
	}
}

func TestRotateAgentKey_ReplayAndConcurrentRotateOnce(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String() + "/key"
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, path, token, "shared", "")
	})
	for i, rec := range replies {
		if rec.Code != 200 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	var rotated agentReply
	decode(t, replies[0], &rotated)
	if err := e.authenticate(rotated.Key); err != nil {
		t.Errorf("the replayed key does not authenticate: %v", err)
	}
	if err := e.authenticate(a.Key); err == nil {
		t.Error("the old key still authenticates")
	}
	if again := e.call(http.MethodPost, path, token, "shared", ""); again.Body.String() != replies[0].Body.String() {
		t.Error("a later replay differs")
	}
}

func TestUpdateAgent_MergesRulesBumpsVersionAndFreezes(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()

	patch := func(key, body string) (*httptest.ResponseRecorder, api.Agent) {
		rec := e.call(http.MethodPatch, path, token, key, body)
		var got api.Agent
		if rec.Code == 200 {
			decode(t, rec, &got)
		}
		return rec, got
	}
	rec, got := patch("p1", `{"rules":{"daily":"20.25","allowed_sellers":["New.Test"]}}`)
	if rec.Code != 200 || got.Rules.Daily != "20.25" || got.Rules.PerPurchase != "1.50" || got.Rules.Version != 2 ||
		strings.Join(got.Rules.AllowedSellers, ",") != "new.test" || strings.Join(got.Rules.BlockedCategories, ",") != "gambling" {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	if rec, got = patch("p2", `{"rules":{"daily":"20.25"}}`); rec.Code != 200 || got.Rules.Version != 2 {
		t.Errorf("a patch that changes nothing must not bump the version: %d %s", rec.Code, rec.Body)
	}
	if rec, got = patch("p3", `{"rules":{"any_seller":true,"blocked_categories":[]}}`); rec.Code != 200 || got.Rules.Version != 3 || !got.Rules.AnySeller || len(got.Rules.BlockedCategories) != 0 {
		t.Errorf("flags: %d %s", rec.Code, rec.Body)
	}
	if n := e.count("select count(*) from allowed_sellers where agent_id = $1", a.Id); n != 1 {
		t.Errorf("%d allowed sellers, want the 1 that replaced the list", n)
	}

	if rec, got = patch("p4", `{"frozen":true}`); rec.Code != 200 || got.Status != "frozen" || got.Rules.Version != 3 {
		t.Errorf("freeze: %d %s", rec.Code, rec.Body)
	}
	if err := e.authenticate(a.Key); err != nil {
		t.Errorf("a frozen agent must still authenticate: %v", err)
	}
	if rec, got = patch("p5", `{"frozen":false}`); rec.Code != 200 || got.Status != "active" {
		t.Errorf("unfreeze: %d %s", rec.Code, rec.Body)
	}
}

func TestUpdateAgent_RejectsBadInput(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	for name, body := range map[string]string{
		"empty":                 `{}`,
		"empty rules":           `{"rules":{}}`,
		"null rules":            `{"rules":null}`,
		"bad amount":            `{"rules":{"daily":"-1"}}`,
		"bad host":              `{"rules":{"allowed_sellers":["a b"]}}`,
		"status is not a field": `{"status":"closed"}`,
		"frozen not a bool":     `{"frozen":"yes"}`,
		"unknown rules field":   `{"rules":{"version":5}}`,
	} {
		if rec := e.call(http.MethodPatch, "/v1/agents/"+a.Id.String(), token, uuid.NewString(), body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	var got api.Agent
	decode(t, e.call(http.MethodGet, "/v1/agents/"+a.Id.String(), token, "", ""), &got)
	if got.Rules.Version != 1 || got.Status != "active" {
		t.Errorf("a rejected patch changed the agent: %+v", got)
	}
}

func TestUpdateAgent_ReplayAndConcurrentApplyOnce(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	body := `{"rules":{"per_purchase":"3"},"frozen":true}`
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPatch, path, token, "shared", body)
	})
	for i, rec := range replies {
		if rec.Code != 200 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	var got api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &got)
	if got.Rules.Version != 2 || got.Status != "frozen" || got.Rules.PerPurchase != "3.00" {
		t.Errorf("agent = %+v", got)
	}
}

func TestUpdateAgent_ConcurrentDifferentKeysSerialize(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	replies := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"rules":{"daily":"%d.%02d"}}`, 1+i%9, i)
		return e.callCtx(ctx, http.MethodPatch, path, token, uuid.NewString(), body)
	})
	for i, rec := range replies {
		if rec.Code != 200 {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	var got api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &got)
	if got.Rules.Version != 21 {
		t.Errorf("version = %d, want 21: one bump per patch", got.Rules.Version)
	}
}

// Patches of different fields run in the one read-merge-write the agent row lock serializes. Without the
// lock a patch merges into a stale read and its reply shows the other field rolled back.
func TestUpdateAgent_ConcurrentPatchesOfDifferentFieldsLoseNothing(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	replies := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"rules":{"per_purchase":"%d"}}`, 2+i)
		if i%2 == 1 {
			body = fmt.Sprintf(`{"rules":{"blocked_categories":["c%d"]}}`, i)
		}
		return e.callCtx(ctx, http.MethodPatch, path, token, uuid.NewString(), body)
	})
	byVersion := map[int64]api.Agent{}
	for i, rec := range replies {
		var got api.Agent
		if rec.Code != 200 {
			t.Fatalf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
		decode(t, rec, &got)
		byVersion[got.Rules.Version] = got
	}
	prev := a.Rules
	for v := int64(2); v <= 21; v++ {
		got, ok := byVersion[v]
		if !ok {
			t.Fatalf("no reply carries version %d: versions must be 2 to 21, one per patch", v)
		}
		pp, bc := got.Rules.PerPurchase != prev.PerPurchase, !slices.Equal(got.Rules.BlockedCategories, prev.BlockedCategories)
		if pp == bc {
			t.Errorf("version %d changed per_purchase=%v and blocked_categories=%v, want exactly one: an update was lost", v, pp, bc)
		}
		prev = got.Rules
	}
	var final api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &final)
	if final.Rules.Version != 21 || final.Rules.PerPurchase != prev.PerPurchase || !slices.Equal(final.Rules.BlockedCategories, prev.BlockedCategories) {
		t.Errorf("stored agent %+v differs from the last reply %+v", final.Rules, prev)
	}
}

func TestCloseAgent_KeepsTheRowAndStopsTheKey(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	rec := e.call(http.MethodDelete, path, token, "d1", "")
	var got api.Agent
	decode(t, rec, &got)
	if rec.Code != 200 || got.Status != "closed" || got.Id != a.Id {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if err := e.authenticate(a.Key); err != agents.ErrInvalidKey {
		t.Errorf("closed agent's key: %v, want ErrInvalidKey", err)
	}
	for _, table := range []string{"agents", "rules", "wallet_keys", "allowed_sellers"} {
		if e.count("select count(*) from "+table) == 0 {
			t.Errorf("closing deleted the %s rows", table)
		}
	}
	if rec = e.call(http.MethodDelete, path, token, "d2", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"closed"`) {
		t.Errorf("closing twice: %d %s", rec.Code, rec.Body)
	}
	if rec = e.call(http.MethodGet, path, token, "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"closed"`) {
		t.Errorf("GET a closed agent: %d %s", rec.Code, rec.Body)
	}
}

func TestClosedAgent_CannotBeChangedOrRotated(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	e.call(http.MethodDelete, path, token, "d1", "")
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"unfreeze": e.call(http.MethodPatch, path, token, "u1", `{"frozen":false}`),
		"rules":    e.call(http.MethodPatch, path, token, "u2", `{"rules":{"daily":"5"}}`),
		"rotate":   e.call(http.MethodPost, path+"/key", token, "u3", ""),
	} {
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"agent_closed"`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	var status string
	if err := e.pool.QueryRow(context.Background(), "select status from agents where id = $1", a.Id).Scan(&status); err != nil || status != "closed" {
		t.Errorf("status = %q, %v", status, err)
	}
}

func TestCloseAgent_ReplayAndConcurrentCloseOnce(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	path := "/v1/agents/" + a.Id.String()
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodDelete, path, token, "shared", "")
	})
	for i, rec := range replies {
		if rec.Code != 200 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from agents where status = 'closed'"); n != 1 {
		t.Errorf("%d closed agents", n)
	}
	if n := e.count("select count(*) from idempotency where route = 'DELETE /v1/agents/{id}'"); n != 1 {
		t.Errorf("%d stored replies", n)
	}
}

func TestP6_ListAgentsShowsOnlyTheCallersAgents(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("a@example.com")
	_, b := e.signUp("b@example.com")
	mine := e.mustCreateAgent(a)
	theirs := e.mustCreateAgent(b)
	var list []api.Agent
	rec := e.call(http.MethodGet, "/v1/agents", a, "", "")
	decode(t, rec, &list)
	if rec.Code != 200 || len(list) != 1 || list[0].Id != mine.Id {
		t.Errorf("A's list: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), theirs.Id.String()) {
		t.Error("A's list shows B's agent")
	}
	if rec = e.call(http.MethodGet, "/v1/agents", e.signUpToken("c@example.com"), "", ""); rec.Body.String() != "[]" && strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("an owner with no agents gets %q, want []", rec.Body)
	}
}

func TestP6_AnotherOwnerCannotChangeAnAgent(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("a@example.com")
	_, b := e.signUp("b@example.com")
	theirs := e.mustCreateAgent(b)
	path := "/v1/agents/" + theirs.Id.String()
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"patch":  e.call(http.MethodPatch, path, a, "x1", `{"frozen":true}`),
		"delete": e.call(http.MethodDelete, path, a, "x2", ""),
		"rotate": e.call(http.MethodPost, path+"/key", a, "x3", ""),
	} {
		if rec.Code != 404 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if err := e.authenticate(theirs.Key); err != nil {
		t.Errorf("B's key was changed by A: %v", err)
	}
	var status string
	if err := e.pool.QueryRow(context.Background(), "select status from agents where id = $1", theirs.Id).Scan(&status); err != nil || status != "active" {
		t.Errorf("status = %q, %v", status, err)
	}
}

func TestStoredReplies_AreSealed(t *testing.T) {
	e := newEnv(t)
	e.signUp("sealed@example.com")
	if n := e.count("select count(*) from idempotency where position(convert_to('sealed@example.com', 'utf8') in response) > 0"); n != 0 {
		t.Errorf("%d stored replies are plain text", n)
	}
}

// Go sorts bytewise and en_US.utf8 ignores punctuation first, so these two hosts order differently in each.
func TestAgentSellers_SameOrderEverywhere(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	body := `{"name":"Scout","rules":{"per_purchase":"1","daily":"5","allowed_sellers":["ab.test","a-c.test"]}}`
	rec, a := e.createAgent(token, "k1", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want := strings.Join(a.Rules.AllowedSellers, ",")
	path := "/v1/agents/" + a.Id.String()
	var one api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &one)
	var list []api.Agent
	decode(t, e.call(http.MethodGet, "/v1/agents", token, "", ""), &list)
	if got := strings.Join(one.Rules.AllowedSellers, ","); got != want {
		t.Errorf("GET agent sellers = %s, create reply = %s", got, want)
	}
	if got := strings.Join(list[0].Rules.AllowedSellers, ","); got != want {
		t.Errorf("list sellers = %s, create reply = %s", got, want)
	}
	patched := e.call(http.MethodPatch, path, token, "p1", `{"rules":{"allowed_sellers":["ab.test","a-c.test"]}}`)
	var got api.Agent
	decode(t, patched, &got)
	if patched.Code != 200 || got.Rules.Version != 1 {
		t.Errorf("an identical seller list must not bump the version: %d %s", patched.Code, patched.Body)
	}
}

var etagPattern = regexp.MustCompile(`^"[0-9a-f]{64}"$`)

// etag reads the agent at path and returns its ETag.
func (e *env) etag(token, path string) string {
	e.t.Helper()
	rec := e.call(http.MethodGet, path, token, "", "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("read agent: %d %s", rec.Code, rec.Body)
	}
	return rec.Header().Get("ETag")
}

func ifMatch(tag string) http.Header { return http.Header{"If-Match": {tag}} }

func TestGetAgent_ETagChangesWithTheList(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	path := "/v1/agents/" + e.mustCreateAgent(token).Id.String()
	first := e.etag(token, path)
	if !etagPattern.MatchString(first) {
		t.Fatalf("ETag = %q, want a quoted sha256 hex", first)
	}
	patch := func(body string) {
		t.Helper()
		if rec := e.call(http.MethodPatch, path, token, uuid.NewString(), body); rec.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	patch(`{"rules":{"daily":"7"},"frozen":true}`)
	if got := e.etag(token, path); got != first {
		t.Errorf("a change outside the seller list moved the ETag: %s to %s", first, got)
	}
	patch(`{"rules":{"allowed_sellers":["SELLER.test","api.example.org"]}}`)
	if got := e.etag(token, path); got != first {
		t.Errorf("the same sellers in another order and case moved the ETag: %s to %s", first, got)
	}
	patch(`{"rules":{"allowed_sellers":["api.example.org","seller.test","new.test"]}}`)
	added := e.etag(token, path)
	patch(`{"rules":{"allowed_sellers":[]}}`)
	emptied := e.etag(token, path)
	if added == first || emptied == added || emptied == first || !etagPattern.MatchString(emptied) {
		t.Errorf("ETags %s, %s, %s: each seller list needs its own", first, added, emptied)
	}
}

func TestPatchRules_StaleIfMatch_412NoWrite(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	path := "/v1/agents/" + e.mustCreateAgent(token).Id.String()
	stale := e.etag(token, path)
	if rec := e.call(http.MethodPatch, path, token, uuid.NewString(), `{"rules":{"allowed_sellers":["other.test"]}}`); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	before := e.call(http.MethodGet, path, token, "", "").Body.String()
	body := `{"rules":{"daily":"3","allowed_sellers":["other.test","more.test"]},"frozen":true}`
	rec := e.callWith(context.Background(), http.MethodPatch, path, token, uuid.NewString(), body, ifMatch(stale))
	var refused api.Error
	decode(t, rec, &refused)
	if rec.Code != http.StatusPreconditionFailed || refused.Reason != "precondition_failed" {
		t.Fatalf("stale If-Match: %d %s, want 412 precondition_failed", rec.Code, rec.Body)
	}
	if after := e.call(http.MethodGet, path, token, "", "").Body.String(); after != before {
		t.Fatalf("a refused patch changed the agent:\n%s\n%s", before, after)
	}
	for _, tag := range []string{e.etag(token, path), `"x", ` + e.etag(token, path), "*"} {
		key := uuid.NewString()
		if rec := e.callWith(context.Background(), http.MethodPatch, path, token, key, `{"rules":{"daily":"4"}}`, ifMatch(tag)); rec.Code != http.StatusOK {
			t.Errorf("If-Match %s: %d %s, want 200", tag, rec.Code, rec.Body)
		}
	}
}

func TestPatchRules_Duplicate_SameReply(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	path := "/v1/agents/" + e.mustCreateAgent(token).Id.String()
	tag := e.etag(token, path)
	body := `{"rules":{"allowed_sellers":["api.example.org","seller.test","new.test"]}}`
	first := e.callWith(context.Background(), http.MethodPatch, path, token, "d1", body, ifMatch(tag))
	// The ETag is stale by now: the repeat still gets the stored reply, not a 412.
	second := e.callWith(context.Background(), http.MethodPatch, path, token, "d1", body, ifMatch(tag))
	if first.Code != http.StatusOK || second.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("replies %d %s and %d %s, want the same 200 twice", first.Code, first.Body, second.Code, second.Body)
	}
	var got api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &got)
	if got.Rules.Version != 2 || !slices.Contains(got.Rules.AllowedSellers, "new.test") {
		t.Errorf("agent %+v, want version 2 with new.test: applied once", got.Rules)
	}
}

func TestPatchRules_Concurrent_OneWins(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	path := "/v1/agents/" + e.mustCreateAgent(token).Id.String()
	tag := e.etag(token, path)
	replies := burst(t, 10, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"rules":{"allowed_sellers":["api.example.org","seller.test","s%d.test"]}}`, i)
		return e.callWith(ctx, http.MethodPatch, path, token, uuid.NewString(), body, ifMatch(tag))
	})
	var winner api.Agent
	wins := 0
	for i, rec := range replies {
		switch rec.Code {
		case http.StatusOK:
			wins++
			decode(t, rec, &winner)
		case http.StatusPreconditionFailed:
		default:
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if wins != 1 {
		t.Fatalf("%d patches won on one ETag, want exactly 1", wins)
	}
	var got api.Agent
	decode(t, e.call(http.MethodGet, path, token, "", ""), &got)
	if got.Rules.Version != 2 || !slices.Equal(got.Rules.AllowedSellers, winner.Rules.AllowedSellers) {
		t.Errorf("stored %+v, want the winner's list %v at version 2", got.Rules, winner.Rules.AllowedSellers)
	}
}

func TestKeyBearingReplies_AreNotCacheable(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	created, a := e.createAgent(token, "c1", createBody)
	replayed, _ := e.createAgent(token, "c1", createBody)
	path := "/v1/agents/" + a.Id.String() + "/key"
	rotated := e.call(http.MethodPost, path, token, "r1", "")
	rotatedAgain := e.call(http.MethodPost, path, token, "r1", "")
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"create": created, "create replay": replayed, "rotate": rotated, "rotate replay": rotatedAgain,
	} {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
	}
}
