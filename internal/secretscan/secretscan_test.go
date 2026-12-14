package secretscan_test

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/secretscan"
	"github.com/Dentsun/allowance/internal/wallet"
)

// luhnCard completes a 15-digit body with the digit that makes it pass the Luhn check, so no card number is a literal.
func luhnCard(body string) string {
	for d := range 10 {
		if c := fmt.Sprintf("%s%d", body, d); secretscan.Luhn(c) {
			return c
		}
	}
	panic("no check digit")
}

func jwt() string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"sub":"owner"}`)) + "." + enc([]byte("sig"))
}

func webhookSecret(t *testing.T) string {
	t.Helper()
	s, err := agents.NewToken("whsec_")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newKeys(t *testing.T) (agentKey, walletKey string) {
	t.Helper()
	k, err := agents.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	return k.Plain, fmt.Sprintf("%x", w.Private)
}

func TestSecretScan_PlantedSecret_Fails(t *testing.T) {
	agentKey, walletKey := newKeys(t)
	issuerSecret := "issuer-secret-" + strings.Repeat("q", 20)
	card := luhnCard("424242424242424")
	known := []secretscan.Known{{Label: "wallet key", Value: walletKey}, {Label: "issuer secret", Value: issuerSecret}, {Label: "fake card", Value: card}}
	clean := `{"level":"INFO","msg":"listening","addr":":8081"}` + "\n" + `{"status":"approved","amount":"1.50"}`

	cases := []struct {
		name, planted, kind string
	}{
		{"known wallet key", `{"msg":"signing","key":"` + walletKey + `"}`, "wallet key"},
		{"known wallet key with 0x and upper case", "key 0x" + strings.ToUpper(walletKey), "wallet key"},
		{"known issuer secret", "auth " + issuerSecret, "issuer secret"},
		{"known card number", "card " + card, "fake card"},
		{"agent key by shape", "Bearer " + agentKey, secretscan.KindAgentKey},
		{"webhook secret by shape", "secret " + webhookSecret(t), secretscan.KindWebhookSecret},
		{"jwt by shape", "session " + jwt(), secretscan.KindJWT},
		{"card number by shape", "pan " + luhnCard("555555555555444"), secretscan.KindCardNumber},
		{"card number with spaces", "pan 4242 4242 4242 4242", secretscan.KindCardNumber},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := secretscan.Scan([]secretscan.Source{{Name: "gateway log", Text: clean + "\n" + c.planted}}, known)
			if len(got) != 1 || got[0].Kind != c.kind || got[0].Source != "gateway log" || got[0].Line != 3 {
				t.Fatalf("findings = %+v, want one %q on line 3 of the gateway log", got, c.kind)
			}
			shown := fmt.Sprintf("%v %+v %#v %s", got, got, got, got[0])
			for _, secret := range []string{agentKey, walletKey, strings.ToUpper(walletKey), issuerSecret, card} {
				if strings.Contains(shown, secret) {
					t.Errorf("a finding repeats the secret it found: %s", shown)
				}
			}
		})
	}
}

func TestSecretScan_CleanCorpus_FindsNothing(t *testing.T) {
	agentKey, walletKey := newKeys(t)
	text := strings.Join([]string{
		`{"payment_ref":"0x` + strings.Repeat("4242", 16) + `","address":"0x4242424242424242424242424242424242424242"}`,
		`{"purchase_id":"42424242-4242-4242-4242-424242424242","amount_micro":4242424242}`,
		`{"key_prefix":"` + agentKey[:8] + `","note":"alw_ alone, or alw_short, or whsec_short, is not a key"}`,
		`{"card":"4242424242424241","order":"1234567890123"}`, // fail the Luhn check
		`eyJ is not a token, nor is a.b.c`,
		`Tx hash 12345678901234567890abcdef is a hex run, not a card`,
		`{"wallet":"` + walletKey[:20] + `"}`, // a part of a key is not the key
	}, "\n")
	if got := secretscan.Scan([]secretscan.Source{{Name: "result", Text: text}}, []secretscan.Known{{Label: "wallet key", Value: walletKey}}); len(got) != 0 {
		t.Fatalf("findings = %+v, want none", got)
	}
}

func TestSecretScan_UselessKnownValue_IsAFinding(t *testing.T) {
	// An empty or tiny known value would match everything or nothing, so it fails the scan instead of passing it.
	for _, v := range []string{"", "abc"} {
		got := secretscan.Scan([]secretscan.Source{{Name: "result", Text: "abc"}}, []secretscan.Known{{Label: "bad", Value: v}})
		if len(got) != 1 || got[0].Source != "" || !strings.Contains(got[0].Kind, "bad") {
			t.Errorf("known %q: findings = %+v, want one that names the label", v, got)
		}
	}
}

func TestSecretScan_ReportsEverySource(t *testing.T) {
	agentKey, _ := newKeys(t)
	got := secretscan.Scan([]secretscan.Source{
		{Name: "a", Text: "fine"}, {Name: "b", Text: agentKey}, {Name: "c", Text: "x\n" + agentKey + " " + agentKey},
	}, nil)
	var where []string
	for _, f := range got {
		where = append(where, fmt.Sprintf("%s:%d", f.Source, f.Line))
	}
	if !slices.Equal(where, []string{"b:1", "c:2", "c:2"}) {
		t.Errorf("findings at %v, want b:1, c:2, c:2", where)
	}
}
