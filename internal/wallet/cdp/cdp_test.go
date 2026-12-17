package cdp_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
)

const keyID = "organizations/test-org/apiKeys/test-key"

var now = time.Unix(1_800_000_000, 0)

// settings makes fresh test keys: no key literal sits in the repository.
func settings(t *testing.T, url string) cdp.Settings {
	t.Helper()
	_, apiKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	walletKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return cdp.Settings{KeyID: keyID, Key: apiKey, WalletKey: walletKey, URL: url}
}

type seen struct {
	method, host, path string
	header             http.Header
	body               []byte
}

// recorder records every request before handing it on.
type recorder struct {
	mu   sync.Mutex
	reqs []seen
	next http.Handler
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rec.mu.Lock()
	rec.reqs = append(rec.reqs, seen{r.Method, r.Host, r.URL.Path, r.Header.Clone(), body})
	rec.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	rec.next.ServeHTTP(w, r)
}

func (rec *recorder) all() []seen {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return slices.Clone(rec.reqs)
}

type rig struct {
	fake   *cdpfake.Fake
	rec    *recorder
	client *cdp.Client
	s      cdp.Settings
}

func newRig(t *testing.T, clk clock.Clock) *rig {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	s := settings(t, srv.URL+"/platform")
	f := cdpfake.New(keyID, s.Key.Public().(ed25519.PublicKey), &s.WalletKey.PublicKey, clk)
	rec.next = f.Handler()
	c := cdp.New(s, clk)
	c.Timeout = 300 * time.Millisecond
	return &rig{fake: f, rec: rec, client: c, s: s}
}

