//go:build e2e && shop3

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Dentsun/allowance/internal/ownerclient"
	"github.com/Dentsun/allowance/internal/scenario"
)

// ShopNFT lands at this address on a fresh Anvil (shop3's deploy script fixes it).
const shopNFT = "0x057ef64E23666F000b34aE31332854aCBd1c8544"

func nftBalance(t *testing.T, owner string) *big.Int {
	t.Helper()
	data := selBalance + strings.Repeat("0", 24) + strings.TrimPrefix(owner, "0x")
	var out string
	if err := json.Unmarshal(rpc(t, "eth_call", map[string]string{"to": shopNFT, "data": data}, "latest"), &out); err != nil {
		t.Fatal(err)
	}
	return uintWord(t, strings.TrimPrefix(out, "0x"))
}

// ownerWithDelivery signs up a fresh owner, sets an NFT delivery address that holds none yet, and returns both.
func ownerWithDelivery(t *testing.T, name string) (email, delivery string) {
	t.Helper()
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	raw[19] |= 1 // never the zero address
	delivery = "0x" + hex.EncodeToString(raw)
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	email = "e2e-" + name + "-" + hex.EncodeToString(suffix) + "@example.com"

	owner := ownerclient.New(baseURL())
	ctx := context.Background()
	if err := owner.SignUp(ctx, email, e2ePassword); err != nil && !ownerclient.IsStatus(err, http.StatusConflict) {
		t.Fatal(err)
	}
	if err := owner.Login(ctx, email, e2ePassword); err != nil {
		t.Fatal(err)
	}
	if err := owner.SetDeliveryAddress(ctx, delivery); err != nil {
		t.Fatal(err)
	}
	if got := nftBalance(t, delivery); got.Sign() != 0 {
		t.Fatalf("the delivery address already holds %s NFTs", got)
	}
	return email, delivery
}

// wantNFTs waits for the delivery address to hold exactly n NFTs: the shop may still be minting when it answers.
func wantNFTs(t *testing.T, delivery string, n int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for nftBalance(t, delivery).Int64() < n && time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
	if got := nftBalance(t, delivery); got.Int64() != n {
		t.Fatalf("the delivery address holds %s NFTs, want %d", got, n)
	}
}

// TestScenario_NFTFromWallet needs the Shop3 override up (make test-e2e-shop3): two agents of one owner buy NFTs
// from their wallets, and both NFTs arrive at the owner's delivery address, not at the agents.
func TestScenario_NFTFromWallet(t *testing.T) {
	email, delivery := ownerWithDelivery(t, "nft")
	runScenarioAs(t, "nft.yaml", email)
	wantNFTs(t, delivery, 2)
}

// B15: an agent with a wallet and a card buys an NFT. The wallet pays, the card's balance does not move, and the NFT
// arrives at the owner's delivery address.
func TestScenario_B15_NFTPaidFromTheWalletCardUntouched(t *testing.T) {
	email, delivery := ownerWithDelivery(t, "b15")
	runScenarioWith(t, "b15.yaml", email, func(r *scenario.Runner) { r.Shop, r.Issuer = shopURL, issuerDriver(t) })
	wantNFTs(t, delivery, 1)
}
