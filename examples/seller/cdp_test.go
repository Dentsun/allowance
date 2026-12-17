package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/Dentsun/allowance/internal/clock"
	gwconfig "github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/wallet/cdp"
)

// composeEnv is the environment Compose gives a service: the base file's, then each override's on top, with ${NAME:-default}
// read as its default. It reads the committed files, so a wrong value there fails here and not as a gateway that will not boot.
func composeEnv(t *testing.T, service string, files ...string) map[string]string {
	t.Helper()
	fallback := regexp.MustCompile(`\$\{[A-Z_0-9]+:-([^}]*)\}`)
	env := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile("../../deploy/compose/" + f) //nolint:gosec // fixed names
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				Environment map[string]string `yaml:"environment"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for k, v := range doc.Services[service].Environment {
			env[k] = fallback.ReplaceAllString(v, "$1")
		}
	}
	return env
}

func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
}

// TestCDP_Compose_GatewayAndFakeAgree runs the gateway's own configuration loader and the seller's over the environments
// Compose would give them, and has the gateway's CDP client create an account and sign through the seller's fake. It
// catches a wrong key, a prefix the token's uri does not cover and a variable named differently on the two sides.
func TestCDP_Compose_GatewayAndFakeAgree(t *testing.T) {
	const custody = "compose.custody.yml"
	setEnv(t, composeEnv(t, "gateway", "compose.yml", custody))
	cfg, err := gwconfig.Load()
	if err != nil || cfg.CustodyCDP == nil {
		t.Fatalf("the gateway's environment does not turn on provider custody: %v", err)
	}
	if cfg.CustodyCDP.URL != "http://seller:8080/platform" {
		t.Fatalf("the gateway reaches CDP at %s, want the seller's /platform", cfg.CustodyCDP.URL)
	}

	sellerEnv := composeEnv(t, "seller", "compose.yml", custody)
	sc, err := loadConfig(func(k string) string { return sellerEnv[k] })
	if err != nil {
		t.Fatalf("the seller's environment: %v", err)
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	srv := httptest.NewServer(newSeller(sc, &fakeSettler{}).handler())
	t.Cleanup(srv.Close)

	client := cdp.New(cdp.Settings{KeyID: cfg.CustodyCDP.KeyID, Key: cfg.CustodyCDP.Key, WalletKey: cfg.CustodyCDP.WalletKey, URL: srv.URL + "/platform"}, clock.System{})
	agent := uuid.New()
	address, ref, err := client.CreateAccount(context.Background(), agent)
	if err != nil {
		t.Fatalf("create an account: %v", err)
	}
	if again, _, err := client.CreateAccount(context.Background(), agent); err != nil || again != address {
		t.Fatalf("the same agent again = %s, %v; want the same account %s", again, err, address)
	}
	digest := [32]byte{1, 2, 3}
	sig, err := client.SignHash(context.Background(), ref, digest)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	pub, err := crypto.SigToPub(digest[:], sig)
	if err != nil || crypto.PubkeyToAddress(*pub) != common.HexToAddress(address) {
		t.Fatalf("the signature does not recover to the account %s (%v)", address, err)
	}

	// The scenario's provider step counts these lines: one per signature, naming the account and nothing else.
	var signed []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var l map[string]any
		if json.Unmarshal([]byte(line), &l) == nil && l["msg"] == "cdp fake signed" {
			signed = append(signed, l)
		}
	}
	if len(signed) != 1 || signed[0]["address"] != address {
		t.Fatalf("log lines %v, want one 'cdp fake signed' naming %s", signed, address)
	}
	if strings.Contains(logs.String(), hexutil.Encode(digest[:])) || strings.Contains(logs.String(), hex.EncodeToString(sig[:64])) {
		t.Error("the log holds the hash or the signature")
	}
	if len(signed[0]) != 4 { // time, level, msg and address
		t.Errorf("the line has fields %v, want only the address", signed[0])
	}
}

// The default stack has no fake CDP and the gateway no provider custody: the quickstart stays as it is.
func TestCDP_Compose_DefaultStackHasNone(t *testing.T) {
	for k := range composeEnv(t, "gateway", "compose.yml") {
		if strings.Contains(k, "CDP") {
			t.Errorf("compose.yml gives the gateway %s", k)
		}
	}
	sellerEnv := composeEnv(t, "seller", "compose.yml")
	sc, err := loadConfig(func(k string) string { return sellerEnv[k] })
	if err != nil || sc.cdp != nil {
		t.Fatalf("the default seller: %v, cdp on = %v; want it off", err, sc.cdp != nil)
	}
	rec := get(t, newSeller(sc, &fakeSettler{}).handler(), "/platform/v2/evm/accounts/by-name/x", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("/platform with no fake answers %d, want 404", rec.Code)
	}
}

func TestCDP_SellerConfig_AllOrNone(t *testing.T) {
	base := map[string]string{"SELLER_ASSET": asset.Hex(), "SELLER_PAY_TO": payTo.Hex()}
	for _, set := range []map[string]string{
		{"SELLER_CDP_KEY_ID": "k"},
		{"SELLER_CDP_KEY_ID": "k", "SELLER_CDP_KEY_SECRET": "not base64!"},
		{"SELLER_CDP_KEY_ID": "k", "SELLER_CDP_KEY_SECRET": "AAAA", "SELLER_CDP_WALLET_SECRET": "AAAA"},
	} {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for k, v := range set {
			env[k] = v
		}
		if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%v loaded", set)
		} else if strings.Contains(err.Error(), "not base64") {
			t.Errorf("the error repeats a value: %v", err)
		}
	}
}
