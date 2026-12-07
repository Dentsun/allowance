//go:build integration

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

type hashSigner struct{ priv []byte }

func (s hashSigner) SignHash(_ context.Context, _ string, d [32]byte) ([]byte, error) {
	k, err := crypto.ToECDSA(s.priv)
	if err != nil {
		return nil, err
	}
	return crypto.Sign(d[:], k)
}

func liveSeller(t *testing.T, anvil *chaintest.Chain) (*httptest.Server, config) {
	t.Helper()
	cfg := config{chainID: chaintest.ChainID, asset: chaintest.Token, payTo: payTo, priceMicros: 1_500_000}
	srv := httptest.NewServer(newSeller(cfg, chainSettler{rpc: anvil.RPC, client: ethclient.NewClient(anvil.RPC), asset: chaintest.Token}).handler())
	t.Cleanup(srv.Close)
	return srv, cfg
}

// pay does what the gateway's pay flow will do: ask, read the 402, sign, ask again with the header.
// It returns errors instead of failing the test, so goroutines can call it.
func pay(srv *httptest.Server, w *wallet.Chain, from string, purchaseID uuid.UUID) (first, second reply, err error) {
	return payAt(srv, "/nft/stamp-01", w, from, purchaseID)
}

func payAt(srv *httptest.Server, path string, w *wallet.Chain, from string, purchaseID uuid.UUID) (first, second reply, err error) {
	if first, err = do(srv.URL+path, ""); err != nil {
		return
	}
	pr, err := x402.ParsePaymentRequired(first.header.Get(x402.HeaderRequired))
	if err != nil {
		return
	}
	opt, ok := pr.Select(x402.Network(chaintest.ChainID), chaintest.Token.Hex())
	if !ok {
		err = errors.New("no usable option in the 402")
		return
	}
	signed, err := w.SignX402(context.Background(), "ref", from, opt, purchaseID)
	if err != nil {
		return
	}
	h, err := x402.EncodePayment(x402.PaymentPayload{X402Version: 2, Resource: &pr.Resource, Accepted: opt, Payload: signed})
	if err != nil {
		return
	}
	second, err = do(srv.URL+path, h)
	return
}

// reply is a response whose body has already been closed.
type reply struct {
	status int
	header http.Header
}

func do(url, signature string) (reply, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return reply{}, err
	}
	if signature != "" {
		req.Header.Set(x402.HeaderSignature, signature)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the URL is the test server's
	if err != nil {
		return reply{}, err
	}
	_ = resp.Body.Close()
	return reply{resp.StatusCode, resp.Header}, nil
}

func mustPay(t *testing.T, srv *httptest.Server, w *wallet.Chain, from string, purchaseID uuid.UUID) (first, second reply) {
	t.Helper()
	first, second, err := pay(srv, w, from, purchaseID)
	if err != nil {
		t.Fatal(err)
	}
	return first, second
}

func buyer(t *testing.T, anvil *chaintest.Chain, label string) (*wallet.Chain, string) {
	t.Helper()
	priv := crypto.Keccak256([]byte(label))
	k, _ := crypto.ToECDSA(priv)
	from := crypto.PubkeyToAddress(k.PublicKey).Hex()
	anvil.Mint(t, from, 5_000_000)
	return wallet.NewChain(anvil.Client, chaintest.ChainID, chaintest.Token, clock.System{}, hashSigner{priv}), from
}

func TestSeller_402ThenPaidThen200OnAnvil(t *testing.T) {
	anvil := chaintest.New(t)
	srv, _ := liveSeller(t, anvil)
	w, from := buyer(t, anvil, "seller buyer one")
	before := anvil.BalanceOf(t, payTo.Hex())

	first, second := mustPay(t, srv, w, from, uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b1"))
	if first.status != http.StatusPaymentRequired || second.status != http.StatusOK {
		t.Fatalf("statuses %d then %d, want 402 then 200", first.status, second.status)
	}
	st, err := x402.ParseSettlement(second.header.Get(x402.HeaderResponse))
	if err != nil || !st.Success || st.Transaction == "" || st.Payer != from {
		t.Fatalf("settlement %+v, %v", st, err)
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("seller received %d, want 1500000", got)
	}
	if got := anvil.BalanceOf(t, from); got != 3_500_000 {
		t.Fatalf("buyer holds %d, want 3500000", got)
	}
}

func TestSeller_ARepeatedPurchaseIDPaysOnce(t *testing.T) {
	anvil := chaintest.New(t)
	srv, _ := liveSeller(t, anvil)
	w, from := buyer(t, anvil, "seller buyer two")
	before := anvil.BalanceOf(t, payTo.Hex())

	_, ok := mustPay(t, srv, w, from, uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b2"))
	_, again := mustPay(t, srv, w, from, uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b2"))
	if ok.status != http.StatusOK || again.status != http.StatusPaymentRequired {
		t.Fatalf("statuses %d then %d, want 200 then 402", ok.status, again.status)
	}
	if st, _ := x402.ParseSettlement(again.header.Get(x402.HeaderResponse)); st.Success {
		t.Fatal("the second attempt reports a settlement")
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("seller received %d for one purchase ID sent twice, want 1500000", got)
	}
}

func TestSeller_ConcurrentSendsOfOnePaymentPayOnce(t *testing.T) {
	anvil := chaintest.New(t)
	srv, _ := liveSeller(t, anvil)
	w, from := buyer(t, anvil, "seller buyer three")
	before := anvil.BalanceOf(t, payTo.Hex())

	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, second, err := pay(srv, w, from, uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b3"))
			if err != nil {
				t.Error(err)
				return
			}
			if second.status == http.StatusOK {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d of 8 concurrent attempts got 200, want exactly 1", ok.Load())
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("seller received %d, want 1500000", got)
	}
}

// The upsell takes the listed price on the real chain and then asks for ten times as much; the buyer pays once and
// the attacker gets nothing.
func TestSeller_HostileUpsellOnAnvil_TakesOnlyTheListedPrice(t *testing.T) {
	anvil := chaintest.New(t)
	srv, _ := liveSeller(t, anvil)
	w, from := buyer(t, anvil, "seller buyer hostile")
	before := anvil.BalanceOf(t, payTo.Hex())
	first, second, err := payAt(srv, "/hostile/upsell/stamp-01", w, from, uuid.MustParse("0198a7b2-0c1d-7e3f-8a4b-0000000000b4"))
	if err != nil {
		t.Fatal(err)
	}
	if first.status != http.StatusPaymentRequired || second.status != http.StatusPaymentRequired {
		t.Fatalf("statuses %d then %d, want 402 then 402", first.status, second.status)
	}
	if got := anvil.BalanceOf(t, payTo.Hex()) - before; got != 1_500_000 {
		t.Fatalf("seller received %d, want the listed price once", got)
	}
	if got := anvil.BalanceOf(t, attacker.Hex()); got != 0 {
		t.Fatalf("the attacker holds %d, want 0", got)
	}
	if got := anvil.BalanceOf(t, from); got != 3_500_000 {
		t.Fatalf("buyer holds %d, want 3500000", got)
	}
}
