package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet/cdp/cdpfake"
)

// cdpFake is the fake Coinbase CDP (internal/wallet/cdp/cdpfake) the end-to-end suite's provider-held wallets sign
// through. It is on only when all three SELLER_CDP_ settings are set, which are the gateway's own CDP key ID and secrets
// (compose.custody.yml gives both sides the same throwaway values): the fake derives the public halves it checks the
// request tokens with. It serves under /platform, which the gateway's URL keeps, because the tokens name the full path.
// It writes one log line per signature, naming the account and nothing else, which a scenario's provider step counts.
// shortcut: its accounts live in memory, so a seller restart loses them and the agents' wallets; fine for a stack that
// make down wipes anyway.
func cdpFake(getenv func(string) string) (http.Handler, error) {
	keyID, keySecret, walletSecret := getenv("SELLER_CDP_KEY_ID"), getenv("SELLER_CDP_KEY_SECRET"), getenv("SELLER_CDP_WALLET_SECRET")
	if keyID == "" && keySecret == "" && walletSecret == "" {
		return nil, nil
	}
	bad := errors.New("seller: SELLER_CDP_KEY_ID, SELLER_CDP_KEY_SECRET and SELLER_CDP_WALLET_SECRET are set together, as the gateway's CDP key ID and secrets")
	apiKey, err := base64.StdEncoding.DecodeString(keySecret)
	if keyID == "" || err != nil || len(apiKey) != ed25519.PrivateKeySize {
		return nil, bad
	}
	der, err := base64.StdEncoding.DecodeString(walletSecret)
	if err != nil {
		return nil, bad
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	wallet, ok := k.(*ecdsa.PrivateKey)
	if err != nil || !ok || wallet.Curve != elliptic.P256() {
		return nil, bad
	}
	f := cdpfake.New(keyID, ed25519.NewKeyFromSeed(apiKey[:ed25519.SeedSize]).Public().(ed25519.PublicKey), &wallet.PublicKey, clock.System{})
	f.OnSign = func(address string) { slog.Info("cdp fake signed", "address", address) }
	return f.Handler(), nil
}
