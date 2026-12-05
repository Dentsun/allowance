// Package devchain funds agent wallets on the local Anvil chain, for demos and end-to-end tests. It relies on
// two things only a local chain gives: an unlocked first account and a token with an open mint.
package devchain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	// LocalRPCURL is where `make up` publishes Anvil.
	LocalRPCURL = "http://127.0.0.1:8546"
	// LocalMockUSDC is where the Compose deploy step puts the mock token (the deployer's first contract).
	LocalMockUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
)

var mintSelector = crypto.Keccak256([]byte("mint(address,uint256)"))[:4]

const (
	receiptPolls = 20
	receiptEvery = 100 * time.Millisecond
)

// Mint creates micros of the token at to. It returns once the transaction is mined with status 1, so the balance is
// readable as soon as it returns. The node's own error text is kept: on a local dev chain it holds no secret.
func Mint(ctx context.Context, rpcURL, token, to string, micros int64) error {
	if !common.IsHexAddress(token) || !common.IsHexAddress(to) || micros < 1 {
		return errors.New("devchain: mint needs a token address, a recipient address and a positive amount")
	}
	node, err := rpc.DialContext(ctx, rpcURL)
	if err != nil {
		return errors.New("devchain: the chain RPC URL is not usable")
	}
	defer node.Close()
	var accounts []common.Address
	if err := node.CallContext(ctx, &accounts, "eth_accounts"); err != nil || len(accounts) == 0 {
		return errors.New("devchain: the node has no unlocked account to mint from")
	}
	data := append(append(append([]byte{}, mintSelector...), common.LeftPadBytes(common.HexToAddress(to).Bytes(), 32)...), common.LeftPadBytes(big.NewInt(micros).Bytes(), 32)...)
	var hash common.Hash
	tx := map[string]any{"from": accounts[0].Hex(), "to": common.HexToAddress(token).Hex(), "data": hexutil.Bytes(data)}
	if err := node.CallContext(ctx, &hash, "eth_sendTransaction", tx); err != nil {
		return fmt.Errorf("devchain: the node refused the mint: %w", err)
	}
	return waitMined(ctx, node, hash)
}

func waitMined(ctx context.Context, node *rpc.Client, hash common.Hash) error {
	for range receiptPolls {
		var receipt *struct{ Status hexutil.Uint64 }
		if err := node.CallContext(ctx, &receipt, "eth_getTransactionReceipt", hash); err != nil {
			return fmt.Errorf("devchain: read the mint receipt: %w", err)
		}
		if receipt != nil {
			if receipt.Status != 1 {
				return errors.New("devchain: the mint transaction reverted")
			}
			return nil
		}
		select {
		case <-time.After(receiptEvery):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("devchain: the mint transaction was not mined in time")
}
