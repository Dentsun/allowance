// Package config loads the gateway's settings from ALLOWANCE_ environment variables.
package config

import (
	"bytes"
	"cmp"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/money"
)

const (
	minJWTKeyLen    = 32
	minMasterKeyLen = 32

	maxCheckSeconds   = 24 * 60 * 60
	maxTaskSteps      = 1000
	maxTaskSeconds    = 24 * 60 * 60
	minConfirmSeconds = 60
	maxConfirmSeconds = 24 * 60 * 60
	maxRate           = 1_000_000

	minFaucetGrant  = 100_000    // 0.10
	maxFaucetGrant  = 10_000_000 // 10.00
	maxFaucetPerDay = 10000
)

// Config holds what the gateway needs to start. Defaults match deploy/compose/compose.yml.
type Config struct {
	// DatabaseURL carries a password: it is never printed, logged or put in an error.
	DatabaseURL string
	HTTPHost    string
	HTTPPort    int
	// JWTKey signs owner session tokens and keys the idempotency fingerprint: it is never printed, logged or put in an error.
	JWTKey []byte
	// MasterKey seals wallet keys and stored idempotency replies: it is never printed, logged or put in an error.
	MasterKey []byte
	// ChainRPCURL may carry a provider API key: it is never printed, logged or put in an error.
	ChainRPCURL string
	ChainID     int64
	// TokenAddress is the one token the gateway pays in.
	TokenAddress common.Address
	// Env is "local" or "production" (the default). Plain-http seller hosts are honoured only in "local" (ADR 0032).
	Env string
	// SellerHTTPHosts are the seller host names that may be called over plain http. Every other seller needs https.
	SellerHTTPHosts []string
	// SellerPrivateHosts are https seller host names the operator trusts on a private address. Outside local mode every
	// other seller host the agent names is refused at connect time when it resolves to a non-public address (ADR 0098).
	SellerPrivateHosts []string
	// Issuers maps an issuer adapter's lower-case name to its base URL, without a trailing slash, from
	// ALLOWANCE_ISSUER_<NAME>_URL. At most one entry; empty means no issuer is offered. Owners never choose a URL, so a
	// client secret goes only where the operator pointed.
	Issuers map[string]string
	// IssuerCheckInterval is how often every active issuer connection is checked with a fresh token.
	IssuerCheckInterval time.Duration
	// RefundCheckInterval is how often the shop's orders are read for refunds of card purchases (ADR 0046).
	RefundCheckInterval time.Duration
	// PaymentProviders maps a shop's payment provider name to the base URL a card is sent to, without a trailing slash.
	// A card goes nowhere else (P5): a provider the shop names that is not here is refused.
	PaymentProviders map[string]string
	// TaskMaxSteps, TaskMaxDuration and TaskMaxCostMicro bound one task (ADR 0040). They are the limits a task gets when
	// none are given, and the most an owner may set.
	TaskMaxSteps     int32
	TaskMaxDuration  time.Duration
	TaskMaxCostMicro int64
	// ConfirmWait is how long a purchase waits for its owner's confirmation before it is declined (ADR 0090).
	ConfirmWait time.Duration
	// RelayerKey pays the gas of withdrawals: it is never printed, logged or put in an error. Nil means unset (ADR 0045).
	RelayerKey *ecdsa.PrivateKey
	// Hosted makes the gateway the public demo (ADR 0053): no model key, an https public URL, Secure session cookies.
	Hosted bool
	// PublicURL is the address visitors reach the gateway at, without a trailing slash. Required when Hosted.
	PublicURL string
	// ShopURL is the shop the run panel names for an owner's own MCP client, without a trailing slash (ADR 0075). Empty
	// means the panel shows no shop line. The gateway never calls it from this value: the shop a checkout talks to is the
	// seller's own.
	ShopURL string
	// TrustedProxies are the peers whose X-Forwarded-For names the client (ADR 0056). Empty means the peer is the client.
	TrustedProxies []netip.Prefix
	// SignupPerHour is how many sign-ups one client address may make an hour, all of them at once at most.
	SignupPerHour int
	// LoginPerHour is how many log-ins one client address, and separately one email, may make an hour (ADR 0063).
	LoginPerHour int
	// AgentRPS and AgentBurst limit each agent's calls on /mcp and the runner routes.
	AgentRPS   int
	AgentBurst int
	// FaucetKey is the testnet faucet pool's key (ADR 0055): it is never printed, logged or put in an error. Nil means unset.
	FaucetKey *ecdsa.PrivateKey
	// FaucetGrantMicro is what each new agent is granted, and FaucetPerDay how many grants a UTC day may make.
	FaucetGrantMicro int64
	FaucetPerDay     int32
	// RealMoney names the payment methods ("wallet", "card") the operator has allowed to spend real money, from
	// ALLOWANCE_REAL_MONEY (ADR 0087). Empty means test money only.
	RealMoney map[string]bool
	// CustodyCDP is the Coinbase CDP custody provider (ADRs 0085 and 0102). Nil means provider custody is off.
	CustodyCDP *CDP
}

