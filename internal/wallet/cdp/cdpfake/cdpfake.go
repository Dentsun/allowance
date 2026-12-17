// Package cdpfake is a stand-in for the Coinbase CDP REST API, for tests: it serves the three operations the cdp
// adapter uses under /platform/v2, checks both request tokens, holds real secp256k1 keys for the accounts it creates,
// and can be told to fail, stall or sign with a key that belongs to no account. It is not a _test package so the
// end-to-end build can serve it too; the gateway binary never imports it.
package cdpfake

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
)

// LeakMarker is in every error message the fake sends, so a test can assert provider text never escapes the adapter.
const LeakMarker = "cdpfake-provider-text-must-not-leak"

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,34}[A-Za-z0-9]$`)
	hashPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
)

type storedReply struct {
	body   []byte // the canonical request body the key was first used with
	status int
	reply  []byte
}

// Fake is the fake CDP server. Its methods are safe to call while requests run.
type Fake struct {
	keyID     string
	apiKey    ed25519.PublicKey
	walletKey *ecdsa.PublicKey
	clk       clock.Clock
	// OnSign, when set before the fake serves, is told the checksummed address of each account it signs for. It runs
	// while the fake holds its lock, so it must be quick and must not call back into the fake.
	OnSign func(address string)

	mu       sync.Mutex
	byName   map[string]common.Address
	keys     map[common.Address]*ecdsa.PrivateKey
	replies  map[string]storedReply
	fail     int
	stall    time.Duration
	wrongKey *ecdsa.PrivateKey
	creates  int
	signs    int
	tokens   []string
}

// New returns a fake that accepts tokens from the API key keyID with public half apiKey and from the wallet secret
// with public half walletKey. It judges token times by clk, which must be the clock the client uses.
func New(keyID string, apiKey ed25519.PublicKey, walletKey *ecdsa.PublicKey, clk clock.Clock) *Fake {
	return &Fake{keyID: keyID, apiKey: apiKey, walletKey: walletKey, clk: clk,
		byName: map[string]common.Address{}, keys: map[common.Address]*ecdsa.PrivateKey{}, replies: map[string]storedReply{}}
}

// Serve starts a fake with fresh keys behind a test server, closed when the test ends, and returns it with a client
// pointed at it. clk must be the clock the test moves: the fake and the client both date tokens by it.
func Serve(t *testing.T, clk clock.Clock) (*Fake, *cdp.Client) {
	t.Helper()
	_, apiKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	walletKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = "organizations/fake/apiKeys/fake"
	f := New(keyID, apiKey.Public().(ed25519.PublicKey), &walletKey.PublicKey, clk)
	srv := httptest.NewServer(f.Handler())
	t.Cleanup(srv.Close)
	return f, cdp.New(cdp.Settings{KeyID: keyID, Key: apiKey, WalletKey: walletKey, URL: srv.URL + "/platform"}, clk)
}

// Fail makes every call answer status, with LeakMarker in the error message; 0 turns it off.
func (f *Fake) Fail(status int) { f.mu.Lock(); f.fail = status; f.mu.Unlock() }

// Stall makes every call wait d, or until its request ends, before it is answered; 0 turns it off.
func (f *Fake) Stall(d time.Duration) { f.mu.Lock(); f.stall = d; f.mu.Unlock() }

// SignWithWrongKey makes the sign call use a key that belongs to no account.
func (f *Fake) SignWithWrongKey(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wrongKey = nil
	if on {
		f.wrongKey = mustKey()
	}
}

// Creates is how many accounts the create call made.
func (f *Fake) Creates() int { f.mu.Lock(); defer f.mu.Unlock(); return f.creates }

// Signs is how many signatures the sign call returned.
func (f *Fake) Signs() int { f.mu.Lock(); defer f.mu.Unlock(); return f.signs }

// Address is the checksummed address of the account named name, or "" when there is none.
func (f *Fake) Address(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.byName[name]; ok {
		return a.Hex()
	}
	return ""
}

// AddAccount makes an account under name directly, as an earlier request whose reply was lost would have, and returns
// its address. It does not count as a create.
func (f *Fake) AddAccount(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(name).Hex()
}

// Tokens returns every bearer and wallet token the fake has seen, for tests that assert none leaks.
func (f *Fake) Tokens() []string { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.tokens) }

// Handler serves POST /platform/v2/evm/accounts, GET /platform/v2/evm/accounts/by-name/{name} and
// POST /platform/v2/evm/accounts/{address}/sign.
func (f *Fake) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /platform/v2/evm/accounts", f.create)
	mux.HandleFunc("GET /platform/v2/evm/accounts/by-name/{name}", f.byNameRead)
	mux.HandleFunc("POST /platform/v2/evm/accounts/{address}/sign", f.sign)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body is read first: the server notices a client that hung up, and ends the stall, only after that.
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "unreadable body")
			return
		}
		f.mu.Lock()
		stall, fail := f.stall, f.fail
		f.mu.Unlock()
		if stall > 0 {
			select {
			case <-time.After(stall):
			case <-r.Context().Done():
				return
			}
		}
		if fail != 0 {
			writeError(w, fail, "internal", "told to fail")
			return
		}
		if why := f.checkTokens(r, body); why != "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", why)
			return
		}
		if k := r.Header.Get("X-Idempotency-Key"); k != "" {
			if id, err := uuid.Parse(k); err != nil || id.Version() != 4 {
				writeError(w, http.StatusBadRequest, "invalid_request", "the idempotency key is not a UUID v4")
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		mux.ServeHTTP(w, r)
	})
}

func (f *Fake) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	body, _ := io.ReadAll(r.Body)
	if json.Unmarshal(body, &in) != nil || !namePattern.MatchString(in.Name) {
		writeError(w, http.StatusBadRequest, "invalid_request", "bad name")
		return
	}
	canon := canonical(body)
	key := r.Header.Get("X-Idempotency-Key")
	f.mu.Lock()
	defer f.mu.Unlock()
	if prior, seen := f.replies[key]; key != "" && seen {
		if !bytes.Equal(prior.body, canon) {
			writeError(w, http.StatusUnprocessableEntity, "idempotency_error", "key reused with another body")
			return
		}
		writeJSON(w, prior.status, prior.reply)
		return
	}
	if _, taken := f.byName[in.Name]; taken {
		writeError(w, http.StatusConflict, "already_exists", "EVM account with the given name already exists.")
		return
	}
	reply, _ := json.Marshal(map[string]string{"address": f.add(in.Name).Hex(), "name": in.Name})
	f.creates++
	if key != "" {
		f.replies[key] = storedReply{body: canon, status: http.StatusCreated, reply: reply}
	}
	writeJSON(w, http.StatusCreated, reply)
}

func (f *Fake) byNameRead(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	address := f.Address(name)
	if address == "" {
		writeError(w, http.StatusNotFound, "not_found", "EVM account with the given name not found.")
		return
	}
	reply, _ := json.Marshal(map[string]string{"address": address, "name": name})
	writeJSON(w, http.StatusOK, reply)
}

func (f *Fake) sign(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hash string `json:"hash"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || !hashPattern.MatchString(in.Hash) {
		writeError(w, http.StatusBadRequest, "invalid_request", "bad hash")
		return
	}
	address := r.PathValue("address")
	f.mu.Lock()
	defer f.mu.Unlock()
	key, ok := f.keys[common.HexToAddress(address)]
	if !common.IsHexAddress(address) || !ok {
		writeError(w, http.StatusNotFound, "not_found", "EVM account with the given address not found.")
		return
	}
	if f.wrongKey != nil {
		key = f.wrongKey
	}
	sig, err := crypto.Sign(hexutil.MustDecode(in.Hash), key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "sign failed")
		return
	}
	sig[64] += 27 // the documented form ends in 1b or 1c
	f.signs++
	if f.OnSign != nil {
		f.OnSign(common.HexToAddress(address).Hex())
	}
	reply, _ := json.Marshal(map[string]string{"signature": hexutil.Encode(sig)})
	writeJSON(w, http.StatusOK, reply)
}

