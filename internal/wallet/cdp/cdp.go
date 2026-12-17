// Package cdp is the Coinbase CDP custody provider adapter (ADRs 0085 and 0102): it creates one EVM account per
// provider-held agent and asks CDP to sign that wallet's payment hashes. It speaks CDP's REST API with the standard
// library. It has been tested only against the fake in cdpfake and has not run against a real CDP account.
package cdp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet"
)

// Name is the provider's name in a wallet key reference, cdp:<address>, and in the routing signer (ADR 0099).
const Name = "cdp"

const (
	maxReply      = 64 << 10
	bearerSeconds = 120
)

// idempotencySpace derives each agent's create key: CDP takes only a UUID v4 there, and the same agent must send the
// same key.
var idempotencySpace = uuid.MustParse("6f1d1b0e-3c55-4d1e-9a7c-2b8f0c4e5a71")

// Settings are the operator's CDP API key and wallet secret, and the API's base URL (no trailing slash).
type Settings struct {
	KeyID     string
	Key       ed25519.PrivateKey
	WalletKey *ecdsa.PrivateKey
	URL       string
}

const redacted = "cdp.Settings{<redacted>}"

// String, GoString and LogValue never print the keys: without them %+v prints both keys as decimal numbers.
func (Settings) String() string { return redacted }

// GoString makes %#v redact too.
func (Settings) GoString() string { return redacted }

// LogValue makes slog redact too.
func (Settings) LogValue() slog.Value { return slog.StringValue(redacted) }

// Client calls CDP. It is safe for concurrent use.
type Client struct {
	s     Settings
	host  string // the base URL's host and path, the start of every token's uri
	clock clock.Clock
	http  *http.Client
	// Timeout bounds each call to CDP, whatever the caller's own deadline.
	Timeout time.Duration
}