// defaultCDPURL is CDP's REST API.
const defaultCDPURL = "https://api.cdp.coinbase.com/platform"

// cdpVars are the CDP settings, the three secrets first.
var cdpVars = []string{"ALLOWANCE_CUSTODY_CDP_KEY_ID", "ALLOWANCE_CUSTODY_CDP_KEY_SECRET", "ALLOWANCE_CUSTODY_CDP_WALLET_SECRET", "ALLOWANCE_CUSTODY_CDP_URL"}

var cdpKeyID = regexp.MustCompile(`^[\x21-\x7e]{1,255}$`)

// CDP is an operator's CDP API key and wallet secret, and the API's base URL without a trailing slash. Both keys are
// never printed, logged or put in an error.
type CDP struct {
	KeyID     string
	Key       ed25519.PrivateKey
	WalletKey *ecdsa.PrivateKey
	URL       string
}

// String names the key and the URL and redacts both keys: without it %+v prints them as decimal numbers.
func (c CDP) String() string {
	return fmt.Sprintf("config.CDP{key_id=%s url=%s key=<redacted> wallet_key=<redacted>}", c.KeyID, c.URL)
}

// GoString makes %#v redact too.
func (c CDP) GoString() string { return c.String() }

// LogValue makes slog redact too.
func (c CDP) LogValue() slog.Value {
	return slog.GroupValue(slog.String("key_id", c.KeyID), slog.String("url", c.URL), slog.String("key", "<redacted>"), slog.String("wallet_key", "<redacted>"))
}

// custodyCDP reads the CDP settings: the three secrets together or none, and the URL only with them. Every error is
// fixed text that never repeats a value.
func custodyCDP(local bool) (*CDP, error) {
	keyID, keySecret, walletSecret, rawURL := os.Getenv(cdpVars[0]), os.Getenv(cdpVars[1]), os.Getenv(cdpVars[2]), os.Getenv(cdpVars[3])
	set := 0
	for _, v := range []string{keyID, keySecret, walletSecret} {
		if v != "" {
			set++
		}
	}
	switch {
	case set == 0 && rawURL == "":
		return nil, nil
	case set == 0:
		return nil, errors.New("config: ALLOWANCE_CUSTODY_CDP_URL is set without the CDP key ID, key secret and wallet secret")
	case set < 3:
		return nil, errors.New("config: ALLOWANCE_CUSTODY_CDP_KEY_ID, ALLOWANCE_CUSTODY_CDP_KEY_SECRET and ALLOWANCE_CUSTODY_CDP_WALLET_SECRET are set together or not at all")
	case !cdpKeyID.MatchString(keyID):
		return nil, errors.New("config: ALLOWANCE_CUSTODY_CDP_KEY_ID must be 1 to 255 visible ASCII characters")
	}
	key, err := cdpAPIKey(keySecret)
	if err != nil {
		return nil, err
	}
	walletKey, err := cdpWalletKey(walletSecret)
	if err != nil {
		return nil, err
	}
	u, err := baseURL(cdpVars[3], cmp.Or(rawURL, defaultCDPURL), local)
	if err != nil {
		return nil, err
	}
	return &CDP{KeyID: keyID, Key: key, WalletKey: walletKey, URL: u}, nil
}

