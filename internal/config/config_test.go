package config_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/Dentsun/allowance/internal/config"
)

const password = "s3cr3t-pw"

// A fake key of the minimum length.
const jwtKey = "unit-test-jwt-key-0123456789abcdef"

// A fake master key of the minimum length.
const masterKey = "unit-test-master-key-0123456789abc"

// The local MockUSDC address, which is public. It is a constant, not a literal on a variable whose name holds "token".
const mockUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"

func setEnv(t *testing.T, databaseURL, httpPort string) {
	t.Helper()
	t.Setenv("ALLOWANCE_TOKEN_ADDRESS", mockUSDC)
	t.Setenv("ALLOWANCE_CHAIN_RPC_URL", "")
	t.Setenv("ALLOWANCE_CHAIN_ID", "")
	t.Setenv("ALLOWANCE_SELLER_HTTP_HOSTS", "")
	t.Setenv("ALLOWANCE_SELLER_PRIVATE_HOSTS", "")
	t.Setenv("ALLOWANCE_ENV", "")
	// Every issuer URL in the shell, not only Drizzle's, so a stray one cannot break each test.
	for _, kv := range os.Environ() {
		if key, _, _ := strings.Cut(kv, "="); strings.HasPrefix(key, "ALLOWANCE_ISSUER_") && strings.HasSuffix(key, "_URL") {
			t.Setenv(key, "")
		}
	}
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "")
	t.Setenv("ALLOWANCE_ISSUER_CHECK_SECONDS", "")
	t.Setenv("ALLOWANCE_REFUND_CHECK_SECONDS", "")
	t.Setenv("ALLOWANCE_PAYMENT_PROVIDERS", "")
	t.Setenv("ALLOWANCE_TASK_MAX_STEPS", "")
	t.Setenv("ALLOWANCE_TASK_MAX_SECONDS", "")
	t.Setenv("ALLOWANCE_TASK_MAX_COST", "")
	t.Setenv("ALLOWANCE_CONFIRM_SECONDS", "")
	t.Setenv("ALLOWANCE_RELAYER_KEY", "")
	t.Setenv("ALLOWANCE_HOSTED", "")
	t.Setenv("ALLOWANCE_REAL_MONEY", "")
	t.Setenv("ALLOWANCE_PUBLIC_URL", "")
	t.Setenv("ALLOWANCE_SHOP_URL", "")
	t.Setenv("ALLOWANCE_MODEL_API_KEY", "")
	t.Setenv("ALLOWANCE_TRUSTED_PROXIES", "")
	t.Setenv("ALLOWANCE_SIGNUP_PER_HOUR", "")
	t.Setenv("ALLOWANCE_LOGIN_PER_HOUR", "")
	t.Setenv("ALLOWANCE_AGENT_RPS", "")
	t.Setenv("ALLOWANCE_AGENT_BURST", "")
	t.Setenv("ALLOWANCE_FAUCET_KEY", "")
	t.Setenv("ALLOWANCE_FAUCET_GRANT", "")
	t.Setenv("ALLOWANCE_FAUCET_PER_DAY", "")
	for _, name := range cdpVars {
		t.Setenv(name, "")
	}
	t.Setenv("ALLOWANCE_DATABASE_URL", databaseURL)
	t.Setenv("ALLOWANCE_HTTP_PORT", httpPort)
	t.Setenv("ALLOWANCE_JWT_KEY", jwtKey)
	t.Setenv("ALLOWANCE_MASTER_KEY", masterKey)
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := "postgres://allowance:allowance@localhost:5433/allowance?sslmode=disable"; cfg.DatabaseURL != want { //nolint:gosec // the local Compose credentials, not a secret
		t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, want)
	}
	if cfg.HTTPPort != 8081 {
		t.Errorf("HTTPPort = %d, want 8081", cfg.HTTPPort)
	}
	if cfg.HTTPHost != "127.0.0.1" {
		t.Errorf("HTTPHost = %q, want 127.0.0.1", cfg.HTTPHost)
	}
}

func TestLoadOverrides(t *testing.T) {
	url := "postgres://u:" + password + "@db.example:6543/other?sslmode=disable"
	setEnv(t, url, "9090")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL != url {
		t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, url)
	}
	if cfg.HTTPPort != 9090 {
		t.Errorf("HTTPPort = %d, want 9090", cfg.HTTPPort)
	}
}

func TestLoadHTTPHostOverride(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_HTTP_HOST", "0.0.0.0")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPHost != "0.0.0.0" {
		t.Errorf("HTTPHost = %q, want 0.0.0.0", cfg.HTTPHost)
	}
}

func TestLoadRejectsBadHTTPPort(t *testing.T) {
	for _, port := range []string{"abc", "0", "70000", "-1"} {
		t.Run(port, func(t *testing.T) {
			setEnv(t, "", port)
			if _, err := config.Load(); err == nil {
				t.Fatalf("Load accepted port %q", port)
			}
		})
	}
}

func TestLoadRejectsBadDatabaseURL(t *testing.T) {
	setEnv(t, "postgres://allowance:"+password+"@local host:5433/db", "")
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted an unparseable database URL")
	}
	if strings.Contains(err.Error(), password) {
		t.Errorf("error leaks the password: %v", err)
	}
}

func TestConfigNeverPrintsDatabasePassword(t *testing.T) {
	setEnv(t, "postgres://allowance:"+password+"@localhost:5433/allowance?sslmode=disable", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()

	for name, out := range outputs {
		if strings.Contains(out, password) {
			t.Errorf("%s leaks the password: %s", name, out)
		}
	}
}

func TestLoadReadsJWTKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.JWTKey) != jwtKey {
		t.Errorf("JWTKey = %q, want %q", cfg.JWTKey, jwtKey)
	}
}

func TestLoadRequiresJWTKey(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_JWT_KEY", "")
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted a missing ALLOWANCE_JWT_KEY")
	}
	if !strings.Contains(err.Error(), "ALLOWANCE_JWT_KEY") {
		t.Errorf("error does not name the variable: %v", err)
	}
}

