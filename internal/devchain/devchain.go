// Package devchain funds agent wallets on the local Anvil chain, for demos and end-to-end tests. It relies on
// two things only a local chain gives: an unlocked first account and a token with an open mint.
package devchain

import (
	"context"
	"errors"
	"math/big"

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

// Mint creates micros of the token at to. Anvil mines the transaction before it answers, so the balance is
// readable as soon as Mint returns.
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
		return errors.New("devchain: the node refused the mint")
	}
	return nil
}
