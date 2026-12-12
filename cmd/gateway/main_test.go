package main

import (
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/config"
	"github.com/Dentsun/allowance/internal/issuer/drizzle"
)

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
		"real issuer without card":  {cfg: config.Config{}, offered: "bank", kind: live, wantErr: "ALLOWANCE_REAL_MONEY=card"},
		"real issuer with card":     {cfg: card, offered: "bank", kind: live},
		"card with only a test one": {cfg: card, offered: "drizzle", kind: test, wantErr: "card"},
		"card with no issuer":       {cfg: card, wantErr: "card"},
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