func newAgentID(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// jwtParts decodes a compact JWT into its header, its claims, the signing input and the signature.
func jwtParts(t *testing.T, token string) (header, claims map[string]any, input, sig []byte) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("a token of %d parts", len(parts))
	}
	for i, out := range []*map[string]any{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(raw, out) != nil {
			t.Fatalf("part %d is not base64url JSON: %v", i, err)
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	return header, claims, []byte(parts[0] + "." + parts[1]), sig
}

func keysOf(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func isHex16(v any) bool {
	s, _ := v.(string)
	_, err := hex.DecodeString(s)
	return len(s) == 32 && err == nil
}

func TestCDP_RequestTokens_Shape(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	ctx := context.Background()
	if _, _, err := g.client.CreateAccount(ctx, newAgentID(t)); err != nil {
		t.Fatal(err)
	}
	taken := newAgentID(t)
	g.fake.AddAccount(taken.String())
	_, ref, err := g.client.CreateAccount(ctx, taken) // 409, then the read by name
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.client.SignHash(ctx, ref, sha256.Sum256([]byte("payment"))); err != nil {
		t.Fatal(err)
	}
	reqs := g.rec.all()
	var methods []string
	for _, r := range reqs {
		methods = append(methods, r.method+" "+r.path)
	}
	if len(reqs) != 4 || reqs[2].method != http.MethodGet || !strings.HasSuffix(reqs[3].path, "/sign") {
		t.Fatalf("requests %v: want create, create, read by name, sign", methods)
	}
	nbf := float64(now.Unix())
	for _, r := range reqs {
		uri := r.method + " " + r.host + r.path
		if !strings.Contains(uri, "/platform/v2/evm/accounts") {
			t.Errorf("uri %q lacks the base path", uri)
		}
		bearer, ok := strings.CutPrefix(r.header.Get("Authorization"), "Bearer ")
		if !ok {
			t.Fatalf("%s: no bearer token", uri)
		}
		h, c, input, sig := jwtParts(t, bearer)
		if !slices.Equal(keysOf(h), []string{"alg", "kid", "nonce", "typ"}) || h["alg"] != "EdDSA" || h["kid"] != keyID || h["typ"] != "JWT" || !isHex16(h["nonce"]) {
			t.Errorf("%s: bearer header %v", uri, h)
		}
		aud, _ := c["aud"].([]any)
		if !slices.Equal(keysOf(c), []string{"aud", "exp", "iss", "nbf", "sub", "uri"}) || c["sub"] != keyID || c["iss"] != "cdp" ||
			len(aud) != 1 || aud[0] != "cdp_service" || c["nbf"] != nbf || c["exp"] != nbf+120 || c["uri"] != uri {
			t.Errorf("%s: bearer claims %v", uri, c)
		}
		if !ed25519.Verify(g.s.Key.Public().(ed25519.PublicKey), input, sig) {
			t.Errorf("%s: the bearer signature does not verify", uri)
		}
		wallet := r.header.Get("X-Wallet-Auth")
		if r.method == http.MethodGet {
			if wallet != "" {
				t.Errorf("%s carries a wallet token", uri)
			}
			continue
		}
		h, c, input, sig = jwtParts(t, wallet)
		sum := sha256.Sum256(r.body)
		uris, _ := c["uris"].([]any)
		if !slices.Equal(keysOf(h), []string{"alg", "typ"}) || h["alg"] != "ES256" || h["typ"] != "JWT" {
			t.Errorf("%s: wallet header %v", uri, h)
		}
		if !slices.Equal(keysOf(c), []string{"iat", "jti", "nbf", "reqHash", "uris"}) || c["iat"] != nbf || c["nbf"] != nbf || !isHex16(c["jti"]) ||
			len(uris) != 1 || uris[0] != uri || c["reqHash"] != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: wallet claims %v", uri, c)
		}
		digest := sha256.Sum256(input)
		if len(sig) != 64 || !ecdsa.Verify(&g.s.WalletKey.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			t.Errorf("%s: the wallet signature (%d bytes) does not verify as R and S", uri, len(sig))
		}
		key := r.header.Get("X-Idempotency-Key")
		if sign := strings.HasSuffix(r.path, "/sign"); sign != (key == "") {
			t.Errorf("%s: idempotency key %q; want one on a create and none on a sign", uri, key)
		}
	}
}

func TestCDP_CreateAccount_NamedByAgentAndIdempotent(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	ctx := context.Background()
	first := newAgentID(t)
	address, ref, err := g.client.CreateAccount(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if address != common.HexToAddress(address).Hex() || g.fake.Address(first.String()) != address || ref != "cdp:"+address {
		t.Fatalf("address %q, reference %q, the fake's %q: want the checksummed address named by the agent ID", address, ref, g.fake.Address(first.String()))
	}
	again, againRef, err := g.client.CreateAccount(ctx, first)
	if err != nil || again != address || againRef != ref || g.fake.Creates() != 1 {
		t.Fatalf("a second create for one agent: %q %v, %d accounts; want the same address and one account", again, err, g.fake.Creates())
	}
	second := newAgentID(t)
	other, _, err := g.client.CreateAccount(ctx, second)
	if err != nil || other == address || g.fake.Creates() != 2 {
		t.Fatalf("another agent: %q %v, %d accounts", other, err, g.fake.Creates())
	}
	var keys []string
	for _, r := range g.rec.all() {
		keys = append(keys, r.header.Get("X-Idempotency-Key"))
	}
	for _, k := range keys {
		if id, err := uuid.Parse(k); err != nil || id.Version() != 4 {
			t.Errorf("idempotency key %q is not a UUID v4", k)
		}
	}
	if len(keys) != 3 || keys[0] != keys[1] || keys[0] == keys[2] {
		t.Errorf("idempotency keys %v: want one per agent", keys)
	}
	// The name is taken by an account an earlier request made: the read by name finds it and no second is made.
	lost := newAgentID(t)
	made := g.fake.AddAccount(lost.String())
	found, foundRef, err := g.client.CreateAccount(ctx, lost)
	if err != nil || found != made || foundRef != "cdp:"+made || g.fake.Creates() != 2 {
		t.Fatalf("a taken name: %q %v, %d accounts; want %q", found, err, g.fake.Creates(), made)
	}
}

func TestCDP_SecretsNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	g := newRig(t, clock.NewFake(now))
	ctx := context.Background()
	_, ref, err := g.client.CreateAccount(ctx, newAgentID(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.client.SignHash(ctx, ref, [32]byte{1}); err != nil {
		t.Fatal(err)
	}
	var errs []error
	for name, fault := range map[string]func(){
		"500":   func() { g.fake.Fail(http.StatusInternalServerError) },
		"401":   func() { g.fake.Fail(http.StatusUnauthorized) },
		"3xx":   func() { g.fake.Fail(http.StatusTemporaryRedirect) },
		"stall": func() { g.fake.Stall(5 * time.Second) },
	} {
		fault()
		_, _, createErr := g.client.CreateAccount(ctx, newAgentID(t))
		_, signErr := g.client.SignHash(ctx, ref, [32]byte{2})
		for _, err := range []error{createErr, signErr} {
			if !errors.Is(err, wallet.ErrProviderUnavailable) {
				t.Errorf("%s: %v, want the provider sentinel", name, err)
			}
			errs = append(errs, err)
		}
		g.fake.Fail(0)
		g.fake.Stall(0)
	}
	bad := stub(t, http.StatusOK, `{"signature":"0x`+cdpfake.LeakMarker+`"}`)
	_, err = cdp.New(settings(t, bad.URL), clock.NewFake(now)).SignHash(ctx, ref, [32]byte{3})
	if !errors.Is(err, wallet.ErrProviderUnavailable) {
		t.Errorf("a malformed signature: %v, want the provider sentinel", err)
	}
	errs = append(errs, err)

	walletDER, err := x509.MarshalPKCS8PrivateKey(g.s.WalletKey)
	if err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{
		"key secret base64":    base64.StdEncoding.EncodeToString(g.s.Key),
		"wallet secret base64": base64.StdEncoding.EncodeToString(walletDER),
		"key hex":              hex.EncodeToString(g.s.Key),
		"key bytes":            strings.Trim(fmt.Sprintf("%d", []byte(g.s.Key)), "[]"),
		"wallet D decimal":     g.s.WalletKey.D.String(),
		"wallet D hex":         g.s.WalletKey.D.Text(16),
		"provider text":        cdpfake.LeakMarker,
	}
	tokens := g.fake.Tokens()
	if len(tokens) == 0 {
		t.Fatal("the fake saw no token")
	}
	for i, tok := range tokens {
		secrets[fmt.Sprintf("token %d", i)] = tok
	}
	outputs := map[string]string{"logs": logs.String()}
	for i, err := range errs {
		outputs[fmt.Sprintf("error %d", i)] = fmt.Sprint(err)
	}
	s := g.s
	for name, v := range map[string]any{"client": *g.client, "client pointer": g.client, "settings": s, "settings pointer": &s} {
		outputs[name] = fmt.Sprintf("%v %+v %#v %s", v, v, v, v)
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "v", v)
		outputs[name+" slog"] = buf.String()
	}
	for out, text := range outputs {
		for secret, value := range secrets {
			if strings.Contains(text, value) {
				t.Errorf("%s holds the %s", out, secret)
			}
		}
	}
}

// stub answers every request with status and body.
func stub(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCDP_SignHash_RefusesABadReference(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	for _, ref := range []string{"", "cdp:", "cdp:nothex", "other:" + common.Address{1}.Hex(), "cdp:" + common.Address{1}.Hex() + "00"} {
		if sig, err := g.client.SignHash(context.Background(), ref, [32]byte{1}); err == nil || sig != nil {
			t.Errorf("reference %q signed", ref)
		}
	}
	if n := len(g.rec.all()); n != 0 {
		t.Errorf("%d requests reached the provider", n)
	}
}

func TestCDP_SignHash_NormalizesV(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	ctx := context.Background()
	address, ref, err := g.client.CreateAccount(ctx, newAgentID(t))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 { // both values of v come up
		digest := sha256.Sum256([]byte{byte(i)})
		sig, err := g.client.SignHash(ctx, ref, digest)
		if err != nil || len(sig) != 65 || sig[64] > 1 {
			t.Fatalf("signature %x, %v: want 65 bytes with v 0 or 1", sig, err)
		}
		pub, err := crypto.SigToPub(digest[:], sig)
		if err != nil || crypto.PubkeyToAddress(*pub).Hex() != address {
			t.Fatalf("the signature does not recover the account's address: %v", err)
		}
	}
	good := "0x" + strings.Repeat("11", 64)
	for v, want := range map[string]byte{"00": 0, "01": 1, "1b": 0, "1c": 1} {
		sig, err := cdp.New(settings(t, stub(t, http.StatusOK, `{"signature":"`+good+v+`"}`).URL), clock.NewFake(now)).SignHash(ctx, ref, [32]byte{1})
		if err != nil || len(sig) != 65 || sig[64] != want {
			t.Errorf("v %s: %x %v, want v %d", v, sig, err, want)
		}
	}
	for name, s := range map[string]string{"v 2": good + "02", "v 29": good + "1d", "64 bytes": good, "66 bytes": good + "1b1b", "no 0x": strings.Repeat("11", 65), "empty": ""} {
		_, err := cdp.New(settings(t, stub(t, http.StatusOK, `{"signature":"`+s+`"}`).URL), clock.NewFake(now)).SignHash(ctx, ref, [32]byte{1})
		if !errors.Is(err, wallet.ErrProviderUnavailable) {
			t.Errorf("%s: %v, want the provider sentinel", name, err)
		}
	}
}

func TestCDP_CreateAccount_TakenNameNotYetReadableIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	_, _, err := cdp.New(settings(t, srv.URL), clock.NewFake(now)).CreateAccount(context.Background(), newAgentID(t))
	if !errors.Is(err, wallet.ErrProviderUnavailable) {
		t.Fatalf("%v, want the provider sentinel", err)
	}
	for name, body := range map[string]string{"bad address": `{"address":"0x12"}`, "not JSON": `<html>`} {
		_, _, err := cdp.New(settings(t, stub(t, http.StatusCreated, body).URL), clock.NewFake(now)).CreateAccount(context.Background(), newAgentID(t))
		if !errors.Is(err, wallet.ErrProviderUnavailable) {
			t.Errorf("%s: %v, want the provider sentinel", name, err)
		}
	}
}

func TestCDP_NoRedirectFollowed(t *testing.T) {
	var hits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"address":"`+common.Address{1}.Hex()+`","signature":"0x`+strings.Repeat("11", 65)+`"}`)
	}))
	t.Cleanup(elsewhere.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // the redirect under test
	}))
	t.Cleanup(srv.Close)
	c := cdp.New(settings(t, srv.URL), clock.NewFake(now))
	_, _, createErr := c.CreateAccount(context.Background(), newAgentID(t))
	_, signErr := c.SignHash(context.Background(), "cdp:"+common.Address{1}.Hex(), [32]byte{1})
	for _, err := range []error{createErr, signErr} {
		if !errors.Is(err, wallet.ErrProviderUnavailable) {
			t.Errorf("%v, want the provider sentinel", err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the redirect was followed %d times, carrying the tokens to another host", n)
	}
}

// The fake's token checks hold: other keys, or a clock two minutes off, are refused before any account is made.
func TestCDP_Fake_RefusesTokensItCannotCheck(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	other := settings(t, g.s.URL)
	for name, c := range map[string]*cdp.Client{
		"other api key":       cdp.New(cdp.Settings{KeyID: keyID, Key: other.Key, WalletKey: g.s.WalletKey, URL: g.s.URL}, clock.NewFake(now)),
		"other wallet secret": cdp.New(cdp.Settings{KeyID: keyID, Key: g.s.Key, WalletKey: other.WalletKey, URL: g.s.URL}, clock.NewFake(now)),
		"other key id":        cdp.New(cdp.Settings{KeyID: "other", Key: g.s.Key, WalletKey: g.s.WalletKey, URL: g.s.URL}, clock.NewFake(now)),
		"stale clock":         cdp.New(g.s, clock.NewFake(now.Add(-2*time.Minute))),
	} {
		if _, _, err := c.CreateAccount(context.Background(), newAgentID(t)); !errors.Is(err, wallet.ErrProviderUnavailable) || !strings.Contains(err.Error(), "status 401") {
			t.Errorf("%s: %v, want a 401", name, err)
		}
	}
	if n := g.fake.Creates(); n != 0 {
		t.Errorf("%d accounts made", n)
	}
}

func TestCDP_Timeout_EndsAStalledCall(t *testing.T) {
	g := newRig(t, clock.NewFake(now))
	g.fake.Stall(10 * time.Second)
	start := time.Now()
	_, _, err := g.client.CreateAccount(context.Background(), newAgentID(t))
	if !errors.Is(err, wallet.ErrProviderUnavailable) || time.Since(start) > 3*time.Second {
		t.Fatalf("%v after %s: want the sentinel within the client's timeout", err, time.Since(start))
	}
}
