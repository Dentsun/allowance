//go:build integration

package wallet_test

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/wallet"
)

// fundedRelayer makes a relayer key in the test and gives it 1 ETH, so no key is ever in the repo.
func fundedRelayer(t *testing.T, anvil *chaintest.Chain) (wallet.Relayer, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := crypto.PubkeyToAddress(key.PublicKey)
	anvil.SetBalance(t, addr.Hex(), new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	return wallet.NewKeyRelayer(anvil.Client, key, chaintest.ChainID, chaintest.Token), addr
}

// signedTransfer signs an authorization from the wallet for micros to to, valid for ten minutes of chain time.
func signedTransfer(t *testing.T, anvil *chaintest.Chain, w *wallet.Chain, from string, to common.Address, micros int64) (wallet.Authorization, []byte) {
	t.Helper()
	head, err := anvil.Client.HeaderByNumber(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a := wallet.Authorization{
		From: common.HexToAddress(from), To: to, Value: micros, ValidBefore: head.Time + 600, Nonce: wallet.Nonce(uuid.New()),
	}
	sig, err := w.SignAuthorization(context.Background(), "ref", a)
	if err != nil {
		t.Fatal(err)
	}
	return a, sig
}

func waitMined(t *testing.T, anvil *chaintest.Chain, hash common.Hash) *types.Receipt {
	t.Helper()
	for range 100 {
		if r, err := anvil.Client.TransactionReceipt(context.Background(), hash); err == nil {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("transaction %s was not mined", hash)
	return nil
}

func TestRelayer_KeyMode_GeneratedKeyFundedByAnvil(t *testing.T) {
	anvil, w, from := anvilChain(t, "relayer key mode")
	relayer, relayerAddr := fundedRelayer(t, anvil)
	to := common.HexToAddress("0x000000000000000000000000000000000000bEEF")
	anvil.Mint(t, from, 3_000_000)
	a, sig := signedTransfer(t, anvil, w, from, to, 1_250_000)
	before := anvil.BalanceOf(t, to.Hex())

	hash, err := relayer.Relay(context.Background(), a, sig)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	if r := waitMined(t, anvil, hash); r.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("the transfer reverted")
	}
	tx, _, err := anvil.Client.TransactionByHash(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	if sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(chaintest.ChainID)), tx); err != nil || sender != relayerAddr {
		t.Fatalf("sender %s, %v; want the generated relayer %s", sender, err, relayerAddr)
	}
	if got := anvil.BalanceOf(t, to.Hex()) - before; got != 1_250_000 {
		t.Fatalf("recipient gained %d, want 1250000", got)
	}
	if !anvil.NonceUsed(t, from, a.Nonce) {
		t.Fatal("the authorization nonce reads as unused after the transfer")
	}

	if _, err := relayer.Relay(context.Background(), a, sig); err == nil {
		t.Fatal("a second relay of the same authorization was accepted")
	}
	if got := anvil.BalanceOf(t, to.Hex()) - before; got != 1_250_000 {
		t.Fatalf("after the second relay the recipient gained %d in all, want 1250000", got)
	}
}

func TestRelayer_KeyMode_ConcurrentRelays_AllLand(t *testing.T) {
	anvil, w, from := anvilChain(t, "relayer concurrent")
	relayer, _ := fundedRelayer(t, anvil)
	to := common.HexToAddress("0x000000000000000000000000000000000000cafE")
	anvil.Mint(t, from, 5_000_000)
	before := anvil.BalanceOf(t, to.Hex())

	const n = 5
	type signed struct {
		a   wallet.Authorization
		sig []byte
	}
	transfers := make([]signed, n)
	for i := range transfers {
		transfers[i].a, transfers[i].sig = signedTransfer(t, anvil, w, from, to, 1_000_000)
	}
	hashes := make([]common.Hash, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range transfers {
		wg.Go(func() {
			<-start
			hashes[i], errs[i] = relayer.Relay(context.Background(), transfers[i].a, transfers[i].sig)
		})
	}
	close(start)
	wg.Wait()
	for i := range transfers {
		if errs[i] != nil {
			t.Fatalf("relay %d: %v", i, errs[i])
		}
		if r := waitMined(t, anvil, hashes[i]); r.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("relay %d reverted", i)
		}
	}
	if got := anvil.BalanceOf(t, to.Hex()) - before; got != n*1_000_000 {
		t.Fatalf("recipient gained %d, want %d", got, n*1_000_000)
	}
}