func TestLoadRejectsShortJWTKey(t *testing.T) {
	short := "short-key-value-31-bytes-abcdefg"[:31]
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_JWT_KEY", short)
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted a 31-byte key")
	}
	if !strings.Contains(err.Error(), "ALLOWANCE_JWT_KEY") || strings.Contains(err.Error(), short) {
		t.Errorf("error must name the variable and not hold its value: %v", err)
	}
}

func TestConfigNeverPrintsJWTKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()
	for name, out := range outputs {
		if strings.Contains(out, jwtKey) {
			t.Errorf("%s leaks the JWT key: %s", name, out)
		}
	}
}

func TestLoadReadsMasterKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.MasterKey) != masterKey {
		t.Errorf("MasterKey = %q, want %q", cfg.MasterKey, masterKey)
	}
}

func TestLoadRejectsMissingOrShortMasterKey(t *testing.T) {
	for name, value := range map[string]string{"missing": "", "31 bytes": masterKey[:31]} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, "", "")
			t.Setenv("ALLOWANCE_MASTER_KEY", value)
			_, err := config.Load()
			if err == nil {
				t.Fatal("Load accepted it")
			}
			if !strings.Contains(err.Error(), "ALLOWANCE_MASTER_KEY") || (value != "" && strings.Contains(err.Error(), value)) {
				t.Errorf("error must name the variable and not hold its value: %v", err)
			}
		})
	}
}

func TestConfigNeverPrintsMasterKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()
	for name, out := range outputs {
		if strings.Contains(out, masterKey) {
			t.Errorf("%s leaks the master key: %s", name, out)
		}
	}
}

func TestLoadChainDefaultsAndOverrides(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChainRPCURL != "http://localhost:8546" || cfg.ChainID != 31337 || cfg.TokenAddress.Hex() != mockUSDC {
		t.Errorf("chain = %q, %d, %s", cfg.ChainRPCURL, cfg.ChainID, cfg.TokenAddress)
	}
	t.Setenv("ALLOWANCE_CHAIN_RPC_URL", "http://anvil:8545")
	t.Setenv("ALLOWANCE_CHAIN_ID", "84532")
	t.Setenv("ALLOWANCE_TOKEN_ADDRESS", strings.ToLower(mockUSDC))
	cfg, err = config.Load()
	if err != nil || cfg.ChainRPCURL != "http://anvil:8545" || cfg.ChainID != 84532 || cfg.TokenAddress.Hex() != mockUSDC {
		t.Fatalf("overrides: %+v, %v", cfg, err)
	}
}

func TestLoadRejectsBadChainSettings(t *testing.T) {
	for name, kv := range map[string][2]string{
		"no token address":  {"ALLOWANCE_TOKEN_ADDRESS", ""},
		"bad token address": {"ALLOWANCE_TOKEN_ADDRESS", "0x123"},
		"zero token":        {"ALLOWANCE_TOKEN_ADDRESS", "0x0000000000000000000000000000000000000000"},
		"bad chain ID":      {"ALLOWANCE_CHAIN_ID", "abc"},
		"zero chain ID":     {"ALLOWANCE_CHAIN_ID", "0"},
		"bad RPC URL":       {"ALLOWANCE_CHAIN_RPC_URL", "not a url"},
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, "", "")
			t.Setenv(kv[0], kv[1])
			if _, err := config.Load(); err == nil {
				t.Fatalf("Load accepted %s=%q", kv[0], kv[1])
			}
		})
	}
}

func TestLoad_B23_RealMoney(t *testing.T) {
	for name, tc := range map[string]struct {
		chain, money string
		hosted       bool
		wantErr      string
		wantOn       []string
	}{
		"local chain, unset":                       {chain: "31337"},
		"base sepolia, unset":                      {chain: "84532"},
		"mainnet, unset":                           {chain: "8453", wantErr: "config: chain 8453 is not a known test chain"},
		"mainnet, wallet":                          {chain: "8453", money: "wallet", wantOn: []string{"wallet"}},
		"mainnet, card only":                       {chain: "8453", money: "card", wantErr: "config: chain 8453 is not a known test chain"},
		"mainnet, spaces trimmed":                  {chain: "8453", money: "wallet, card", wantOn: []string{"wallet", "card"}},
		"base sepolia, wallet":                     {chain: "84532", money: "wallet", wantErr: "chain 84532 is a test chain"},
		"local chain, wallet":                      {chain: "31337", money: "wallet", wantErr: "chain 31337 is a test chain"},
		"test chain, card is for the issuer check": {chain: "31337", money: "card", wantOn: []string{"card"}},
		"repeated word":                            {chain: "8453", money: "wallet,wallet", wantErr: "names wallet twice"},
		"unknown word":                             {chain: "8453", money: "bank", wantErr: "ALLOWANCE_REAL_MONEY must be"},
		"empty entry":                              {chain: "8453", money: "wallet,", wantErr: "ALLOWANCE_REAL_MONEY must be"},
		"hosted, wallet on mainnet":                {chain: "8453", money: "wallet", hosted: true, wantErr: "hosted"},
		"hosted, card":                             {chain: "84532", money: "card", hosted: true, wantErr: "hosted"},
		"hosted, test money":                       {chain: "84532", hosted: true},
		"hosted, mainnet, unset":                   {chain: "8453", hosted: true, wantErr: "a hosted gateway runs only on a test chain"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.hosted {
				setHosted(t, "https://demo.example")
			} else {
				setEnv(t, "", "")
			}
			t.Setenv("ALLOWANCE_CHAIN_ID", tc.chain)
			t.Setenv("ALLOWANCE_REAL_MONEY", tc.money)
			cfg, err := config.Load()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load = %v, want an error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.RealMoney) != len(tc.wantOn) {
				t.Errorf("RealMoney = %v, want %v", cfg.RealMoney, tc.wantOn)
			}
			for _, m := range tc.wantOn {
				if !cfg.RealMoney[m] {
					t.Errorf("RealMoney[%q] is not set: %v", m, cfg.RealMoney)
				}
			}
		})
	}
}

func TestLoad_B23_RefusalTextIsExact(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_CHAIN_ID", "8453")
	_, err := config.Load()
	if want := "config: chain 8453 is not a known test chain (31337, 84532); if it holds real money, set ALLOWANCE_REAL_MONEY=wallet"; err == nil || err.Error() != want {
		t.Fatalf("Load = %v, want %q", err, want)
	}
}

