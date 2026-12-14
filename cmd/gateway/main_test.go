package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
	"github.com/Dentsun/allowance/internal/wallet"
)

type stubChain struct{ err error }

func (s stubChain) CheckChainID(context.Context) error { return s.err }

// B23: a node on another chain than ALLOWANCE_CHAIN_ID stops the gateway; a node that cannot be reached does not.
func TestCheckNodeChain_B23(t *testing.T) {
	wrong := fmt.Errorf("%w: node is on chain 1, configured chain is 84532", wallet.ErrWrongChain)
	if err := checkNodeChain(context.Background(), stubChain{}); err != nil {
		t.Errorf("a match: %v, want none", err)
	}
	if err := checkNodeChain(context.Background(), stubChain{err: wrong}); err == nil || !strings.Contains(err.Error(), "chain 1") || !strings.Contains(err.Error(), "84532") {
		t.Errorf("a mismatch: %v, want an error naming both chain IDs", err)
	}
	if err := checkNodeChain(context.Background(), stubChain{err: errors.New("connection refused")}); err != nil {
		t.Errorf("an unreachable node: %v, want a warning and no error", err)
	}
}

// downBackend is a node that cannot be reached: its error repeats the URL, which may hold a provider key.
type downBackend struct{}

func (downBackend) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return nil, errUnreachable
}

func (downBackend) ChainID(context.Context) (*big.Int, error) { return nil, errUnreachable }

var errUnreachable = &url.Error{Op: "Post", URL: "https://rpc.example/v2/provider-key-123", Err: errors.New("connection refused")}

// B23: a node that cannot be reached is a logged warning, and the warning never holds the RPC URL.
func TestCheckNodeChain_B23_UnreachableWarns(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	chain := wallet.NewChain(downBackend{}, 84532, common.Address{1}, clock.System{}, nil)
	if err := checkNodeChain(context.Background(), chain); err != nil {
		t.Fatalf("an unreachable node: %v, want none", err)
	}
	out := logs.String()
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, "could not be reached") {
		t.Errorf("no warning logged: %q", out)
	}
	if strings.Contains(out, "provider-key-123") || strings.Contains(out, "rpc.example") {
		t.Errorf("the warning holds the RPC URL: %q", out)
	}
}

// B22: the issuer on offer comes from the configuration; a name with no adapter stops the gateway.
func TestOfferedIssuer(t *testing.T) {
	name, _, err := offeredIssuer(config.Config{}, issuerKinds)
	if name != "" || err != nil {
		t.Errorf("no issuer: %q, %v; want none", name, err)
	}
	name, kind, err := offeredIssuer(config.Config{Issuers: map[string]string{drizzle.Name: "https://issuer.example"}}, issuerKinds)
	if name != drizzle.Name || err != nil || kind.Label != "Drizzle" || !kind.Test || kind.New == nil {
		t.Errorf("drizzle: %q, %+v, %v", name, kind, err)
	}
	for _, unknown := range []string{"other", "drizzle_prod"} {
		_, _, err = offeredIssuer(config.Config{Issuers: map[string]string{unknown: "https://other.example"}}, issuerKinds)
		if err == nil || !strings.Contains(err.Error(), unknown) {
			t.Errorf("an unknown adapter %q: %v; want an error naming it", unknown, err)
		}
	}
}

// B23: a card source that moves real money needs "card" in ALLOWANCE_REAL_MONEY, and "card" with nothing real to name is
// a mistake.
func TestCardMoney_B23(t *testing.T) {
	live := issuerKind{Label: "Bank", Test: false}
	test := issuerKind{Label: "Drizzle", Test: true}
	card := config.Config{RealMoney: map[string]bool{"card": true}}
	for name, tc := range map[string]struct {
		cfg     config.Config
		offered string
		kind    issuerKind
		wantErr string
	}{
		"real issuer without card":  {cfg: config.Config{}, offered: "bank", kind: live, wantErr: "moves real money; set ALLOWANCE_REAL_MONEY=card"},
		"real issuer with card":     {cfg: card, offered: "bank", kind: live},
		"card with only a test one": {cfg: card, offered: "drizzle", kind: test, wantErr: "no issuer that moves real money is configured"},
		"card with no issuer":       {cfg: card, wantErr: "no issuer that moves real money is configured"},
		"test issuer without card":  {cfg: config.Config{}, offered: "drizzle", kind: test},
		"nothing at all":            {cfg: config.Config{}},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkCardMoney(tc.cfg, tc.offered, tc.kind)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("checkCardMoney = %v, want none", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("checkCardMoney = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

// B25: a confirmed purchase's payment is a job. Wait waits for the one that runs, and once Wait has begun none starts.
func TestJobTracker_B25_RefusesJobsOnceWaitBegins(t *testing.T) {
	var jobs jobTracker
	release := make(chan struct{})
	ran := make(chan struct{})
	if !jobs.Go(func() { close(ran); <-release }) {
		t.Fatal("a job was refused before Wait")
	}
	<-ran
	waited := make(chan struct{})
	go func() { jobs.Wait(); close(waited) }()
	for !func() bool { jobs.mu.Lock(); defer jobs.mu.Unlock(); return jobs.closed }() {
		time.Sleep(time.Millisecond)
	}
	started := false
	if jobs.Go(func() { started = true }) || started {
		t.Fatal("a job started after Wait began")
	}
	select {
	case <-waited:
		t.Fatal("Wait returned with a job still running")
	default:
	}
	close(release)
	<-waited
}
