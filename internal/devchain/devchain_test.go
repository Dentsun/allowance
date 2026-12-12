package devchain

import (
	"context"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/devchain/devchaintest"
)

func TestMint_SendsMintFromTheUnlockedAccount(t *testing.T) {
	srv := devchaintest.New(t)

	err := Mint(context.Background(), srv.URL, "0x5FbDB2315678afecb367f032d93F642f64180aa3", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", 5_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// mint(address,uint256) is 0x40c10f19; the address is left-padded to 32 bytes and 5 USDC is 0x4c4b40.
	want := "0x40c10f19" + strings.Repeat("0", 24) + "70997970c51812dc3a010c7d01b50e0d17dc79c8" + strings.Repeat("0", 58) + "4c4b40"
	sent := srv.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %v, want one transaction", sent)
	}
	if sent[0]["data"] != want || !strings.EqualFold(sent[0]["to"].(string), "0x5FbDB2315678afecb367f032d93F642f64180aa3") || !strings.EqualFold(sent[0]["from"].(string), "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266") {
		t.Fatalf("sent %v, want data %s", sent[0], want)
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

const (
	mockUSDC = "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	someone  = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
)

func TestMint_ARevertedTransactionIsAnError(t *testing.T) {
	srv := devchaintest.New(t)
	srv.ReceiptStatus = "0x0"
	if err := Mint(context.Background(), srv.URL, mockUSDC, someone, 1); err == nil || !strings.Contains(err.Error(), "reverted") {
		t.Fatalf("error = %v, want one saying the mint reverted", err)
	}
}

func TestMint_WaitsForTheReceipt(t *testing.T) {
	srv := devchaintest.New(t)
	srv.ReceiptNulls = 2
	if err := Mint(context.Background(), srv.URL, mockUSDC, someone, 1); err != nil {
		t.Fatal(err)
	}
}

func TestMint_KeepsTheNodesReasonWhenItRefuses(t *testing.T) {
	srv := devchaintest.New(t)
	srv.RefuseSend = true
	if err := Mint(context.Background(), srv.URL, mockUSDC, someone, 1); err == nil || !strings.Contains(err.Error(), "insufficient funds for gas") {
		t.Fatalf("error = %v, want the node's reason in it", err)
	}
}
