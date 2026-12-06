package budget_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/reasons"
)

// Input is validated before any connection is taken, so a nil pool is enough.
func TestReserve_InvalidRequestIsRefusedBeforeTheDatabase(t *testing.T) {
	svc := budget.NewService(nil, clock.NewFake(time.Now()), nil)
	ok := budget.Request{AgentID: uuid.New(), DedupeKey: "k", Rail: "x402", Source: "wallet", SellerHost: "shop.example", Currency: "USDC", AmountMicro: 1}
	cases := map[string]func(*budget.Request){
		"zero amount":     func(r *budget.Request) { r.AmountMicro = 0 },
		"negative amount": func(r *budget.Request) { r.AmountMicro = -5 },
		"min int64":       func(r *budget.Request) { r.AmountMicro = math.MinInt64 },
		"no key":          func(r *budget.Request) { r.DedupeKey = "" },
		"no host":         func(r *budget.Request) { r.SellerHost = "" },
		"bad source":      func(r *budget.Request) { r.Source = "cash" },
		"no source":       func(r *budget.Request) { r.Source = "" },
		"bad rail":        func(r *budget.Request) { r.Rail = "" },
		"host with port":  func(r *budget.Request) { r.SellerHost = "shop.example:443" },
		"ip host":         func(r *budget.Request) { r.SellerHost = "192.168.0.1" },
		"host with path":  func(r *budget.Request) { r.SellerHost = "shop.example/x" },
		"no currency":     func(r *budget.Request) { r.Currency = "" },
		"other currency":  func(r *budget.Request) { r.Currency = "EUR" },
		"wallet in USD":   func(r *budget.Request) { r.Currency = "USD" },
		"card in USDC":    func(r *budget.Request) { r.Source, r.Rail = "card", "checkout" },
		"card in usd":     func(r *budget.Request) { r.Source, r.Rail, r.Currency = "card", "checkout", "usd" },
		"blank category":  func(r *budget.Request) { r.Category = "  " },
		"control in cat":  func(r *budget.Request) { r.Category = "a\x01b" },
	}
	for name, mutate := range cases {
		req := ok
		mutate(&req)
		if _, err := svc.Reserve(context.Background(), req); !errors.Is(err, budget.ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
}

// A replayed decline is rebuilt from the stored JSON and must equal the first one.
func TestDecline_SurvivesAJSONRoundTrip(t *testing.T) {
	for _, d := range []budget.Decline{
		{Reason: reasons.AgentFrozen, Rule: budget.RuleFrozen, Values: map[string]int64{"amount_micro": 5}},
		{Reason: reasons.AgentExpired, Rule: budget.RuleExpired, Subject: "2026-12-05T12:00:00Z", Values: map[string]int64{"amount_micro": 5}},
		{Reason: reasons.InsufficientFunds, Rule: budget.RuleFunds, Values: map[string]int64{
			"amount_micro": math.MaxInt64, "balance_micro": 0, "reserved_micro": 7, "available_micro": -7}},
	} {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var back budget.Decline
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d, back) {
			t.Errorf("%s: got %+v, want %+v", raw, back, d)
		}
	}
}