func TestConfigPrintsRealMoney_B23(t *testing.T) {
	const provider = "rpc-provider-key-123"
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_CHAIN_RPC_URL", "https://rpc.example/v2/"+provider)
	t.Setenv("ALLOWANCE_CHAIN_ID", "8453")
	t.Setenv("ALLOWANCE_REAL_MONEY", "wallet, card")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("loaded", "config", cfg)
	if out := cfg.String(); !strings.Contains(out, "real_money=card,wallet") {
		t.Errorf("String() = %s, want real_money=card,wallet", out)
	}
	if !strings.Contains(buf.String(), "real_money=card,wallet") {
		t.Errorf("slog output = %s, want real_money=card,wallet", buf.String())
	}
	for _, out := range []string{cfg.String(), buf.String()} {
		if strings.Contains(out, provider) || strings.Contains(out, jwtKey) || strings.Contains(out, masterKey) {
			t.Errorf("output leaks a secret: %s", out)
		}
	}
	setEnv(t, "", "")
	if cfg, err = config.Load(); err != nil || !strings.Contains(cfg.String(), "real_money= ") {
		t.Errorf("a test-money config String() = %s, want an empty real_money (%v)", cfg, err)
	}
}

func TestConfigNeverPrintsChainRPCURL(t *testing.T) {
	const provider = "rpc-provider-key-123"
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_CHAIN_RPC_URL", "https://rpc.example/v2/"+provider)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	if out := cfg.String(); !strings.Contains(out, "chain_rpc_url=<redacted>") || !strings.Contains(out, "chain_id=31337") || !strings.Contains(out, mockUSDC) {
		t.Errorf("String() = %s, want the redacted URL, chain ID and token", out)
	}
	for _, out := range []string{fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", &cfg), fmt.Sprintf("%#v", cfg), buf.String()} {
		if strings.Contains(out, provider) {
			t.Errorf("output leaks the RPC URL key: %s", out)
		}
	}
	t.Setenv("ALLOWANCE_CHAIN_RPC_URL", "ftp://rpc.example/"+provider)
	if _, err := config.Load(); err == nil || strings.Contains(err.Error(), provider) {
		t.Errorf("a bad URL must be refused without echoing it: %v", err)
	}
}

func TestLoadSellerHTTPHosts(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || len(cfg.SellerHTTPHosts) != 0 {
		t.Fatalf("default: %v, %v; want no hosts", cfg.SellerHTTPHosts, err)
	}
	t.Setenv("ALLOWANCE_ENV", "local")
	t.Setenv("ALLOWANCE_SELLER_HTTP_HOSTS", " seller , Shop.Example ")
	cfg, err = config.Load()
	if err != nil || fmt.Sprint(cfg.SellerHTTPHosts) != "[seller shop.example]" {
		t.Fatalf("list: %v, %v; want [seller shop.example]", cfg.SellerHTTPHosts, err)
	}
}

func TestLoadRejectsBadSellerHTTPHosts(t *testing.T) {
	for _, bad := range []string{"seller:8080", "10.0.0.1", "a b", "seller,,shop", "http://seller", ","} {
		setEnv(t, "", "")
		t.Setenv("ALLOWANCE_ENV", "local")
		t.Setenv("ALLOWANCE_SELLER_HTTP_HOSTS", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_SELLER_HTTP_HOSTS=%q was accepted", bad)
		}
	}
}

// ADR 0098: the trusted private seller hosts take the plain-http list's host-name rules and are honoured in production.
func TestConfig_SellerPrivateHosts(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || len(cfg.SellerPrivateHosts) != 0 {
		t.Fatalf("default: %v, %v; want no hosts", cfg.SellerPrivateHosts, err)
	}
	t.Setenv("ALLOWANCE_SELLER_PRIVATE_HOSTS", " shop.internal , Seller.Corp ")
	cfg, err = config.Load()
	if err != nil || cfg.Env != "production" || fmt.Sprint(cfg.SellerPrivateHosts) != "[shop.internal seller.corp]" {
		t.Fatalf("production list: env %q, hosts %v, err %v; want [shop.internal seller.corp]", cfg.Env, cfg.SellerPrivateHosts, err)
	}
	for _, bad := range []string{"seller:8443", "10.0.0.1", "a b", "seller,,shop", "https://seller", ","} {
		t.Setenv("ALLOWANCE_SELLER_PRIVATE_HOSTS", bad)
		if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "ALLOWANCE_SELLER_PRIVATE_HOSTS") {
			t.Errorf("ALLOWANCE_SELLER_PRIVATE_HOSTS=%q: err %v, want a refusal that names the variable", bad, err)
		}
	}
}

// ADR 0032: plain-http seller hosts are honoured only in a local environment, and the default is not local.
func TestDescriptor_HTTPOnlyInLocal(t *testing.T) {
	for _, env := range []string{"", "production"} {
		setEnv(t, "", "")
		t.Setenv("ALLOWANCE_ENV", env)
		t.Setenv("ALLOWANCE_SELLER_HTTP_HOSTS", "seller")
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_ENV=%q with http seller hosts was accepted", env)
		}
	}
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_ENV", "local")
	t.Setenv("ALLOWANCE_SELLER_HTTP_HOSTS", "seller")
	cfg, err := config.Load()
	if err != nil || cfg.Env != "local" || fmt.Sprint(cfg.SellerHTTPHosts) != "[seller]" {
		t.Fatalf("local: env %q, hosts %v, err %v; want local and [seller]", cfg.Env, cfg.SellerHTTPHosts, err)
	}
	setEnv(t, "", "")
	cfg, err = config.Load()
	if err != nil || cfg.Env != "production" {
		t.Fatalf("default: env %q, err %v; want production and no error", cfg.Env, err)
	}
}

func TestLoadRejectsUnknownEnv(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_ENV", "dev")
	if _, err := config.Load(); err == nil {
		t.Error("ALLOWANCE_ENV=dev was accepted")
	}
}

