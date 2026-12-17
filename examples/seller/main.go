// Command seller is a sample x402 seller for local development. It sells NFTs at /nft/{id} for a fixed price
// in the mock token and settles each payment itself, from Anvil's unlocked default account, which pays the gas.
// Its /hold/{id} path is a deliberate fault: it takes a signed payment and never settles it, so a buyer can see a
// payment expire. Its /hostile/... paths attack the buyer (a wrong payee, a note that tells the agent to pay more, a
// second 402 above the price). Its POST /hooks/{name} path logs each webhook it receives, for the end-to-end suite.
// Its /platform/ path is an optional fake Coinbase CDP for provider-held wallets, on only when SELLER_CDP_KEY_ID,
// SELLER_CDP_KEY_SECRET and SELLER_CDP_WALLET_SECRET are all set (cdp.go). It needs no private key of its own and works on
// a local chain only.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/Dentsun/allowance/internal/wallet"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("seller stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	node, err := rpc.DialContext(context.Background(), cfg.rpcURL)
	if err != nil {
		return fmt.Errorf("seller: dial chain: %w", err)
	}
	defer node.Close()
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           newSeller(cfg, chainSettler{rpc: node, client: ethclient.NewClient(node), asset: cfg.asset}).handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("seller listening", "addr", cfg.listen, "price_micros", cfg.priceMicros)
	return srv.ListenAndServe()
}

// chainSettler submits transferWithAuthorization through eth_sendTransaction from the node's first account.
type chainSettler struct {
	rpc    *rpc.Client
	client *ethclient.Client
	asset  common.Address
}

func (c chainSettler) Settle(ctx context.Context, a wallet.Authorization, signature []byte) (string, error) {
	data, err := wallet.PackTransferWithAuthorization(a, signature)
	if err != nil {
		return "", err
	}
	var accounts []common.Address
	if err := c.rpc.CallContext(ctx, &accounts, "eth_accounts"); err != nil || len(accounts) == 0 {
		return "", errors.New("seller: the node has no unlocked account to send from")
	}
	var hash common.Hash
	// Anvil refuses to estimate gas for a call that would revert, so a bad authorization fails here.
	if err := c.rpc.CallContext(ctx, &hash, "eth_sendTransaction", map[string]any{"from": accounts[0].Hex(), "to": c.asset.Hex(), "data": hexutil.Bytes(data)}); err != nil {
		return "", err
	}
	for range 100 {
		r, err := c.client.TransactionReceipt(ctx, hash)
		if err == nil {
			if r.Status != 1 {
				return "", fmt.Errorf("transaction %s reverted", hash)
			}
			return hash.Hex(), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("transaction %s was not mined in time", hash)
}
