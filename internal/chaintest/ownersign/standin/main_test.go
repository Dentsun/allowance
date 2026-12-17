package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/wallet"
)

// The stand-in wallet's key signs the gateway's typed data so the signature recovers to the address it printed.
func TestStandin_NewThenSignRecoversTheAddress(t *testing.T) {
	var made bytes.Buffer
	if err := run([]string{"new"}, nil, &made); err != nil {
		t.Fatal(err)
	}
	var wallet0 struct{ Key, Address string }
	if err := json.Unmarshal(made.Bytes(), &wallet0); err != nil {
		t.Fatal(err)
	}
	dom := wallet.Domain{Name: "USDC", Version: "2", ChainID: 31337, Contract: common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")}
	a := wallet.NewAuthorization(common.HexToAddress(wallet0.Address), common.HexToAddress("0x70997970C51812dc3A010C7d01b50e0d17dc79C8"), 1_500_000, uuid.New())
	a.ValidBefore = 1_765_000_300
	td, err := json.Marshal(dom.TypedData(a))
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"key": wallet0.Key, "typed_data": json.RawMessage(td)})
	var signed bytes.Buffer
	if err := run([]string{"sign"}, bytes.NewReader(in), &signed); err != nil {
		t.Fatal(err)
	}
	sig, err := hexutil.Decode(strings.TrimSpace(signed.String()))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := dom.Verify(a, sig); !ok {
		t.Errorf("the signature does not recover to %s", wallet0.Address)
	}
	if _, err := crypto.HexToECDSA(wallet0.Key[2:]); err != nil {
		t.Errorf("the printed key is not a private key: %v", err)
	}
}

func TestStandin_RefusesAnUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"fund", "x"}, {"steal"}, {"new", "a", "b", "c", "d"}} {
		if err := run(args, nil, &bytes.Buffer{}); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}