func TestLoadIssuerCheckSeconds(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.IssuerCheckInterval != 300*time.Second {
		t.Fatalf("default: %v, %v; want 5 minutes", cfg.IssuerCheckInterval, err)
	}
	t.Setenv("ALLOWANCE_ISSUER_CHECK_SECONDS", "30")
	cfg, err = config.Load()
	if err != nil || cfg.IssuerCheckInterval != 30*time.Second {
		t.Fatalf("override: %v, %v; want 30s", cfg.IssuerCheckInterval, err)
	}
	for _, bad := range []string{"0", "-5", "abc", "1.5", "86401"} {
		t.Setenv("ALLOWANCE_ISSUER_CHECK_SECONDS", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_ISSUER_CHECK_SECONDS=%q was accepted", bad)
		}
	}
}

// ADR 0040: the task limits, which are both the defaults and the most an owner may set.
func TestLoadTaskLimits(t *testing.T) {
	tests := []struct {
		name, env, value string
		bad              []string
		got              func(config.Config) any
		def, want        any
	}{
		{"steps", "ALLOWANCE_TASK_MAX_STEPS", "5", []string{"0", "-1", "abc", "1001"},
			func(c config.Config) any { return c.TaskMaxSteps }, int32(30), int32(5)},
		{"seconds", "ALLOWANCE_TASK_MAX_SECONDS", "60", []string{"0", "-1", "1.5", "86401"},
			func(c config.Config) any { return c.TaskMaxDuration }, 300 * time.Second, 60 * time.Second},
		{"cost", "ALLOWANCE_TASK_MAX_COST", "2.25", []string{"0", "0.00", "-1", "1e3", "abc"},
			func(c config.Config) any { return c.TaskMaxCostMicro }, int64(500_000), int64(2_250_000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, "", "")
			cfg, err := config.Load()
			if err != nil || tt.got(cfg) != tt.def {
				t.Fatalf("default: %v, %v; want %v", tt.got(cfg), err, tt.def)
			}
			t.Setenv(tt.env, tt.value)
			if cfg, err = config.Load(); err != nil || tt.got(cfg) != tt.want {
				t.Fatalf("override: %v, %v; want %v", tt.got(cfg), err, tt.want)
			}
			for _, bad := range tt.bad {
				t.Setenv(tt.env, bad)
				if _, err := config.Load(); err == nil {
					t.Errorf("%s=%q was accepted", tt.env, bad)
				}
			}
		})
	}
}

// ADR 0090: how long a purchase waits for its owner's confirmation.
func TestLoadConfirmSeconds(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.ConfirmWait != 15*time.Minute {
		t.Fatalf("default: %v, %v; want 15 minutes", cfg.ConfirmWait, err)
	}
	for value, want := range map[string]time.Duration{"60": time.Minute, "86400": 24 * time.Hour} {
		t.Setenv("ALLOWANCE_CONFIRM_SECONDS", value)
		if cfg, err = config.Load(); err != nil || cfg.ConfirmWait != want {
			t.Fatalf("%s: %v, %v; want %v", value, cfg.ConfirmWait, err, want)
		}
	}
	for _, bad := range []string{"0", "59", "86401", "-5", "abc", "1.5"} {
		t.Setenv("ALLOWANCE_CONFIRM_SECONDS", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_CONFIRM_SECONDS=%q was accepted", bad)
		}
	}
}

func TestLoadRefundCheckSeconds(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.RefundCheckInterval != time.Hour {
		t.Fatalf("default: %v, %v; want an hour", cfg.RefundCheckInterval, err)
	}
	t.Setenv("ALLOWANCE_REFUND_CHECK_SECONDS", "2")
	cfg, err = config.Load()
	if err != nil || cfg.RefundCheckInterval != 2*time.Second {
		t.Fatalf("override: %v, %v; want 2s", cfg.RefundCheckInterval, err)
	}
	for _, bad := range []string{"0", "-5", "abc", "1.5", "86401"} {
		t.Setenv("ALLOWANCE_REFUND_CHECK_SECONDS", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_REFUND_CHECK_SECONDS=%q was accepted", bad)
		}
	}
}

func TestLoadIssuerDrizzleURL(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.Issuers["drizzle"] != "" {
		t.Fatalf("default: %q, %v; want none", cfg.Issuers["drizzle"], err)
	}
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "https://drizzle.example/api/")
	cfg, err = config.Load()
	if err != nil || cfg.Issuers["drizzle"] != "https://drizzle.example/api" {
		t.Fatalf("https: %q, %v; want the URL without its trailing slash", cfg.Issuers["drizzle"], err)
	}
	for _, bad := range []string{"drizzle.example", "ftp://drizzle.example", "https://", "https://u:p@drizzle.example", "https://drizzle.example/?a=b", "https://drizzle.example/#f", "http://drizzle.example"} {
		t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", bad)
		if _, err := config.Load(); err == nil {
			t.Errorf("ALLOWANCE_ISSUER_DRIZZLE_URL=%q was accepted in production", bad)
		}
	}
	t.Setenv("ALLOWANCE_ENV", "local")
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "http://localhost:8090")
	if cfg, err = config.Load(); err != nil || cfg.Issuers["drizzle"] != "http://localhost:8090" {
		t.Fatalf("local http: %q, %v", cfg.Issuers["drizzle"], err)
	}
}

// B22: issuers come from ALLOWANCE_ISSUER_<NAME>_URL; an empty value counts as unset, and one is the most that is offered.
func TestLoad_IssuersFromEnv(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || len(cfg.Issuers) != 0 {
		t.Fatalf("unset: %v, %v; want none", cfg.Issuers, err)
	}
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "https://issuer.example")
	cfg, err = config.Load()
	if want := (map[string]string{"drizzle": "https://issuer.example"}); err != nil || !maps.Equal(cfg.Issuers, want) {
		t.Fatalf("one issuer: %v, %v; want %v", cfg.Issuers, err, want)
	}
	t.Setenv("ALLOWANCE_ISSUER_OTHER_URL", "https://other.example")
	if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "only one issuer") {
		t.Errorf("two issuers: %v; want a refusal", err)
	}
	t.Setenv("ALLOWANCE_ISSUER_OTHER_URL", "")
	// The check interval is a different setting, not an issuer.
	t.Setenv("ALLOWANCE_ISSUER_CHECK_SECONDS", "60")
	if cfg, err = config.Load(); err != nil || len(cfg.Issuers) != 1 {
		t.Errorf("with the check interval set: %v, %v; want only drizzle", cfg.Issuers, err)
	}
	// A name the pattern once skipped is loaded, so offeredIssuer can refuse it instead of cards going silently off.
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "")
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_PROD_URL", "https://prod.example")
	cfg, err = config.Load()
	if want := (map[string]string{"drizzle_prod": "https://prod.example"}); err != nil || !maps.Equal(cfg.Issuers, want) {
		t.Errorf("odd name: %v, %v; want %v", cfg.Issuers, err, want)
	}
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_PROD_URL", "")
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "https://issuer.example/?a=b")
	if _, err := config.Load(); err == nil {
		t.Error("a URL with a query string was accepted")
	}
}

