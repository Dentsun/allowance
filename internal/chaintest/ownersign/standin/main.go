// Command standin is the Go half of the stand-in browser wallet the page tests inject (e2e/ui, ADR 0101). It makes a
// throwaway key, signs typed data with it as eth_signTypedData_v4 does, funds its address on the local chain and has an
// agent pay a seller. It is for the local Compose stack only and is never given a real key; keys come and go on stdin
// and stdout, never in arguments.
//
//	standin new                          prints {"key","address"} for a new key
//	standin sign                         reads {"key","typed_data"}, prints the signature
//	standin fund RPC_URL ADDRESS MICROS  mints the local mock USDC to ADDRESS
//	standin pay MCP_URL SELLER_URL       reads {"agent_key"}, calls pay_x402 once, prints its result
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Dentsun/allowance/internal/chaintest/ownersign"
	"github.com/Dentsun/allowance/internal/devchain"
	"github.com/Dentsun/allowance/internal/mcpclient"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "standin:", err)
		os.Exit(1)
	}
}

type input struct {
	Key       string          `json:"key"`
	TypedData json.RawMessage `json:"typed_data"`
	AgentKey  string          `json:"agent_key"`
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	var a [4]string // the command and up to three arguments
	if n := copy(a[:], args); n == 0 || n < len(args) {
		return errors.New("usage: standin new | sign | fund RPC_URL ADDRESS MICROS | pay MCP_URL SELLER_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	switch {
	case a[0] == "new" && len(args) == 1:
		key, err := crypto.GenerateKey()
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(map[string]string{"key": hexutil.Encode(crypto.FromECDSA(key)), "address": crypto.PubkeyToAddress(key.PublicKey).Hex()})
	case a[0] == "sign" && len(args) == 1:
		var in input
		if err := json.NewDecoder(stdin).Decode(&in); err != nil {
			return err
		}
		key, err := crypto.HexToECDSA(strings.TrimPrefix(in.Key, "0x"))
		if err != nil {
			return errors.New("the key is not a hex private key")
		}
		sig, err := ownersign.SignTypedData(key, in.TypedData)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, sig)
		return err
	case a[0] == "fund" && len(args) == 4:
		micros, err := strconv.ParseInt(a[3], 10, 64)
		if err != nil {
			return err
		}
		return devchain.Mint(ctx, a[1], devchain.LocalMockUSDC, a[2], micros)
	case a[0] == "pay" && len(args) == 3:
		var in input
		if err := json.NewDecoder(stdin).Decode(&in); err != nil {
			return err
		}
		s, err := mcpclient.Connect(ctx, a[1], in.AgentKey, 30*time.Second)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		res, err := s.CallTool(ctx, &sdk.CallToolParams{Name: "pay_x402", Arguments: map[string]any{"url": a[2], "request_id": "ui-" + uuid.NewString()}})
		if err != nil {
			return err
		}
		if res.IsError {
			return errors.New("pay_x402: " + mcpclient.Text(res))
		}
		return json.NewEncoder(stdout).Encode(res.StructuredContent)
	}
	return fmt.Errorf("unknown command %q or wrong arguments", a[0])
}