// cdpAPIKey parses an Ed25519 API key secret: base64 of the 64-byte seed and public key.
func cdpAPIKey(raw string) (ed25519.PrivateKey, error) {
	// shortcut: Ed25519 API keys only, add ES256 API keys if an operator needs one
	if strings.Contains(raw, "-----BEGIN") {
		return nil, errors.New("config: ALLOWANCE_CUSTODY_CDP_KEY_SECRET is an EC (PEM) API key; provider custody needs an Ed25519 API key")
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) != ed25519.PrivateKeySize || !bytes.Equal(ed25519.NewKeyFromSeed(b[:ed25519.SeedSize]), b) {
		return nil, errors.New("config: ALLOWANCE_CUSTODY_CDP_KEY_SECRET must be an Ed25519 API key secret: base64 of 64 bytes")
	}
	return ed25519.PrivateKey(b), nil
}

// cdpWalletKey parses a wallet secret: base64 of a PKCS#8 P-256 key.
func cdpWalletKey(raw string) (*ecdsa.PrivateKey, error) {
	bad := errors.New("config: ALLOWANCE_CUSTODY_CDP_WALLET_SECRET must be a CDP wallet secret: base64 of a PKCS#8 P-256 key")
	der, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, bad
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	ec, ok := k.(*ecdsa.PrivateKey)
	if err != nil || !ok || ec.Curve != elliptic.P256() {
		return nil, bad
	}
	return ec, nil
}

// testChains are the chain IDs that hold test money: the local chain and Base Sepolia (ADR 0087). Any other chain needs
// ALLOWANCE_REAL_MONEY=wallet. The refusal texts in Load name the same IDs and must change with this list.
var testChains = map[int64]bool{31337: true, 84532: true}

// BaseURL is where an MCP client reaches this gateway: the public address, else the local one on the gateway's port.
func (c Config) BaseURL() string {
	if c.PublicURL != "" {
		return c.PublicURL
	}
	return "http://127.0.0.1:" + strconv.Itoa(c.HTTPPort)
}

// FaucetOn says whether new agents get a faucet grant: only a hosted gateway with a pool key has a faucet.
func (c Config) FaucetOn() bool { return c.Hosted && c.FaucetKey != nil }

var providerName = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// Names of the form ALLOWANCE_ISSUER_*_URL are reserved for issuers: another setting must not use that shape.
var issuerVar = regexp.MustCompile(`^ALLOWANCE_ISSUER_(.+)_URL$`)

// issuers reads every set, non-empty ALLOWANCE_ISSUER_<NAME>_URL, whatever NAME is, so a mistyped name reaches the
// gateway's start-up check instead of leaving cards silently off. More than one is refused: the gateway offers one card
// issuer.
func issuers(local bool) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		key, value, _ := strings.Cut(kv, "=")
		m := issuerVar.FindStringSubmatch(key)
		if m == nil || value == "" {
			continue
		}
		u, err := baseURL(key, value, local)
		if err != nil {
			return nil, err
		}
		out[strings.ToLower(m[1])] = u
	}
	if len(out) > 1 {
		return nil, errors.New("config: only one issuer can be configured")
	}
	return out, nil
}