func TestLoadIssuerDrizzleURL_NeverEchoed(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "https://user:hunter2@drizzle.example")
	if _, err := config.Load(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a URL with credentials must be refused without echoing it: %v", err)
	}
}

// P5: a card goes only to the provider URL the operator named for the shop's provider name.
func TestLoad_PaymentProviders(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || len(cfg.PaymentProviders) != 0 {
		t.Fatalf("unset: %v, %v; want no providers", cfg.PaymentProviders, err)
	}
	t.Setenv("ALLOWANCE_PAYMENT_PROVIDERS", "mock=https://shop.example/mock-acquirer/,network-sim=https://sim.example")
	cfg, err = config.Load()
	want := map[string]string{"mock": "https://shop.example/mock-acquirer", "network-sim": "https://sim.example"}
	if err != nil || fmt.Sprint(cfg.PaymentProviders) != fmt.Sprint(want) {
		t.Fatalf("valid list: %v, %v; want %v", cfg.PaymentProviders, err, want)
	}
	for _, bad := range []string{
		"mock=http://shop:8082/mock-acquirer", // http outside local
		"Mock=https://a.example",              // a name in capitals
		"mo ck=https://a.example",
		"=https://a.example",
		strings.Repeat("a", 33) + "=https://a.example",
		"mock",
		"mock=",
		"mock=https://a.example,mock=https://b.example",
		"mock=https://user:hunter2@a.example",
		"mock=https://a.example/?q=1",
		"mock=https://a.example/#f",
		"mock=https://a.example,",
		",mock=https://a.example",
		"mock=ftp://a.example",
	} {
		t.Setenv("ALLOWANCE_PAYMENT_PROVIDERS", bad)
		_, err := config.Load()
		if err == nil {
			t.Errorf("ALLOWANCE_PAYMENT_PROVIDERS=%q was accepted", bad)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error echoes the value: %v", err)
		}
	}
	t.Setenv("ALLOWANCE_ENV", "local")
	t.Setenv("ALLOWANCE_PAYMENT_PROVIDERS", "mock=http://shop:8082/mock-acquirer")
	if cfg, err = config.Load(); err != nil || cfg.PaymentProviders["mock"] != "http://shop:8082/mock-acquirer" {
		t.Fatalf("local http: %v, %v", cfg.PaymentProviders, err)
	}
}

// relayerKeyHex makes a fresh key in the test, so no key is ever in the repo.
func relayerKeyHex(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k, hex.EncodeToString(crypto.FromECDSA(k))
}

func TestLoad_RelayerKey(t *testing.T) {
	key, raw := relayerKeyHex(t)
	const wantErr = "config: ALLOWANCE_RELAYER_KEY must be 32 bytes of hex"
	cases := []struct {
		name, value string
		want        *ecdsa.PrivateKey
		err         bool
	}{
		{"unset", "", nil, false},
		{"valid", raw, key, false},
		{"with 0x", "0x" + raw, key, false},
		{"bad length", raw[:62], nil, true},
		{"non-hex", "zz" + raw[2:], nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setEnv(t, "", "")
			t.Setenv("ALLOWANCE_RELAYER_KEY", c.value)
			cfg, err := config.Load()
			switch {
			case c.err:
				if err == nil || err.Error() != wantErr {
					t.Fatalf("error %v, want %q", err, wantErr)
				}
			case err != nil:
				t.Fatal(err)
			case c.want == nil && cfg.RelayerKey != nil:
				t.Fatal("a key was set from an empty variable")
			case c.want != nil && (cfg.RelayerKey == nil || !cfg.RelayerKey.Equal(c.want)):
				t.Fatal("the key read is not the key given")
			}
		})
	}
}

func TestConfig_RelayerKeyNeverPrinted(t *testing.T) {
	_, raw := relayerKeyHex(t)
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_RELAYER_KEY", raw)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()
	d := cfg.RelayerKey.D.Text(16)
	for name, out := range outputs {
		if strings.Contains(strings.ToLower(out), raw) || strings.Contains(strings.ToLower(out), d) {
			t.Errorf("%s leaks the relayer key", name)
		}
	}

	t.Setenv("ALLOWANCE_RELAYER_KEY", raw[:60]+"zzzz")
	if _, err := config.Load(); err == nil || strings.Contains(err.Error(), raw[:60]) {
		t.Fatalf("a bad key's error repeats it: %v", err)
	}
}

func TestConfig_Hosted_OffByDefault(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Hosted || cfg.PublicURL != "" {
		t.Errorf("Hosted = %v, PublicURL = %q, want off and empty", cfg.Hosted, cfg.PublicURL)
	}
	// The local runner's shell holds a model key; a gateway that is not hosted still starts.
	t.Setenv("ALLOWANCE_MODEL_API_KEY", "sk-ant-test-value")
	if _, err := config.Load(); err != nil {
		t.Fatalf("a model key refused a gateway that is not hosted: %v", err)
	}
}

func setHosted(t *testing.T, publicURL string) {
	t.Helper()
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_HOSTED", "true")
	t.Setenv("ALLOWANCE_PUBLIC_URL", publicURL)
}

func TestConfig_Hosted_RefusesModelKey(t *testing.T) {
	setHosted(t, "https://demo.example")
	t.Setenv("ALLOWANCE_MODEL_API_KEY", "sk-ant-must-not-echo")
	_, err := config.Load()
	if err == nil {
		t.Fatal("a hosted gateway started with a model key")
	}
	if !strings.Contains(err.Error(), "ALLOWANCE_MODEL_API_KEY") || strings.Contains(err.Error(), "sk-ant-must-not-echo") {
		t.Errorf("error = %q, want the variable named and its value not echoed", err)
	}
}

