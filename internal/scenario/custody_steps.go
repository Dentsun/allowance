package scenario

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/chaintest/ownersign"
	"github.com/Dentsun/allowance/internal/ownerclient"
	"github.com/Dentsun/allowance/internal/wallet"
)

// withdrawTo is where a withdraw step asks for money to go: Anvil's account 2, a public address, in the checksum form
// the gateway requires.
const withdrawTo = "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"

// signedLine is the sample seller's log line for each signature its fake custody provider makes. It names the account and
// nothing else (examples/seller/cdp.go).
const signedLine = "cdp fake signed"

// refusal turns the result of an owner call into the step's result: with nothing expected it is the error as it came;
// with a reason expected the gateway must have refused with exactly that reason. Neither text holds a signature: the
// owner client's error leaves the gateway's message out.
func refusal(err error, want string) error {
	if want == "" {
		return err
	}
	var refused *ownerclient.Error
	switch {
	case err == nil:
		return fmt.Errorf("the gateway accepted it, want it refused with %s", want)
	case !errors.As(err, &refused):
		return err
	case refused.Reason != want:
		return fmt.Errorf("the gateway refused it with %q, want %q", refused.Reason, want)
	}
	return nil
}

func (x *run) agentSpec(id string) Agent {
	for _, a := range x.sc.Agents {
		if a.ID == id {
			return a
		}
	}
	return Agent{}
}

// signAndConfirm does what an owner's wallet does for a waiting purchase of an owner-held agent: it reads the payment as
// typed data, signs it with the agent's test key (or, with wrongKey, a fresh one that is not the wallet's) and confirms
// with the signature and the expiry the gateway put in the data. Both keys and every signature go to the secret scan.
func (x *run) signAndConfirm(ctx context.Context, agent string, id uuid.UUID, wrongKey bool) error {
	key := x.ownerKeys[agent]
	if key == nil {
		return fmt.Errorf("agent %s is not owner-held: sign_confirm needs custody: owner, whose test key signs", agent)
	}
	raw, err := x.owner.PurchasePayment(ctx, id)
	if err != nil {
		return err
	}
	var td wallet.TypedData
	if err := json.Unmarshal(raw, &td); err != nil {
		return errors.New("the payment the gateway gave is not typed data")
	}
	validBefore, err := strconv.ParseInt(td.Message.ValidBefore, 10, 64)
	if err != nil {
		return errors.New("the payment the gateway gave has no validBefore")
	}
	if wrongKey {
		if key, err = crypto.GenerateKey(); err != nil {
			return err
		}
		x.Evidence.secret("other test key", hex.EncodeToString(crypto.FromECDSA(key)))
	}
	sig, err := ownersign.SignTypedData(key, raw)
	if err != nil {
		return errors.New("could not sign the payment")
	}
	x.Evidence.secret("owner signature", sig)
	_, err = x.owner.ConfirmSignedPurchase(ctx, id, api.OwnerSignature{Signature: sig, ValidBefore: validBefore})
	return err
}

// withdraw asks for the amount out of the agent's wallet, and checks a refusal the step expects.
func (x *run) withdraw(ctx context.Context, agent string, o OwnerAction) error {
	_, err := x.owner.Withdraw(ctx, x.agents[agent], uuid.NewString(), api.WithdrawalCreate{Amount: o.Withdraw, ToAddress: withdrawTo})
	return refusal(err, o.Refused)
}

// providerStep waits until the fake custody provider's signatures for the agent's wallet number exactly p.Signs, counted
// from the sample seller's log. More than that fails at once; fewer is waited for, because the log can trail the call.
func (x *run) providerStep(ctx context.Context, agent string, p ProviderCheck) error {
	switch {
	case x.Logs == nil:
		return errors.New("a provider step needs the runner's Logs")
	case x.agentSpec(agent).Custody != string(api.WalletCustodyProvider):
		return fmt.Errorf("agent %s is not provider-held: a provider step counts the custody provider's signatures for an agent with custody: provider", agent)
	}
	within := checkWithin
	if p.Within != "" {
		within, _ = time.ParseDuration(p.Within) // Parse checked it
	}
	deadline := time.Now().Add(within)
	for {
		logs, err := x.Logs.Logs(ctx, sellerService)
		if err != nil {
			return err
		}
		got := countSigned(logs, x.wallets[agent])
		if got == *p.Signs {
			return nil
		}
		if got > *p.Signs || time.Now().After(deadline) {
			return fmt.Errorf("%d signatures from the custody provider for agent %s's wallet, want %d", got, agent, *p.Signs)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(checkEvery):
		}
	}
}

// countSigned counts the log's signature lines for the wallet address, in any letter case.
func countSigned(logs, address string) int {
	n := 0
	for line := range strings.SplitSeq(logs, "\n") {
		var l struct{ Msg, Address string }
		if json.Unmarshal([]byte(line), &l) == nil && l.Msg == signedLine && strings.EqualFold(l.Address, address) {
			n++
		}
	}
	return n
}