// add makes and stores a new account; the caller holds mu.
func (f *Fake) add(name string) common.Address {
	k := mustKey()
	a := crypto.PubkeyToAddress(k.PublicKey)
	f.byName[name], f.keys[a] = a, k
	return a
}

// checkTokens checks the bearer token on every call and the wallet token on a POST, and returns why they fail, or "".
func (f *Fake) checkTokens(r *http.Request, body []byte) string {
	uri := r.Method + " " + r.Host + r.URL.Path
	now := f.clk.Now().Unix()
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "no bearer token"
	}
	f.record(bearer)
	var bh struct{ Alg, Kid, Nonce, Typ string }
	var bc struct {
		Sub, Iss string
		Aud      []string
		Nbf, Exp int64
		URI      string `json:"uri"`
	}
	input, sig, ok := decode(bearer, &bh, &bc)
	switch {
	case !ok:
		return "malformed bearer token"
	case bh.Alg != "EdDSA" || bh.Kid != f.keyID || bh.Typ != "JWT" || bh.Nonce == "":
		return "bad bearer header"
	case bc.Sub != f.keyID || bc.Iss != "cdp" || !slices.Equal(bc.Aud, []string{"cdp_service"}) || bc.URI != uri:
		return "bad bearer claims"
	case bc.Exp != bc.Nbf+120 || abs(bc.Nbf-now) > 60:
		return "bearer token out of time"
	case !ed25519.Verify(f.apiKey, input, sig):
		return "bad bearer signature"
	}
	if r.Method != http.MethodPost {
		return ""
	}
	wallet := r.Header.Get("X-Wallet-Auth")
	f.record(wallet)
	var wh struct{ Alg, Typ string }
	var wc struct {
		Iat, Nbf int64
		Jti      string
		Uris     []string
		ReqHash  string `json:"reqHash"`
	}
	input, sig, ok = decode(wallet, &wh, &wc)
	digest := sha256.Sum256(input)
	sum := sha256.Sum256(canonical(body))
	switch {
	case !ok:
		return "malformed wallet token"
	case wh.Alg != "ES256" || wh.Typ != "JWT":
		return "bad wallet header"
	case wc.Jti == "" || !slices.Equal(wc.Uris, []string{uri}) || wc.ReqHash != hex.EncodeToString(sum[:]):
		return "bad wallet claims"
	case abs(wc.Nbf-now) > 60 || abs(wc.Iat-now) > 60:
		return "wallet token out of time"
	case len(sig) != 64 || !ecdsa.Verify(f.walletKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])):
		return "bad wallet signature"
	}
	return ""
}

func (f *Fake) record(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if token != "" {
		f.tokens = append(f.tokens, token)
	}
}

// decode splits a compact JWT, decodes its header and claims into h and c, and returns the signing input and the
// signature.
func decode(token string, h, c any) (input, sig []byte, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, false
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	cb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || json.Unmarshal(hb, h) != nil || json.Unmarshal(cb, c) != nil {
		return nil, nil, false
	}
	return []byte(parts[0] + "." + parts[1]), sig, true
}

// canonical is the body CDP hashes: decoded and re-encoded compact, which sorts object keys at every level.
func canonical(body []byte) []byte {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return body
	}
	out, _ := json.Marshal(v)
	return out
}

func writeError(w http.ResponseWriter, status int, errType, msg string) {
	reply, _ := json.Marshal(map[string]string{"errorType": errType, "errorMessage": msg + " (" + LeakMarker + ")"})
	writeJSON(w, status, reply)
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func mustKey() *ecdsa.PrivateKey {
	k, err := crypto.GenerateKey()
	if err != nil {
		panic(err)
	}
	return k
}