// Load reads ALLOWANCE_DATABASE_URL, ALLOWANCE_HTTP_HOST and ALLOWANCE_HTTP_PORT; empty or unset means the default.
// ALLOWANCE_JWT_KEY and ALLOWANCE_MASTER_KEY have no default and must hold at least 32 bytes.
// ALLOWANCE_CHAIN_RPC_URL (default the local Anvil) and ALLOWANCE_CHAIN_ID (default 31337) name the one chain,
// and ALLOWANCE_TOKEN_ADDRESS, which has no default, the one token the gateway pays on.
// ALLOWANCE_ENV is "local" or "production" (default). ALLOWANCE_SELLER_HTTP_HOSTS (default empty) is a comma list of
// seller host names that may use plain http, and Load refuses to start with it set unless ALLOWANCE_ENV is "local".
// ALLOWANCE_ISSUER_<NAME>_URL (default none, at most one set, such as ALLOWANCE_ISSUER_DRIZZLE_URL) is the base URL of
// the card issuer adapter NAME, and ALLOWANCE_ISSUER_CHECK_SECONDS (default 300) the pause between checks of the issuer
// connections. ALLOWANCE_PAYMENT_PROVIDERS (default none) is a comma list of
// name=url pairs, each URL checked as the issuer URL is. ALLOWANCE_TASK_MAX_STEPS (default 30, 1-1000),
// ALLOWANCE_TASK_MAX_SECONDS (default 300, 1-86400) and ALLOWANCE_TASK_MAX_COST (default 0.50, a decimal above zero)
// bound one task. ALLOWANCE_CONFIRM_SECONDS (default 900, 60-86400) is how long a purchase waits for its owner's
// confirmation. ALLOWANCE_RELAYER_KEY (default none) is the withdrawal relayer's
// key, 64 hex characters with or without 0x; unset, withdrawals use Anvil's unlocked account on chain 31337 and are off
// on any other chain. ALLOWANCE_REFUND_CHECK_SECONDS (default 3600) is the pause between reads of the
// shop's orders for refunds. ALLOWANCE_HOSTED (default false) makes the gateway the hosted demo, and
// ALLOWANCE_PUBLIC_URL (default none) is its public address, checked as the issuer URL is. When hosted, Load refuses
// to start with ALLOWANCE_MODEL_API_KEY set (only its presence is checked) or with no public URL.
// ALLOWANCE_SHOP_URL (default none) is the shop the agent page's run panel names for an owner's own MCP client, checked as
// the public URL is (ADR 0075).
// ALLOWANCE_TRUSTED_PROXIES (default none) is a comma list of CIDRs whose X-Forwarded-For is believed.
// ALLOWANCE_SIGNUP_PER_HOUR (default 5), ALLOWANCE_LOGIN_PER_HOUR (default 20), ALLOWANCE_AGENT_RPS (default 5) and
// ALLOWANCE_AGENT_BURST (default 20), each 1 to 1,000,000, are the rate limits (ADRs 0056 and 0063).
// ALLOWANCE_FAUCET_KEY (default none, parsed as the relayer key), ALLOWANCE_FAUCET_GRANT (default 2.00, 0.10-10.00) and
// ALLOWANCE_FAUCET_PER_DAY (default 50, 1-10000) set the testnet faucet pool, which is on only when hosted.
// ALLOWANCE_REAL_MONEY (default none) is a comma list of wallet and card, the payment methods allowed to spend real
// money (ADR 0087). A chain that is not in testChains needs wallet; wallet on a test chain, an unknown or repeated
// word, and any word when hosted are refused. The gateway's start-up check holds card to the offered issuer.
// ALLOWANCE_CUSTODY_CDP_KEY_ID, ALLOWANCE_CUSTODY_CDP_KEY_SECRET and ALLOWANCE_CUSTODY_CDP_WALLET_SECRET (default none,
// all three or none) turn on Coinbase CDP provider custody, and ALLOWANCE_CUSTODY_CDP_URL (default CDP's API, checked as
// the issuer URL is) moves it; any of the four is refused when hosted (ADR 0102).
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL: env("ALLOWANCE_DATABASE_URL", "postgres://allowance:allowance@localhost:5433/allowance?sslmode=disable"),
		HTTPHost:    env("ALLOWANCE_HTTP_HOST", "127.0.0.1"),
	}
	// The parser's own error can repeat the URL, password included, so it is dropped.
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return Config{}, errors.New("config: ALLOWANCE_DATABASE_URL is not a valid PostgreSQL URL")
	}
	port, err := strconv.Atoi(env("ALLOWANCE_HTTP_PORT", "8081"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, fmt.Errorf("config: ALLOWANCE_HTTP_PORT must be 1-65535, got %q", os.Getenv("ALLOWANCE_HTTP_PORT"))
	}
	cfg.HTTPPort = port
	key := os.Getenv("ALLOWANCE_JWT_KEY")
	if len(key) < minJWTKeyLen {
		return Config{}, fmt.Errorf("config: ALLOWANCE_JWT_KEY is required and must be at least %d bytes", minJWTKeyLen)
	}
	cfg.JWTKey = []byte(key)
	master := os.Getenv("ALLOWANCE_MASTER_KEY")
	if len(master) < minMasterKeyLen {
		return Config{}, fmt.Errorf("config: ALLOWANCE_MASTER_KEY is required and must be at least %d bytes", minMasterKeyLen)
	}
	cfg.MasterKey = []byte(master)
	cfg.ChainRPCURL = env("ALLOWANCE_CHAIN_RPC_URL", "http://localhost:8546")
	// The parser's error repeats the URL, which may hold a provider key.
	if u, err := url.Parse(cfg.ChainRPCURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return Config{}, errors.New("config: ALLOWANCE_CHAIN_RPC_URL must be an http or https URL")
	}
	if cfg.ChainID, err = strconv.ParseInt(env("ALLOWANCE_CHAIN_ID", "31337"), 10, 64); err != nil || cfg.ChainID < 1 {
		return Config{}, fmt.Errorf("config: ALLOWANCE_CHAIN_ID must be a positive number, got %q", os.Getenv("ALLOWANCE_CHAIN_ID"))
	}
	token := os.Getenv("ALLOWANCE_TOKEN_ADDRESS")
	if !common.IsHexAddress(token) || common.HexToAddress(token) == (common.Address{}) {
		return Config{}, errors.New("config: ALLOWANCE_TOKEN_ADDRESS is required and must be a hex address")
	}
	cfg.TokenAddress = common.HexToAddress(token)
	if cfg.SellerHTTPHosts, err = hostList("ALLOWANCE_SELLER_HTTP_HOSTS"); err != nil {
		return Config{}, err
	}
	if cfg.SellerPrivateHosts, err = hostList("ALLOWANCE_SELLER_PRIVATE_HOSTS"); err != nil {
		return Config{}, err
	}
	if cfg.Env = env("ALLOWANCE_ENV", "production"); cfg.Env != "local" && cfg.Env != "production" {
		return Config{}, errors.New("config: ALLOWANCE_ENV must be local or production")
	}
	if len(cfg.SellerHTTPHosts) > 0 && cfg.Env != "local" {
		return Config{}, errors.New("config: ALLOWANCE_SELLER_HTTP_HOSTS is honoured only when ALLOWANCE_ENV is local")
	}
	if cfg.Hosted, err = ParseHosted(os.Getenv("ALLOWANCE_HOSTED")); err != nil {
		return Config{}, err
	}
	if cfg.RealMoney, err = realMoney(os.Getenv("ALLOWANCE_REAL_MONEY")); err != nil {
		return Config{}, err
	}
	switch {
	case cfg.Hosted && len(cfg.RealMoney) > 0:
		return Config{}, errors.New("config: ALLOWANCE_REAL_MONEY must not be set when ALLOWANCE_HOSTED is true; a hosted gateway is a testnet demo")
	case cfg.Hosted && !testChains[cfg.ChainID]:
		return Config{}, fmt.Errorf("config: chain %d is not a test chain; a hosted gateway runs only on a test chain (31337, 84532)", cfg.ChainID)
	case !testChains[cfg.ChainID] && !cfg.RealMoney["wallet"]:
		return Config{}, fmt.Errorf("config: chain %d is not a known test chain (31337, 84532); if it holds real money, set ALLOWANCE_REAL_MONEY=wallet", cfg.ChainID)
	case testChains[cfg.ChainID] && cfg.RealMoney["wallet"]:
		return Config{}, fmt.Errorf("config: chain %d is a test chain; remove wallet from ALLOWANCE_REAL_MONEY", cfg.ChainID)
	}
	if cfg.PublicURL, err = baseURL("ALLOWANCE_PUBLIC_URL", os.Getenv("ALLOWANCE_PUBLIC_URL"), cfg.Env == "local"); err != nil {
		return Config{}, err
	}
	if cfg.ShopURL, err = baseURL("ALLOWANCE_SHOP_URL", os.Getenv("ALLOWANCE_SHOP_URL"), cfg.Env == "local"); err != nil {
		return Config{}, err
	}
	// The model key's value is never read into a variable, only tested for presence.
	if cfg.Hosted && os.Getenv("ALLOWANCE_MODEL_API_KEY") != "" {
		return Config{}, errors.New("config: ALLOWANCE_MODEL_API_KEY must not be set when ALLOWANCE_HOSTED is true; a hosted gateway runs no model")
	}
	if cfg.Hosted && cfg.PublicURL == "" {
		return Config{}, errors.New("config: ALLOWANCE_PUBLIC_URL is required when ALLOWANCE_HOSTED is true")
	}
	// Presence only, before any secret is parsed (ADR 0102).
	for _, name := range cdpVars {
		if cfg.Hosted && os.Getenv(name) != "" {
			return Config{}, fmt.Errorf("config: %s must not be set when ALLOWANCE_HOSTED is true; a hosted gateway offers no custody provider", name)
		}
	}
	if cfg.CustodyCDP, err = custodyCDP(cfg.Env == "local"); err != nil {
		return Config{}, err
	}
	if cfg.Issuers, err = issuers(cfg.Env == "local"); err != nil {
		return Config{}, err
	}
	if cfg.PaymentProviders, err = paymentProviders(os.Getenv("ALLOWANCE_PAYMENT_PROVIDERS"), cfg.Env == "local"); err != nil {
		return Config{}, err
	}
	secs, err := strconv.Atoi(env("ALLOWANCE_ISSUER_CHECK_SECONDS", "300"))
	if err != nil || secs < 1 || secs > maxCheckSeconds {
		return Config{}, fmt.Errorf("config: ALLOWANCE_ISSUER_CHECK_SECONDS must be 1-%d", maxCheckSeconds)
	}
	cfg.IssuerCheckInterval = time.Duration(secs) * time.Second
	steps, err := strconv.Atoi(env("ALLOWANCE_TASK_MAX_STEPS", "30"))
	if err != nil || steps < 1 || steps > maxTaskSteps {
		return Config{}, fmt.Errorf("config: ALLOWANCE_TASK_MAX_STEPS must be 1-%d", maxTaskSteps)
	}
	cfg.TaskMaxSteps = int32(steps) //nolint:gosec // checked to be 1 to 1000
	taskSecs, err := strconv.Atoi(env("ALLOWANCE_TASK_MAX_SECONDS", "300"))
	if err != nil || taskSecs < 1 || taskSecs > maxTaskSeconds {
		return Config{}, fmt.Errorf("config: ALLOWANCE_TASK_MAX_SECONDS must be 1-%d", maxTaskSeconds)
	}
	cfg.TaskMaxDuration = time.Duration(taskSecs) * time.Second
	if cfg.TaskMaxCostMicro, err = money.Parse(env("ALLOWANCE_TASK_MAX_COST", "0.50")); err != nil || cfg.TaskMaxCostMicro <= 0 {
		return Config{}, errors.New("config: ALLOWANCE_TASK_MAX_COST must be a decimal amount above zero, such as 0.50")
	}
	confirmSecs, err := strconv.Atoi(env("ALLOWANCE_CONFIRM_SECONDS", "900"))
	if err != nil || confirmSecs < minConfirmSeconds || confirmSecs > maxConfirmSeconds {
		return Config{}, fmt.Errorf("config: ALLOWANCE_CONFIRM_SECONDS must be %d-%d", minConfirmSeconds, maxConfirmSeconds)
	}
	cfg.ConfirmWait = time.Duration(confirmSecs) * time.Second
	if cfg.RelayerKey, err = hexKey("ALLOWANCE_RELAYER_KEY", os.Getenv("ALLOWANCE_RELAYER_KEY")); err != nil {
		return Config{}, err
	}
	if cfg.FaucetKey, err = hexKey("ALLOWANCE_FAUCET_KEY", os.Getenv("ALLOWANCE_FAUCET_KEY")); err != nil {
		return Config{}, err
	}
	cfg.FaucetGrantMicro, err = money.Parse(env("ALLOWANCE_FAUCET_GRANT", "2.00"))
	if err != nil || cfg.FaucetGrantMicro < minFaucetGrant || cfg.FaucetGrantMicro > maxFaucetGrant {
		return Config{}, errors.New("config: ALLOWANCE_FAUCET_GRANT must be a decimal amount from 0.10 to 10.00")
	}
	perDay, err := strconv.Atoi(env("ALLOWANCE_FAUCET_PER_DAY", "50"))
	if err != nil || perDay < 1 || perDay > maxFaucetPerDay {
		return Config{}, fmt.Errorf("config: ALLOWANCE_FAUCET_PER_DAY must be 1-%d", maxFaucetPerDay)
	}
	cfg.FaucetPerDay = int32(perDay) //nolint:gosec // checked to be 1 to 10000
	secs, err = strconv.Atoi(env("ALLOWANCE_REFUND_CHECK_SECONDS", "3600"))
	if err != nil || secs < 1 || secs > maxCheckSeconds {
		return Config{}, fmt.Errorf("config: ALLOWANCE_REFUND_CHECK_SECONDS must be 1-%d", maxCheckSeconds)
	}
	cfg.RefundCheckInterval = time.Duration(secs) * time.Second
	if cfg.TrustedProxies, err = trustedProxies(os.Getenv("ALLOWANCE_TRUSTED_PROXIES")); err != nil {
		return Config{}, err
	}
	if cfg.SignupPerHour, err = rateValue("ALLOWANCE_SIGNUP_PER_HOUR", "5"); err != nil {
		return Config{}, err
	}
	if cfg.LoginPerHour, err = rateValue("ALLOWANCE_LOGIN_PER_HOUR", "20"); err != nil {
		return Config{}, err
	}
	if cfg.AgentRPS, err = rateValue("ALLOWANCE_AGENT_RPS", "5"); err != nil {
		return Config{}, err
	}
	if cfg.AgentBurst, err = rateValue("ALLOWANCE_AGENT_BURST", "20"); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// baseURL checks the base URL in the variable name: an https URL (http too in a local environment) with a host and no
// credentials, query or fragment. The value is never echoed, because a mistaken one may hold a password.
func baseURL(name, raw string, local bool) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	httpOK := u != nil && (u.Scheme == "https" || (local && u.Scheme == "http"))
	if err != nil || !httpOK || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("config: %s must be an https URL (http only when ALLOWANCE_ENV is local) with no credentials, query or fragment", name)
	}
	return strings.TrimRight(raw, "/"), nil
}

