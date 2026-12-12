// Package devchaintest is a JSON-RPC node that answers the calls devchain.Mint makes, for tests of Mint and of its callers.
package devchaintest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Node records every transaction it is asked to send. Set the fields before the first call.
type Node struct {
	*httptest.Server
	// ReceiptStatus is the status of every receipt: "0x1" unless a test changes it.
	ReceiptStatus string
	// RefuseSend makes eth_sendTransaction fail the way a node with no gas does.
	RefuseSend bool
	// ReceiptNulls is how many receipt reads answer null before the real one.
	ReceiptNulls int

	mu   sync.Mutex
	sent []map[string]any
}

// New starts a node that is closed when the test ends.
func New(t *testing.T) *Node {
	t.Helper()
	n := &Node{ReceiptStatus: "0x1"}
	n.Server = httptest.NewServer(http.HandlerFunc(n.serve(t)))
	t.Cleanup(n.Close)
	return n
}

// Sent is the transactions the node was asked to send, in order.
func (n *Node) Sent() []map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]map[string]any(nil), n.sent...)
}

func (n *Node) serve(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
		}
		result := any("0x" + strings.Repeat("ab", 32))
		n.mu.Lock()
		defer n.mu.Unlock()
		switch req.Method {
		case "eth_accounts":
			result = []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"}
		case "eth_sendTransaction":
			n.sent = append(n.sent, req.Params[0].(map[string]any))
			if n.RefuseSend {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "insufficient funds for gas"}})
				return
			}
		case "eth_getTransactionReceipt":
			result = map[string]any{"status": n.ReceiptStatus}
			if n.ReceiptNulls > 0 {
				n.ReceiptNulls--
				result = nil
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
}
