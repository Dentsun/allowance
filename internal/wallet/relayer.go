package wallet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// anvilChainID is the only chain where a relayer may send from the node's unlocked account (ADR 0045).
const anvilChainID = 31337

// Relayer puts a signed transferWithAuthorization on the chain and pays its gas. The authorization binds the
// sender, recipient, amount and nonce under the agent wallet's key, so a relayer can deliver it or drop it but
// never change it.
type Relayer interface {
	// Relay returns once the node has accepted the transaction; it does not wait for it to be mined.
	Relay(ctx context.Context, a Authorization, signature []byte) (common.Hash, error)
	// Mode is "key" or "unlocked", for the start-up log.
	Mode() string
}

// TxSender is the part of an Ethereum client a key-mode relayer needs. *ethclient.Client satisfies it.
type TxSender interface {
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	EstimateGas(ctx context.Context, msg ethereum.CallMsg) (uint64, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) error
}

// RPCCaller is the raw JSON-RPC call an unlocked-mode relayer needs. *rpc.Client satisfies it.
type RPCCaller interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// NewRelayer picks the relayer mode: key mode whenever key is set, Anvil's unlocked account when no key is set on
// chain 31337, and otherwise nil, which means withdrawals are off.
func NewRelayer(node *ethclient.Client, chainID int64, token common.Address, key *ecdsa.PrivateKey) Relayer {
	switch {
	case key != nil:
		return NewKeyRelayer(node, key, chainID, token)
	case chainID == anvilChainID:
		return NewUnlockedRelayer(node.Client(), token)
	default:
		return nil
	}
}

type keyRelayer struct {
	node   TxSender
	key    *ecdsa.PrivateKey
	from   common.Address
	signer types.Signer
	token  common.Address
	// shortcut: one gateway process per relayer key, a second replica would race the nonce; upgrade to a nonce row in Postgres if the gateway ever runs replicated
	mu sync.Mutex
}

// NewKeyRelayer returns a relayer that signs legacy transactions with key and sends them through node.
func NewKeyRelayer(node TxSender, key *ecdsa.PrivateKey, chainID int64, token common.Address) Relayer {
	return &keyRelayer{
		node: node, key: key, from: crypto.PubkeyToAddress(key.PublicKey),
		signer: types.LatestSignerForChainID(big.NewInt(chainID)), token: token,
	}
}

func (r *keyRelayer) Mode() string { return "key" }

func (r *keyRelayer) Relay(ctx context.Context, a Authorization, signature []byte) (common.Hash, error) {
	data, err := PackTransferWithAuthorization(a, signature)
	if err != nil {
		return common.Hash{}, err
	}
	// A spent nonce, an expired window or a relayer with no gas money all fail here, before anything is sent.
	gas, err := r.node.EstimateGas(ctx, ethereum.CallMsg{From: r.from, To: &r.token, Data: data})
	if err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: estimate gas: %w", withoutURL(err))
	}
	price, err := r.node.SuggestGasPrice(ctx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: gas price: %w", withoutURL(err))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	nonce, err := r.node.PendingNonceAt(ctx, r.from)
	if err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: read nonce: %w", withoutURL(err))
	}
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: price, Gas: gas, To: &r.token, Data: data}), r.signer, r.key)
	if err != nil {
		return common.Hash{}, errors.New("wallet: relay: sign the transaction")
	}
	if err := r.node.SendTransaction(ctx, tx); err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: send: %w", withoutURL(err))
	}
	return tx.Hash(), nil
}

type unlockedRelayer struct {
	node  RPCCaller
	token common.Address
}

// NewUnlockedRelayer returns a relayer that sends from the node's first unlocked account by eth_sendTransaction,
// for Anvil only: the node holds the key and pays the gas.
func NewUnlockedRelayer(node RPCCaller, token common.Address) Relayer {
	return &unlockedRelayer{node: node, token: token}
}

func (r *unlockedRelayer) Mode() string { return "unlocked" }

func (r *unlockedRelayer) Relay(ctx context.Context, a Authorization, signature []byte) (common.Hash, error) {
	data, err := PackTransferWithAuthorization(a, signature)
	if err != nil {
		return common.Hash{}, err
	}
	var accounts []common.Address
	if err := r.node.CallContext(ctx, &accounts, "eth_accounts"); err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: list accounts: %w", withoutURL(err))
	}
	if len(accounts) == 0 {
		return common.Hash{}, errors.New("wallet: relay: the node has no unlocked account")
	}
	var hash common.Hash
	tx := map[string]any{"from": accounts[0].Hex(), "to": r.token.Hex(), "data": hexutil.Bytes(data)}
	if err := r.node.CallContext(ctx, &hash, "eth_sendTransaction", tx); err != nil {
		return common.Hash{}, fmt.Errorf("wallet: relay: send: %w", withoutURL(err))
	}
	return hash, nil
}