func TestConfig_Hosted_PublicURLMustBeHTTPSOutsideLocal(t *testing.T) {
	for _, tc := range []struct {
		name, url, env, want string
	}{
		{name: "missing", url: ""},
		{name: "http outside local", url: "http://demo.example"},
		{name: "http when local", url: "http://127.0.0.1:8081", env: "local", want: "http://127.0.0.1:8081"},
		{name: "https, slash trimmed", url: "https://demo.example/", want: "https://demo.example"},
		{name: "credentials", url: "https://u:p@demo.example"}, //nolint:gosec // a test URL, not a credential
		{name: "query", url: "https://demo.example?x=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHosted(t, tc.url)
			t.Setenv("ALLOWANCE_ENV", tc.env)
			cfg, err := config.Load()
			if tc.want == "" {
				if err == nil {
					t.Fatalf("Load accepted the public URL %q", tc.url)
				}
				if !strings.Contains(err.Error(), "ALLOWANCE_PUBLIC_URL") || strings.Contains(err.Error(), "u:p") {
					t.Errorf("error = %q, want the variable named and no credentials", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.Hosted || cfg.PublicURL != tc.want {
				t.Errorf("Hosted = %v, PublicURL = %q, want true and %q", cfg.Hosted, cfg.PublicURL, tc.want)
			}
		})
	}
}

func TestConfig_Hosted_AllowsIssuerAndPaymentProviders(t *testing.T) {
	setHosted(t, "https://demo.example")
	t.Setenv("ALLOWANCE_ISSUER_DRIZZLE_URL", "https://drizzle.example")
	t.Setenv("ALLOWANCE_PAYMENT_PROVIDERS", "network-sim=https://ns.example")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Issuers["drizzle"] != "https://drizzle.example" || cfg.PaymentProviders["network-sim"] != "https://ns.example" {
		t.Errorf("Issuers = %v, PaymentProviders = %v, want both kept", cfg.Issuers, cfg.PaymentProviders)
	}
}

func TestConfig_Hosted_InvalidFlagRefused(t *testing.T) {
	setHosted(t, "https://demo.example")
	t.Setenv("ALLOWANCE_HOSTED", "yes")
	if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "ALLOWANCE_HOSTED") {
		t.Fatalf("Load accepted ALLOWANCE_HOSTED=yes: %v", err)
	}
	for raw, want := range map[string]bool{"": false, "true": true, "1": true, "false": false, "0": false} {
		if got, err := config.ParseHosted(raw); err != nil || got != want {
			t.Errorf("ParseHosted(%q) = %v, %v, want %v", raw, got, err, want)
		}
	}
	if _, err := config.ParseHosted("yes"); err == nil {
		t.Error("ParseHosted accepted yes")
	}
}

func TestLoadRateLimits(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.SignupPerHour != 5 || cfg.LoginPerHour != 20 || cfg.AgentRPS != 5 || cfg.AgentBurst != 20 || cfg.TrustedProxies != nil {
		t.Fatalf("defaults: %d sign-ups and %d log-ins an hour, %d/s burst %d, proxies %v, %v; want 5, 20, 5, 20 and none", cfg.SignupPerHour, cfg.LoginPerHour, cfg.AgentRPS, cfg.AgentBurst, cfg.TrustedProxies, err)
	}
	t.Setenv("ALLOWANCE_SIGNUP_PER_HOUR", "1000")
	t.Setenv("ALLOWANCE_LOGIN_PER_HOUR", "1000")
	t.Setenv("ALLOWANCE_AGENT_RPS", "50")
	t.Setenv("ALLOWANCE_AGENT_BURST", "200")
	t.Setenv("ALLOWANCE_TRUSTED_PROXIES", "10.0.0.0/8, 172.16.0.1/12,fd00::/8")
	cfg, err = config.Load()
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("fd00::/8")}
	if err != nil || cfg.SignupPerHour != 1000 || cfg.LoginPerHour != 1000 || cfg.AgentRPS != 50 || cfg.AgentBurst != 200 || !slices.Equal(cfg.TrustedProxies, want) {
		t.Fatalf("overrides: %d, %d, %d, %d, %v, %v", cfg.SignupPerHour, cfg.LoginPerHour, cfg.AgentRPS, cfg.AgentBurst, cfg.TrustedProxies, err)
	}
	for _, name := range []string{"ALLOWANCE_SIGNUP_PER_HOUR", "ALLOWANCE_LOGIN_PER_HOUR", "ALLOWANCE_AGENT_RPS", "ALLOWANCE_AGENT_BURST"} {
		for _, bad := range []string{"0", "-1", "1.5", "abc", "x", "1000001"} {
			t.Setenv(name, bad)
			if _, err := config.Load(); err == nil {
				t.Errorf("%s=%q was accepted", name, bad)
			}
		}
		t.Setenv(name, "")
	}
}

func TestConfig_BadTrustedProxyCIDR_Refused(t *testing.T) {
	setEnv(t, "", "")
	for _, bad := range []string{"10.0.0.1", "10.0.0.0/33", "not-a-cidr", "10.0.0.0/8,", ",10.0.0.0/8", "10.0.0.0/8,,fd00::/8"} {
		t.Setenv("ALLOWANCE_TRUSTED_PROXIES", bad)
		_, err := config.Load()
		if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_TRUSTED_PROXIES") {
			t.Errorf("ALLOWANCE_TRUSTED_PROXIES=%q: %v, want a refusal that names the variable", bad, err)
		}
	}
}

