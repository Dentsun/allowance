package devchain

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// node answers the two calls Mint makes and records the transaction it was asked to send.
func node(t *testing.T, sent *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		switch req.Method {
		case "eth_accounts":
			result = []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"}
		case "eth_sendTransaction":
			*sent = req.Params[0].(map[string]any)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
}

func TestMint_SendsMintFromTheUnlockedAccount(t *testing.T) {
	var sent map[string]any
	srv := node(t, &sent)
	defer srv.Close()

	err := Mint(context.Background(), srv.URL, "0x5FbDB2315678afecb367f032d93F642f64180aa3", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", 5_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// mint(address,uint256) is 0x40c10f19; the address is left-padded to 32 bytes and 5 USDC is 0x4c4b40.
	want := "0x40c10f19" + strings.Repeat("0", 24) + "70997970c51812dc3a010c7d01b50e0d17dc79c8" + strings.Repeat("0", 58) + "4c4b40"
	if sent["data"] != want || !strings.EqualFold(sent["to"].(string), "0x5FbDB2315678afecb367f032d93F642f64180aa3") || !strings.EqualFold(sent["from"].(string), "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266") {
		t.Fatalf("sent %v, want data %s", sent, want)
	}
}

func TestMint_RefusesBadInput(t *testing.T) {
	for name, c := range map[string]struct {
		token, to string
		micros    int64
	}{
		"a token that is not an address": {"nope", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", 1},
		"a recipient that is not one":    {"0x5FbDB2315678afecb367f032d93F642f64180aa3", "nope", 1},
		"zero":                           {"0x5FbDB2315678afecb367f032d93F642f64180aa3", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", 0},
	} {
		if err := Mint(context.Background(), "http://127.0.0.1:1", c.token, c.to, c.micros); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