// New returns a client for s, which config has already checked; clk dates the request tokens.
func New(s Settings, clk clock.Clock) *Client {
	host := ""
	if u, err := url.Parse(s.URL); err == nil {
		host = u.Host + u.Path
	}
	return &Client{s: s, host: host, clock: clk, Timeout: 10 * time.Second, http: &http.Client{
		// A redirect would carry both tokens to another host; a 3xx is a failure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

const clientRedacted = "cdp.Client{<redacted>}"

// String, GoString and LogValue never print the settings.
func (Client) String() string { return clientRedacted }

// GoString makes %#v redact too.
func (Client) GoString() string { return clientRedacted }

// LogValue makes slog redact too.
func (Client) LogValue() slog.Value { return slog.StringValue(clientRedacted) }

// unavailable is every failure of a call to CDP: only the operation and the status, never CDP's text.
func unavailable(op string, status int) error {
	if status == 0 {
		return fmt.Errorf("%w (cdp %s: no answer)", wallet.ErrProviderUnavailable, op)
	}
	return fmt.Errorf("%w (cdp %s: status %d)", wallet.ErrProviderUnavailable, op, status)
}

type account struct {
	Address string `json:"address"`
}

// CreateAccount makes the agent's account at CDP, named by the agent ID, and returns its checksummed address and the
// wallet key reference cdp:<address>. A second call for the same agent returns the same account: the idempotency key
// derives from the agent ID, and a taken name is read back by name.
func (c *Client) CreateAccount(ctx context.Context, agentID uuid.UUID) (address, ref string, err error) {
	name := agentID.String()
	key := uuid.NewHash(sha256.New(), idempotencySpace, agentID[:], 4)
	status, reply, err := c.do(ctx, "create", http.MethodPost, "/v2/evm/accounts", map[string]string{"name": name}, key.String())
	if err != nil {
		return "", "", err
	}
	op := "create"
	if status == http.StatusConflict {
		op = "read by name"
		if status, reply, err = c.do(ctx, op, http.MethodGet, "/v2/evm/accounts/by-name/"+name, nil, ""); err != nil {
			return "", "", err
		}
	}
	var a account
	if (status != http.StatusCreated && status != http.StatusOK) || json.Unmarshal(reply, &a) != nil || !common.IsHexAddress(a.Address) || !strings.HasPrefix(a.Address, "0x") {
		return "", "", unavailable(op, status)
	}
	address = common.HexToAddress(a.Address).Hex()
	return address, Name + ":" + address, nil
}

// SignHash asks CDP to sign digest with the account behind ref, cdp:<address>, and returns 65 bytes with v 0 or 1.
// It does not recover the signer: Chain.SignAuthorization checks the signature against the wallet's address.
func (c *Client) SignHash(ctx context.Context, ref string, digest [32]byte) ([]byte, error) {
	rest, ok := strings.CutPrefix(ref, Name+":")
	if !ok || !strings.HasPrefix(rest, "0x") || !common.IsHexAddress(rest) {
		return nil, errors.New("cdp: not a cdp account reference")
	}
	path := "/v2/evm/accounts/" + common.HexToAddress(rest).Hex() + "/sign"
	status, reply, err := c.do(ctx, "sign", http.MethodPost, path, map[string]string{"hash": hexutil.Encode(digest[:])}, "")
	if err != nil {
		return nil, err
	}
	var out struct {
		Signature string `json:"signature"`
	}
	if status != http.StatusOK || json.Unmarshal(reply, &out) != nil {
		return nil, unavailable("sign", status)
	}
	sig, err := hexutil.Decode(out.Signature)
	if err != nil || len(sig) != 65 {
		return nil, unavailable("sign", status)
	}
	switch sig[64] {
	case 0, 1:
	case 27, 28:
		sig[64] -= 27
	default:
		return nil, unavailable("sign", status)
	}
	return sig, nil
}

// do sends one call with its tokens and returns the status and up to maxReply bytes of the reply. A POST carries the
// wallet token too. The error, when there is one, is fixed text: the transport's own names the URL.
func (c *Client) do(ctx context.Context, op, method, path string, body any, idempotencyKey string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return 0, nil, unavailable(op, 0)
		}
	}
	uri := method + " " + c.host + path
	req, err := http.NewRequestWithContext(ctx, method, c.s.URL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, unavailable(op, 0)
	}
	bearer, err := c.bearer(uri)
	if err != nil {
		return 0, nil, unavailable(op, 0)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		walletToken, err := c.walletToken(uri, raw)
		if err != nil {
			return 0, nil, unavailable(op, 0)
		}
		req.Header.Set("X-Wallet-Auth", walletToken)
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("X-Idempotency-Key", idempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, unavailable(op, 0)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return 0, nil, unavailable(op, 0)
	}
	return resp.StatusCode, reply, nil
}

// bearer is the API key's token for one call: EdDSA, valid for two minutes.
func (c *Client) bearer(uri string) (string, error) {
	nonce, err := randomHex()
	if err != nil {
		return "", err
	}
	now := c.clock.Now().Unix()
	header := map[string]string{"alg": "EdDSA", "kid": c.s.KeyID, "nonce": nonce, "typ": "JWT"}
	claims := map[string]any{"sub": c.s.KeyID, "iss": "cdp", "aud": []string{"cdp_service"}, "nbf": now, "exp": now + bearerSeconds, "uri": uri}
	return token(header, claims, func(input []byte) ([]byte, error) { return ed25519.Sign(c.s.Key, input), nil })
}

// walletToken is the wallet secret's token for one POST: ES256 over the body's hash. Each body this client sends has
// one key, so the bytes sent are already the sorted form CDP hashes.
func (c *Client) walletToken(uri string, body []byte) (string, error) {
	jti, err := randomHex()
	if err != nil {
		return "", err
	}
	now := c.clock.Now().Unix()
	sum := sha256.Sum256(body)
	header := map[string]string{"alg": "ES256", "typ": "JWT"}
	claims := map[string]any{"iat": now, "nbf": now, "jti": jti, "uris": []string{uri}, "reqHash": hex.EncodeToString(sum[:])}
	return token(header, claims, func(input []byte) ([]byte, error) {
		digest := sha256.Sum256(input)
		r, s, err := ecdsa.Sign(rand.Reader, c.s.WalletKey, digest[:])
		if err != nil {
			return nil, err
		}
		sig := make([]byte, 64) // JWS ES256 is R and S, 32 bytes each, not ASN.1
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
		return sig, nil
	})
}

// token builds a compact JWS: base64url of the header and claims JSON, and of the signature over "header.claims".
func token(header, claims any, sign func([]byte) ([]byte, error)) (string, error) {
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	cl, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(cl)
	sig, err := sign([]byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func randomHex() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
