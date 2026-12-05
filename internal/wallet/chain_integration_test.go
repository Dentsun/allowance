//go:build integration

package wallet_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

func anvilChain(t *testing.T, label string) (*chaintest.Chain, *wallet.Chain, string) {
	t.Helper()
	anvil := chaintest.New(t)
	priv, from := testKey(label)
	return anvil, wallet.NewChain(anvil.Client, chaintest.ChainID, chaintest.Token, clock.System{}, fixedSigner{priv}), from
}

func TestChain_ReadsTheTokenDomainAndBalanceFromAnvil(t *testing.T) {
	anvil, w, from := anvilChain(t, "anvil balance")
	dom, err := w.Domain(context.Background())
	if err != nil || dom.Name != "USDC" || dom.Version != "2" || dom.ChainID != chaintest.ChainID || dom.Contract != chaintest.Token {
		t.Fatalf("Domain = %+v, %v", dom, err)
	}
	if got, err := w.Balance(context.Background(), from); err != nil || got != 0 {
		t.Fatalf("empty wallet: %d, %v", got, err)
	}
	anvil.Mint(t, from, 3_250_000)
	w.Invalidate(from)
	if got, err := w.Balance(context.Background(), from); err != nil || got != 3_250_000 {
		t.Fatalf("after mint: %d, %v", got, err)
	}
}

func TestChain_TokenAcceptsTheSignatureOnceAndRefusesTheRetry(t *testing.T) {
	anvil, w, from := anvilChain(t, "anvil sign")
	payTo := common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	anvil.Mint(t, from, 5_000_000)
	purchaseID := uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000a1")
	req := requirement(func(r *x402.Requirements) {
		r.Asset = chaintest.Token.Hex()
		r.PayTo = payTo.Hex()
		r.Amount = "1500000"
	})

	p, err := w.SignX402(context.Background(), "ref", from, req, purchaseID)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := wallet.ParseAuthorization(p.Authorization)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
	data, err := wallet.PackTransferWithAuthorization(auth, sig)
	if err != nil {
		t.Fatal(err)
	}
	before := anvil.BalanceOf(t, payTo.Hex())
	if used, err := w.AuthorizationUsed(context.Background(), from, wallet.Nonce(purchaseID)); err != nil || used {
		t.Fatalf("before the transfer the nonce reads as used=%v, %v", used, err)
	}
	if _, err := anvil.Send(context.Background(), chaintest.Token, data); err != nil {
		t.Fatalf("the token refused the signature: %v", err)
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("payee received %d, want 1500000", got)
	}
	if got := anvil.BalanceOf(t, from); got != 3_500_000 {
		t.Fatalf("wallet holds %d, want 3500000", got)
	}
	if !anvil.NonceUsed(t, from, wallet.Nonce(purchaseID)) {
		t.Fatal("the token did not record keccak256(purchase ID) as used")
	}
	if used, err := w.AuthorizationUsed(context.Background(), from, wallet.Nonce(purchaseID)); err != nil || !used {
		t.Fatalf("after the transfer the nonce reads as used=%v, %v", used, err)
	}

	// A retry signs the same nonce, and the token refuses it: this is "one request pays once".
	again, err := w.SignX402(context.Background(), "ref", from, req, purchaseID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Authorization.Nonce != p.Authorization.Nonce {
		t.Fatal("a retry used another nonce")
	}
	auth2, _ := wallet.ParseAuthorization(again.Authorization)
	sig2, _ := hex.DecodeString(strings.TrimPrefix(again.Signature, "0x"))
	data2, _ := wallet.PackTransferWithAuthorization(auth2, sig2)
	if _, err := anvil.Send(context.Background(), chaintest.Token, data2); err == nil {
		t.Fatal("the token accepted the same nonce twice")
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("payee received %d after the retry, want still 1500000", got)
	}
}

func TestChain_TokenRefusesAWindowThatHasPassed(t *testing.T) {
	anvil, _, from := anvilChain(t, "anvil expired")
	anvil.Mint(t, from, 1_000_000)
	priv, _ := testKey("anvil expired")
	past := wallet.NewChain(anvil.Client, chaintest.ChainID, chaintest.Token, clock.NewFake(time.Unix(1_000_000_000, 0)), fixedSigner{priv})
	p, err := past.SignX402(context.Background(), "ref", from, requirement(func(r *x402.Requirements) {
		r.Asset = chaintest.Token.Hex()
	}), uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000a2"))
	if err != nil {
		t.Fatal(err)
	}
	auth, _ := wallet.ParseAuthorization(p.Authorization)
	sig, _ := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
	data, _ := wallet.PackTransferWithAuthorization(auth, sig)
	if _, err = anvil.Send(context.Background(), chaintest.Token, data); err == nil {
		t.Fatal("the token accepted a payment whose window ended in 2001")
	}
	// A mined revert carries no reason, so replay the call to read it. Anvil reports a custom error by its selector.
	err = anvil.RPC.CallContext(context.Background(), new(hexutil.Bytes), "eth_call",
		map[string]any{"from": chaintest.Deployer, "to": chaintest.Token.Hex(), "data": hexutil.Bytes(data)}, "latest")
	expired := hex.EncodeToString(crypto.Keccak256([]byte("AuthorizationExpired()"))[:4])
	var de rpc.DataError
	if err == nil || !errors.As(err, &de) || !strings.Contains(fmt.Sprint(de.ErrorData()), expired) {
		t.Fatalf("the token refused for another reason than an expired window: %v", err)
	}
}
