//go:build integration

package purchases_test

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Dentsun/allowance/internal/chaintest"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
)

// guardRig is a non-local Service with no trusted seller host, whose guarded client resolves the given names to the
// given addresses, and a listener on 127.0.0.1 that counts every connection it is offered.
type guardRig struct {
	*rig
	svc      *purchases.Service
	agent    db.Agent
	port     string
	accepted *atomic.Int32
}

func newGuardRig(t *testing.T, names map[string]string) *guardRig {
	t.Helper()
	r := newRig(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	svc := purchases.NewService(r.pool, r.clk, r.budget, r.chain, r.sealer, testKey, purchases.Settings{ChainID: chaintest.ChainID, Token: chaintest.Token})
	svc.ResolveSellerHosts(names)
	return &guardRig{rig: r, svc: svc, agent: r.agent(agentOpts{anySeller: true}), port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), accepted: &accepted}
}

// both pays at host through pay_x402 and pay_checkout and returns the two results.
func (g *guardRig) both(host string) []purchases.Result {
	g.t.Helper()
	origin := "https://" + net.JoinHostPort(host, g.port)
	paid, err := g.svc.Pay(context.Background(), g.agent, purchases.Input{URL: origin + "/nft/1", RequestID: "guard-" + host})
	if err != nil {
		g.t.Fatalf("Pay(%s): %v", host, err)
	}
	checked, err := g.svc.Checkout(context.Background(), g.agent, purchases.CheckoutInput{ShopURL: origin, SessionID: "cs_guard"})
	if err != nil {
		g.t.Fatalf("Checkout(%s): %v", host, err)
	}
	return []purchases.Result{paid, checked}
}

// ADR 0098: outside local mode a seller host the agent names never reaches an internal address, whatever the name
// resolves to, through pay_x402 and pay_checkout. The refusal declines as an unreachable seller does.
func TestSellerGuard_RefusesInternalAddressesOutsideLocal(t *testing.T) {
	names := map[string]string{
		"ten.test": "10.0.0.1", "loopback.test": "127.0.0.1", "metadata.test": "169.254.169.254", "shared.test": "100.64.0.1",
		"six.test": "::1", "mapped.test": "::ffff:127.0.0.1",
	}
	g := newGuardRig(t, names)
	logs := captureLogs(t)
	for _, host := range []string{"ten.test", "loopback.test", "metadata.test", "shared.test", "six.test", "mapped.test", "localhost"} {
		for _, res := range g.both(host) {
			if res.Status != "declined" || res.Reason != reasons.SellerError || !res.Retryable {
				t.Errorf("%s: result %s %s retryable=%v, want declined seller_error retryable", host, res.Status, res.Reason, res.Retryable)
			}
		}
	}
	if n := g.accepted.Load(); n != 0 {
		t.Errorf("the listener on 127.0.0.1 was offered %d connections, want none", n)
	}
	for _, addr := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "100.64.0.1", "[::1]"} {
		if !strings.Contains(logs.String(), "address="+addr+":"+g.port) {
			t.Errorf("no refusal logged for %s:\n%s", addr, logs)
		}
	}
	if n := strings.Count(logs.String(), "refused a seller at a non-public address"); n != 14 {
		t.Errorf("%d refusals logged, want one for each of the 14 descriptor reads:\n%s", n, logs)
	}

	// The descriptor was read on an earlier lookup and is stored; the name now points inside, so the payment call itself
	// is the one refused.
	if err := g.q.UpsertSellerDescriptor(context.Background(), db.UpsertSellerDescriptorParams{Host: "rebound.test:" + g.port, FetchedAt: g.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	g.svc.ResolveSellerHosts(map[string]string{"rebound.test": "127.0.0.1"})
	res, err := g.svc.Pay(context.Background(), g.agent, purchases.Input{URL: "https://rebound.test:" + g.port + "/nft/1", RequestID: "guard-rebound"})
	if err != nil || res.Status != "declined" || res.Reason != reasons.SellerError || g.accepted.Load() != 0 {
		t.Fatalf("rebound: result %+v, err %v, %d connections; want declined seller_error and none", res, err, g.accepted.Load())
	}
	if !strings.Contains(logs.String(), "host=rebound.test address=127.0.0.1:"+g.port) {
		t.Errorf("no refusal logged for the payment call:\n%s", logs)
	}
}

// ADR 0098: the agent hears an unreachable seller; only the log names the address it was refused.
func TestSellerGuard_AddressNotInTheToolResult(t *testing.T) {
	g := newGuardRig(t, map[string]string{"metadata.test": "169.254.169.254"})
	logs := captureLogs(t)
	for _, res := range g.both("metadata.test") {
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "169.254") || strings.Contains(strings.ToLower(res.Message), "address") {
			t.Errorf("the result names the address: %s", b)
		}
	}
	if !strings.Contains(logs.String(), "address=169.254.169.254:"+g.port) {
		t.Errorf("the log does not name the refused address:\n%s", logs)
	}
}