func TestLoad_Faucet(t *testing.T) {
	key, raw := relayerKeyHex(t)
	setHosted(t, "https://demo.example")
	t.Setenv("ALLOWANCE_FAUCET_KEY", "0x"+raw)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.FaucetOn() || !cfg.FaucetKey.Equal(key) || cfg.FaucetGrantMicro != 2_000_000 || cfg.FaucetPerDay != 50 {
		t.Fatalf("on %v, grant %d, per day %d; want on with the key, 2.00 and 50", cfg.FaucetOn(), cfg.FaucetGrantMicro, cfg.FaucetPerDay)
	}
	t.Setenv("ALLOWANCE_FAUCET_GRANT", "0.10")
	t.Setenv("ALLOWANCE_FAUCET_PER_DAY", "10000")
	if cfg, err = config.Load(); err != nil || cfg.FaucetGrantMicro != 100_000 || cfg.FaucetPerDay != 10000 {
		t.Fatalf("lowest grant and highest count: %d, %d, %v", cfg.FaucetGrantMicro, cfg.FaucetPerDay, err)
	}
	for name, c := range map[string]struct{ variable, value string }{
		"grant below 0.10":   {"ALLOWANCE_FAUCET_GRANT", "0.09"},
		"grant above 10.00":  {"ALLOWANCE_FAUCET_GRANT", "10.01"},
		"grant not a number": {"ALLOWANCE_FAUCET_GRANT", "two"},
		"zero a day":         {"ALLOWANCE_FAUCET_PER_DAY", "0"},
		"over 10000 a day":   {"ALLOWANCE_FAUCET_PER_DAY", "10001"},
		"key too short":      {"ALLOWANCE_FAUCET_KEY", raw[:62]},
	} {
		t.Run(name, func(t *testing.T) {
			setHosted(t, "https://demo.example")
			t.Setenv("ALLOWANCE_FAUCET_KEY", raw)
			t.Setenv(c.variable, c.value)
			if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), c.variable) {
				t.Fatalf("error %v, want one naming %s", err, c.variable)
			}
		})
	}
}

func TestFaucet_OffOutsideHosted(t *testing.T) {
	_, raw := relayerKeyHex(t)
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_FAUCET_KEY", raw)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FaucetOn() {
		t.Fatal("the faucet is on in a gateway that is not hosted")
	}
	setHosted(t, "https://demo.example")
	if cfg, err = config.Load(); err != nil || cfg.FaucetOn() {
		t.Fatalf("hosted without a key: on %v, %v; want off", cfg.FaucetOn(), err)
	}
}

func TestConfig_FaucetKeyNeverPrinted(t *testing.T) {
	_, raw := relayerKeyHex(t)
	setHosted(t, "https://demo.example")
	t.Setenv("ALLOWANCE_FAUCET_KEY", raw)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	d := cfg.FaucetKey.D.Text(16)
	for i, out := range []string{fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", &cfg), fmt.Sprintf("%#v", cfg), buf.String()} {
		if low := strings.ToLower(out); strings.Contains(low, raw) || strings.Contains(low, d) {
			t.Errorf("output %d leaks the faucet key", i)
		}
	}
	t.Setenv("ALLOWANCE_FAUCET_KEY", raw[:60]+"zzzz")
	if _, err := config.Load(); err == nil || strings.Contains(err.Error(), raw[:60]) {
		t.Fatalf("a bad key's error repeats it: %v", err)
	}
}

// ADR 0075: the run panel's MCP URL is the public address, else the local one on the gateway's own port.
func TestConfig_BaseURL_PublicElseLocal(t *testing.T) {
	setEnv(t, "", "9090")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.BaseURL(); got != "http://127.0.0.1:9090" {
		t.Errorf("BaseURL() = %q, want the local address on port 9090", got)
	}
	t.Setenv("ALLOWANCE_PUBLIC_URL", "https://allowance.example/")
	if cfg, err = config.Load(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.BaseURL(); got != "https://allowance.example" {
		t.Errorf("BaseURL() = %q, want the public URL without its slash", got)
	}
}

// ADR 0075: ALLOWANCE_SHOP_URL is optional, and checked as the other base URLs are.
func TestConfig_ShopURL_OptionalAndChecked(t *testing.T) {
	for _, tc := range []struct {
		name, url, env, want string
		bad                  bool
	}{
		{name: "unset"},
		{name: "https, slash trimmed", url: "https://shop.example/", want: "https://shop.example"},
		{name: "http when local", url: "http://127.0.0.1:8090", env: "local", want: "http://127.0.0.1:8090"},
		{name: "http outside local", url: "http://shop.example", bad: true},
		{name: "credentials", url: "https://u:p@shop.example", bad: true}, //nolint:gosec // a test URL, not a credential
		{name: "query", url: "https://shop.example?x=1", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, "", "")
			t.Setenv("ALLOWANCE_ENV", tc.env)
			t.Setenv("ALLOWANCE_SHOP_URL", tc.url)
			cfg, err := config.Load()
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_SHOP_URL") || strings.Contains(err.Error(), "u:p") {
					t.Fatalf("Load(%q) error = %v, want one naming ALLOWANCE_SHOP_URL and no credentials", tc.url, err)
				}
				return
			}
			if err != nil || cfg.ShopURL != tc.want {
				t.Fatalf("ShopURL = %q, %v, want %q", cfg.ShopURL, err, tc.want)
			}
		})
	}
}

var cdpVars = []string{"ALLOWANCE_CUSTODY_CDP_KEY_ID", "ALLOWANCE_CUSTODY_CDP_KEY_SECRET", "ALLOWANCE_CUSTODY_CDP_WALLET_SECRET", "ALLOWANCE_CUSTODY_CDP_URL"}

type cdpSecrets struct {
	keyID, keySecret, walletSecret string
	key                            ed25519.PrivateKey
	walletKey                      *ecdsa.PrivateKey
}

// newCDPSecrets makes a fresh API key and wallet secret in the forms CDP hands out: no key literal sits in the repository.
func newCDPSecrets(t *testing.T) cdpSecrets {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	walletKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(walletKey)
	if err != nil {
		t.Fatal(err)
	}
	return cdpSecrets{"organizations/o/apiKeys/k", base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(der), key, walletKey}
}

func (s cdpSecrets) set(t *testing.T, which ...int) {
	t.Helper()
	values := []string{s.keyID, s.keySecret, s.walletSecret}
	for _, i := range which {
		t.Setenv(cdpVars[i], values[i])
	}
}