// hostList parses the comma list of seller host names in the variable name: names only, no port, scheme or IP address.
func hostList(name string) ([]string, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return nil, nil
	}
	var hosts []string
	for _, h := range strings.Split(raw, ",") {
		host, err := agents.NormalizeHost(h)
		if err != nil {
			return nil, fmt.Errorf("config: %s must be a comma list of host names", name)
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

// paymentProviders parses ALLOWANCE_PAYMENT_PROVIDERS: name=url pairs, a name being a shop's provider name. Unset means
// none, so no card is sent anywhere.
func paymentProviders(raw string, local bool) (map[string]string, error) {
	const name = "ALLOWANCE_PAYMENT_PROVIDERS"
	out := map[string]string{}
	if raw == "" {
		return out, nil
	}
	for item := range strings.SplitSeq(raw, ",") {
		provider, rawURL, _ := strings.Cut(item, "=")
		if !providerName.MatchString(provider) {
			return nil, fmt.Errorf("config: %s must be a comma list of name=url, each name 1 to 32 of a-z, 0-9 and -", name)
		}
		if _, dup := out[provider]; dup {
			return nil, fmt.Errorf("config: %s names the provider %s twice", name, provider)
		}
		u, err := baseURL(name, rawURL, local)
		if err != nil {
			return nil, err
		}
		if u == "" {
			return nil, fmt.Errorf("config: %s gives the provider %s no URL", name, provider)
		}
		out[provider] = u
	}
	return out, nil
}

// realMoney parses ALLOWANCE_REAL_MONEY: a comma list of wallet and card, spaces trimmed. Unset means none.
func realMoney(raw string) (map[string]bool, error) {
	const name = "ALLOWANCE_REAL_MONEY"
	out := map[string]bool{}
	if raw == "" {
		return out, nil
	}
	for item := range strings.SplitSeq(raw, ",") {
		method := strings.TrimSpace(item)
		if method != "wallet" && method != "card" {
			return nil, fmt.Errorf("config: %s must be a comma list of wallet and card", name)
		}
		if out[method] {
			return nil, fmt.Errorf("config: %s names %s twice", name, method)
		}
		out[method] = true
	}
	return out, nil
}

// RealMoneyMethods returns the names in RealMoney, sorted.
func (c Config) RealMoneyMethods() []string {
	return slices.Sorted(maps.Keys(c.RealMoney))
}

// hexKey parses the secp256k1 key in the variable name. The error is fixed: the parser's own names the bad character.
func hexKey(name, raw string) (*ecdsa.PrivateKey, error) {
	if raw == "" {
		return nil, nil
	}
	bad := fmt.Errorf("config: %s must be 32 bytes of hex", name)
	raw = strings.TrimPrefix(raw, "0x")
	if len(raw) != 64 {
		return nil, bad
	}
	key, err := crypto.HexToECDSA(raw)
	if err != nil {
		return nil, bad
	}
	return key, nil
}

// trustedProxies parses ALLOWANCE_TRUSTED_PROXIES. Every entry must be a CIDR; a bare address or an empty entry is
// refused rather than guessed at, since a guess could trust a peer the operator did not name.
func trustedProxies(raw string) ([]netip.Prefix, error) {
	if raw == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for item := range strings.SplitSeq(raw, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, errors.New("config: ALLOWANCE_TRUSTED_PROXIES must be a comma list of CIDRs, such as 10.0.0.0/8")
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func rateValue(name, def string) (int, error) {
	n, err := strconv.Atoi(env(name, def))
	if err != nil || n < 1 || n > maxRate {
		return 0, fmt.Errorf("config: %s must be 1-%d", name, maxRate)
	}
	return n, nil
}

// ParseHosted parses ALLOWANCE_HOSTED: empty means false. The gateway and the runner share it so they never disagree.
func ParseHosted(raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	hosted, err := strconv.ParseBool(raw)
	if err != nil {
		return false, errHosted
	}
	return hosted, nil
}

var errHosted = errors.New("config: ALLOWANCE_HOSTED must be true or false")

// String redacts the database URL so formatting a Config never leaks the password.
func (c Config) String() string {
	return fmt.Sprintf("config.Config{database_url=<redacted> jwt_key=<redacted> master_key=<redacted> relayer_key=<redacted> faucet_key=<redacted> http_port=%d chain_rpc_url=<redacted> chain_id=%d real_money=%s token_address=%s custody_cdp=%s}", c.HTTPPort, c.ChainID, strings.Join(c.RealMoneyMethods(), ","), c.TokenAddress, c.custodyCDPState())
}

// GoString makes %#v redact too.
func (c Config) GoString() string { return c.String() }

// LogValue makes slog redact the URL instead of encoding the struct.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(slog.String("database_url", "<redacted>"), slog.String("jwt_key", "<redacted>"), slog.String("master_key", "<redacted>"), slog.String("relayer_key", "<redacted>"), slog.String("faucet_key", "<redacted>"), slog.Int("http_port", c.HTTPPort),
		slog.String("chain_rpc_url", "<redacted>"), slog.Int64("chain_id", c.ChainID), slog.String("real_money", strings.Join(c.RealMoneyMethods(), ",")), slog.String("token_address", c.TokenAddress.Hex()),
		slog.String("custody_cdp", c.custodyCDPState()))
}

func (c Config) custodyCDPState() string {
	if c.CustodyCDP == nil {
		return "off"
	}
	return "on"
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
