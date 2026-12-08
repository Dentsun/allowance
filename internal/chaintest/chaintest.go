//go:build integration

// Package chaintest runs a throwaway Anvil with MockUSDC deployed, shared by every test in one test binary.
package chaintest

import (
	"context"
	"fmt"
	"math/big"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	// Keep equal to the image in deploy/compose/compose.yml.
	foundryImage = "ghcr.io/foundry-rs/foundry:v1.10.1"
	// ChainID is Anvil's default.
	ChainID = int64(31337)
	// Deployer is Anvil's unlocked account 0: it deploys the token and, in tests, sends the transactions a seller would.
	Deployer = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
)

// Token is where the first deployment from Deployer lands on a fresh Anvil.
var Token = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")

var helperABI = func() abi.ABI {
	a, err := abi.JSON(strings.NewReader(`[
 {"type":"function","name":"mint","inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[]},
 {"type":"function","name":"balanceOf","inputs":[{"name":"owner","type":"address"}],"outputs":[{"type":"uint256"}]},
 {"type":"function","name":"authorizationState","inputs":[{"name":"authorizer","type":"address"},{"name":"nonce","type":"bytes32"}],"outputs":[{"type":"bool"}]}
]`))
	if err != nil {
		panic(err)
	}
	return a
}()

var (
	startOnce sync.Once
	startErr  error
	rpcURL    string
)

func start() {
	ctx := context.Background()
	_, thisFile, _, _ := runtime.Caller(0) //nolint:dogsled // only the file name is needed
	contracts := filepath.Join(filepath.Dir(thisFile), "..", "..", "contracts")
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        foundryImage,
			Entrypoint:   []string{"anvil"},
			Cmd:          []string{"--host", "0.0.0.0", "--chain-id", fmt.Sprint(ChainID)},
			ExposedPorts: []string{"8545/tcp"},
			Files: []testcontainers.ContainerFile{
				{HostFilePath: filepath.Join(contracts, "foundry.toml"), ContainerFilePath: "/tmp/contracts/foundry.toml", FileMode: 0o644},
				{HostFilePath: filepath.Join(contracts, "src", "MockUSDC.sol"), ContainerFilePath: "/tmp/contracts/src/MockUSDC.sol", FileMode: 0o644},
			},
			WaitingFor: wait.ForLog("Listening on").WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		startErr = err
		return
	}
	// The copied directory belongs to root, so the build output goes to /tmp. forge downloads solc on first use.
	deploy := "cd /tmp/contracts && FOUNDRY_OUT=/tmp/out FOUNDRY_CACHE_PATH=/tmp/cache forge create src/MockUSDC.sol:MockUSDC" +
		" --rpc-url http://127.0.0.1:8545 --unlocked --from " + Deployer + " --broadcast"
	code, out, err := ctr.Exec(ctx, []string{"/bin/sh", "-c", deploy}, tcexec.Multiplexed())
	if err != nil {
		startErr = err
		return
	}
	if code != 0 {
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for n, _ := out.Read(buf); n > 0; n, _ = out.Read(buf) {
			b.Write(buf[:n])
		}
		startErr = fmt.Errorf("forge create exited %d: %s", code, b.String())
		return
	}
	rpcURL, err = ctr.PortEndpoint(ctx, "8545/tcp", "http")
	if err != nil {
		startErr = err
	}
}

// Chain is a handle on the shared Anvil.
type Chain struct {
	RPC    *rpc.Client
	Client *ethclient.Client
	// URL is the node's RPC endpoint, for code under test that dials the chain itself.
	URL string
}

// New starts the shared Anvil on first use and returns a handle with its own connection.
func New(t *testing.T) *Chain {
	t.Helper()
	startOnce.Do(start)
	if startErr != nil {
		t.Fatalf("start test chain: %v", startErr)
	}
	r, err := rpc.DialContext(context.Background(), rpcURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	c := &Chain{RPC: r, Client: ethclient.NewClient(r), URL: rpcURL}
	if code, err := c.Client.CodeAt(context.Background(), Token, nil); err != nil || len(code) == 0 {
		t.Fatalf("no MockUSDC at %s after deploying: %v", Token, err)
	}
	return c
}

// Send sends a transaction from Deployer through eth_sendTransaction and waits for it to be mined. A revert
// is an error: Anvil refuses to estimate gas for a call that would fail.
func (c *Chain) Send(ctx context.Context, to common.Address, data []byte) (common.Hash, error) {
	var hash common.Hash
	err := c.RPC.CallContext(ctx, &hash, "eth_sendTransaction", map[string]any{"from": Deployer, "to": to.Hex(), "data": hexutil.Bytes(data)})
	if err != nil {
		return common.Hash{}, err
	}
	for range 50 {
		r, err := c.Client.TransactionReceipt(ctx, hash)
		if err == nil {
			if r.Status != 1 {
				return hash, fmt.Errorf("transaction %s reverted", hash)
			}
			return hash, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return hash, fmt.Errorf("transaction %s was not mined", hash)
}

// Mint gives an address micros of the token; the mock's mint is open.
func (c *Chain) Mint(t *testing.T, to string, micros int64) {
	t.Helper()
	data, err := helperABI.Pack("mint", common.HexToAddress(to), big.NewInt(micros))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(context.Background(), Token, data); err != nil {
		t.Fatalf("mint: %v", err)
	}
}

// SetBalance sets an address's ETH balance in wei, so a key made in a test can pay gas.
func (c *Chain) SetBalance(t *testing.T, addr string, wei *big.Int) {
	t.Helper()
	if err := c.RPC.CallContext(context.Background(), nil, "anvil_setBalance", common.HexToAddress(addr), hexutil.EncodeBig(wei)); err != nil {
		t.Fatalf("set balance: %v", err)
	}
}

// BalanceOf reads a token balance straight from the chain, bypassing the wallet's cache.
func (c *Chain) BalanceOf(t *testing.T, addr string) int64 {
	t.Helper()
	data, _ := helperABI.Pack("balanceOf", common.HexToAddress(addr))
	var res hexutil.Bytes
	err := c.RPC.CallContext(context.Background(), &res, "eth_call", map[string]any{"to": Token.Hex(), "data": hexutil.Bytes(data)}, "latest")
	if err != nil {
		t.Fatal(err)
	}
	var bal *big.Int
	if err := helperABI.UnpackIntoInterface(&bal, "balanceOf", res); err != nil {
		t.Fatal(err)
	}
	return bal.Int64()
}

// NonceUsed asks the token whether an authorization nonce has been spent.
func (c *Chain) NonceUsed(t *testing.T, from string, nonce [32]byte) bool {
	t.Helper()
	data, _ := helperABI.Pack("authorizationState", common.HexToAddress(from), nonce)
	var res hexutil.Bytes
	if err := c.RPC.CallContext(context.Background(), &res, "eth_call", map[string]any{"to": Token.Hex(), "data": hexutil.Bytes(data)}, "latest"); err != nil {
		t.Fatal(err)
	}
	var used bool
	if err := helperABI.UnpackIntoInterface(&used, "authorizationState", res); err != nil {
		t.Fatal(err)
	}
	return used
}