func TestConfig_CDP_AllOrNone(t *testing.T) {
	s := newCDPSecrets(t)
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil || cfg.CustodyCDP != nil {
		t.Fatalf("none set: %+v, %v; want provider custody off", cfg.CustodyCDP, err)
	}
	s.set(t, 0, 1, 2)
	cfg, err = config.Load()
	if err != nil || cfg.CustodyCDP == nil {
		t.Fatalf("all three set: %v", err)
	}
	got := cfg.CustodyCDP
	if got.KeyID != s.keyID || !got.Key.Equal(s.key) || !got.WalletKey.Equal(s.walletKey) || got.URL != "https://api.cdp.coinbase.com/platform" {
		t.Errorf("parsed %v, want the keys and CDP's own URL", got)
	}
	for _, which := range [][]int{{0}, {1}, {2}, {0, 1}, {0, 2}, {1, 2}} {
		setEnv(t, "", "")
		s.set(t, which...)
		if _, err := config.Load(); err == nil {
			t.Errorf("only %v of the three set: loaded", which)
		}
	}
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_CUSTODY_CDP_URL", "https://cdp.example/platform")
	if _, err := config.Load(); err == nil {
		t.Error("the URL with no keys loaded, which would leave custody silently off")
	}
}

func TestConfig_CDP_RefusedWhenHosted(t *testing.T) {
	s := newCDPSecrets(t)
	hosted := func() {
		setEnv(t, "", "")
		t.Setenv("ALLOWANCE_HOSTED", "true")
		t.Setenv("ALLOWANCE_PUBLIC_URL", "https://demo.example")
	}
	hosted()
	if _, err := config.Load(); err != nil {
		t.Fatalf("hosted with no CDP setting: %v", err)
	}
	values := []string{s.keyID, s.keySecret, s.walletSecret, "https://cdp.example/platform"}
	for i, name := range cdpVars {
		hosted()
		t.Setenv(name, values[i])
		_, err := config.Load()
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), values[i]) {
			t.Errorf("hosted with %s: %v; want a refusal naming it and not its value", name, err)
		}
	}
	hosted()
	s.set(t, 0, 1, 2)
	if _, err := config.Load(); err == nil {
		t.Error("hosted with every CDP secret: loaded")
	}
}

func TestConfig_CDP_SecretsParsedAndNeverPrinted(t *testing.T) {
	s := newCDPSecrets(t)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384DER, err := x509.MarshalPKCS8PrivateKey(p384)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := append(append([]byte{}, s.key[:32]...), other[32:]...)
	for name, bad := range map[string][2]string{
		"key not base64":    {s.keySecret + "!", s.walletSecret},
		"key of 32 bytes":   {base64.StdEncoding.EncodeToString(s.key[:32]), s.walletSecret},
		"key halves differ": {base64.StdEncoding.EncodeToString(mismatched), s.walletSecret},
		"key is PEM EC":     {string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER})), s.walletSecret},
		"wallet not PKCS8":  {s.keySecret, base64.StdEncoding.EncodeToString(ecDER)},
		"wallet on P-384":   {s.keySecret, base64.StdEncoding.EncodeToString(p384DER)},
		"wallet not base64": {s.keySecret, "%%%"},
	} {
		setEnv(t, "", "")
		t.Setenv(cdpVars[0], s.keyID)
		t.Setenv(cdpVars[1], bad[0])
		t.Setenv(cdpVars[2], bad[1])
		_, err := config.Load()
		if err == nil || strings.Contains(err.Error(), bad[0]) || strings.Contains(err.Error(), bad[1]) || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: %v; want a fixed refusal", name, err)
		}
		if name == "key is PEM EC" && (err == nil || !strings.Contains(err.Error(), "Ed25519")) {
			t.Errorf("a PEM key's refusal does not say an Ed25519 key is needed: %v", err)
		}
	}

	setEnv(t, "", "")
	s.set(t, 0, 1, 2)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for name, v := range map[string]any{"config": cfg, "config pointer": &cfg, "cdp": *cfg.CustodyCDP, "cdp pointer": cfg.CustodyCDP} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			outputs[name+" "+verb] = fmt.Sprintf(verb, v)
		}
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "v", v)
		outputs[name+" slog"] = buf.String()
	}
	secrets := map[string]string{
		"key secret": s.keySecret, "wallet secret": s.walletSecret, "key hex": hex.EncodeToString(s.key),
		"key bytes": strings.Trim(fmt.Sprintf("%d", []byte(s.key)), "[]"), "wallet D": s.walletKey.D.String(), "wallet D hex": s.walletKey.D.Text(16),
	}
	for out, text := range outputs {
		for secret, value := range secrets {
			if strings.Contains(text, value) {
				t.Errorf("%s leaks the %s", out, secret)
			}
		}
	}
	if !strings.Contains(outputs["config %v"], "custody_cdp=on") || !strings.Contains(outputs["config slog"], `"custody_cdp":"on"`) {
		t.Errorf("the printed config does not say provider custody is on: %s", outputs["config %v"])
	}
	setEnv(t, "", "")
	if cfg, _ := config.Load(); !strings.Contains(cfg.String(), "custody_cdp=off") {
		t.Errorf("the printed config does not say provider custody is off: %s", cfg)
	}
}

func TestConfig_CDP_URL(t *testing.T) {
	s := newCDPSecrets(t)
	for _, tc := range []struct {
		name, env, url, want string
		bad                  bool
	}{
		{name: "http outside local", url: "http://cdp.example/platform", bad: true},
		{name: "http in local", env: "local", url: "http://cdpfake:8090/platform", want: "http://cdpfake:8090/platform"},
		{name: "credentials", url: "https://u:p@cdp.example/platform", bad: true}, //nolint:gosec // a test URL, not a credential
		{name: "query", url: "https://cdp.example/platform?x=1", bad: true},
		{name: "fragment", url: "https://cdp.example/platform#x", bad: true},
		{name: "trailing slash", url: "https://cdp.example/platform/", want: "https://cdp.example/platform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, "", "")
			s.set(t, 0, 1, 2)
			t.Setenv("ALLOWANCE_ENV", tc.env)
			t.Setenv("ALLOWANCE_CUSTODY_CDP_URL", tc.url)
			cfg, err := config.Load()
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "ALLOWANCE_CUSTODY_CDP_URL") || strings.Contains(err.Error(), "u:p") {
					t.Fatalf("%v, want a refusal naming the setting and no credentials", err)
				}
				return
			}
			if err != nil || cfg.CustodyCDP == nil || cfg.CustodyCDP.URL != tc.want {
				t.Fatalf("%v %v, want URL %q", cfg.CustodyCDP, err, tc.want)
			}
		})
	}
}
