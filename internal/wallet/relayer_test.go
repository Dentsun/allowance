package wallet_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/Dentsun/allowance/internal/wallet"
)

func TestNewRelayer_PicksMode(t *testing.T) {
	// DialHTTP does not connect, so no node needs to listen here.
	node, err := rpc.DialHTTP("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	client := ethclient.NewClient(node)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	token := common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")

	cases := []struct {
		name    string
		chainID int64
		withKey bool
		want    string // empty means withdrawals are off
	}{
		{"key on Anvil", 31337, true, "key"},
		{"key on Base Sepolia", 84532, true, "key"},
		{"no key on Anvil", 31337, false, "unlocked"},
		{"no key on Base Sepolia", 84532, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := key
			if !c.withKey {
				k = nil
			}
			r := wallet.NewRelayer(client, c.chainID, token, k)
			switch {
			case c.want == "" && r != nil:
				t.Fatalf("mode %q, want withdrawals off (nil)", r.Mode())
			case c.want != "" && r == nil:
				t.Fatalf("nil relayer, want %q", c.want)
			case c.want != "" && r.Mode() != c.want:
				t.Fatalf("mode %q, want %q", r.Mode(), c.want)
			}
		})
	}
}
