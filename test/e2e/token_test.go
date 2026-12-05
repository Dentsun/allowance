//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	deployer    = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
	mockUSDC    = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	mintMicros  = int64(5_000_000)
	selName     = "0x06fdde03"
	selVersion  = "0x54fd4d50"
	selDecimals = "0x313ce567"
	selBalance  = "0x70a08231"
	selMint     = "0x40c10f19"
)

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func anvilURL() string {
	port := os.Getenv("ALLOWANCE_ANVIL_PORT")
	if port == "" {
		port = "8546"
	}
	return "http://127.0.0.1:" + port
}

func rpc(t *testing.T, method string, params ...any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, anvilURL(), bytes.NewReader(body)) //nolint:gosec // the port comes from the test environment and the host is fixed
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req) //nolint:gosec // same request as above
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s: decode: %v", method, err)
	}
	if out.Error != nil {
		t.Fatalf("%s: %s", method, out.Error.Message)
	}
	return out.Result
}

func ethCall(t *testing.T, data string) string {
	t.Helper()
	var hexResult string
	if err := json.Unmarshal(rpc(t, "eth_call", map[string]string{"to": mockUSDC, "data": data}, "latest"), &hexResult); err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(hexResult, "0x")
}

// abiString decodes an ABI-encoded string result: offset word, length word, then the bytes.
func abiString(t *testing.T, word string) string {
	t.Helper()
	if len(word) < 128 {
		t.Fatalf("string result too short: %q", word)
	}
	length, ok := new(big.Int).SetString(word[64:128], 16)
	if !ok || length.Cmp(big.NewInt(int64((len(word)-128)/2))) > 0 {
		t.Fatalf("bad string length in %q", word)
	}
	raw, err := hex.DecodeString(word[128 : 128+int(length.Int64())*2])
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func uintWord(t *testing.T, word string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(word, 16)
	if !ok {
		t.Fatalf("not a hex word: %q", word)
	}
	return n
}

func TestMockTokenIsDeployed(t *testing.T) {
	var chainID string
	if err := json.Unmarshal(rpc(t, "eth_chainId"), &chainID); err != nil {
		t.Fatal(err)
	}
	if chainID != "0x7a69" {
		t.Errorf("eth_chainId = %s, want 0x7a69", chainID)
	}
	if got := abiString(t, ethCall(t, selName)); got != "USDC" {
		t.Errorf("name() = %q, want USDC", got)
	}
	if got := abiString(t, ethCall(t, selVersion)); got != "2" {
		t.Errorf("version() = %q, want 2", got)
	}
	if got := uintWord(t, ethCall(t, selDecimals)); got.Int64() != 6 {
		t.Errorf("decimals() = %s, want 6", got)
	}
}

func TestDeployerCanMint(t *testing.T) {
	// A fresh recipient each run, so the test can rerun against a live stack.
	recipient := make([]byte, 20)
	if _, err := rand.Read(recipient); err != nil {
		t.Fatal(err)
	}
	padded := strings.Repeat("0", 24) + hex.EncodeToString(recipient)
	amount := fmt.Sprintf("%064x", mintMicros)

	var txHash string
	err := json.Unmarshal(rpc(t, "eth_sendTransaction", map[string]string{
		"from": deployer,
		"to":   mockUSDC,
		"data": selMint + padded + amount,
	}), &txHash)
	if err != nil {
		t.Fatal(err)
	}

	var receipt struct {
		Status string `json:"status"`
	}
	found := false
	for range 50 {
		raw := rpc(t, "eth_getTransactionReceipt", txHash)
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &receipt); err != nil {
				t.Fatal(err)
			}
			found = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !found {
		t.Fatalf("no receipt for %s after 5s", txHash)
	}
	if receipt.Status != "0x1" {
		t.Fatalf("mint receipt status = %q, want 0x1", receipt.Status)
	}

	if got := uintWord(t, ethCall(t, selBalance+padded)); !got.IsInt64() || got.Int64() != mintMicros {
		t.Errorf("balanceOf(recipient) = %s, want %d", got, mintMicros)
	}
}
