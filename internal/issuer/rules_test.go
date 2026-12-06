package issuer_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/issuer"
)

func TestRules_CapFlooredToCentsMinOneCent(t *testing.T) {
	table := []struct {
		micros int64
		want   int64
	}{
		{1_234_567, 123},
		{5_000, 1},
		{0, 1},
		{10_000, 1},
		{19_999, 1},
		{20_000, 2},
		{1 << 62, 999_999_999_999},
	}
	for _, tc := range table {
		r := issuer.Rules{PerPurchaseCapMicros: tc.micros, DailyLimitMicros: tc.micros}
		if got := r.PerPurchaseCapCents(); got != tc.want {
			t.Errorf("PerPurchaseCapCents(%d micros) = %d, want %d", tc.micros, got, tc.want)
		}
		if got := r.DailyLimitCents(); got != tc.want {
			t.Errorf("DailyLimitCents(%d micros) = %d, want %d", tc.micros, got, tc.want)
		}
	}
}

func TestExactCents_RefusesARemainder(t *testing.T) {
	table := []struct {
		micros  int64
		want    int64
		wantErr bool
	}{
		{0, 0, false},
		{10_000, 1, false},
		{1_230_000, 123, false},
		{1_234_567, 0, true},
		{9_999, 0, true},
		{-10_000, 0, true},
		{(999_999_999_999 + 1) * 10_000, 0, true},
	}
	for _, tc := range table {
		got, err := issuer.ExactCents(tc.micros)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ExactCents(%d) = %d, %v; want %d, error %v", tc.micros, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestSecrets_NeverPrinted_P4(t *testing.T) {
	c := issuer.Connection{BaseURL: "http://issuer", ClientID: "client-1", Secret: "s3cret-value", AccountID: "acct"}
	card := issuer.Card{Number: "4000000000000002", Last4: "0002", Expiry: "3012"}
	for _, v := range []any{c, &c, card, &card} {
		for _, out := range []string{fmt.Sprint(v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v), fmt.Sprintf("%v", v)} {
			if strings.Contains(out, "s3cret-value") || strings.Contains(out, "4000000000000002") {
				t.Errorf("%T printed a secret: %s", v, out)
			}
		}
	}
	agent := issuer.IssuerAgent{ID: "a-1", Card: &card}
	holder := struct{ Conn issuer.Connection }{c}
	handlers := map[string]func(*bytes.Buffer) slog.Handler{
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) }, // the gateway's handler
	}
	for name, newHandler := range handlers {
		var buf bytes.Buffer
		log := slog.New(newHandler(&buf))
		log.Info("connection", "c", c, "ptr", &c, "holder", holder)
		log.Info("card", "card", card, "ptr", &card, "agent", agent, "agentptr", &agent)
		if out := buf.String(); strings.Contains(out, "s3cret-value") || strings.Contains(out, "4000000000000002") || !strings.Contains(out, "client-1") {
			t.Errorf("%s slog output = %s, want the secret and number redacted", name, out)
		}
	}
	for _, v := range []any{c, &c, holder, card, &card, agent, &agent} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if out := string(raw); strings.Contains(out, "s3cret-value") || strings.Contains(out, "4000000000000002") {
			t.Errorf("json.Marshal(%T) = %s, want the secret and number left out", v, out)
		}
	}
	if out := fmt.Sprint(c); !strings.Contains(out, "client-1") {
		t.Errorf("Connection prints %q, want the client ID kept", out)
	}
}
