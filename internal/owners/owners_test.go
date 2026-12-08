package owners_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/owners"
)

var testKey = bytes.Repeat([]byte("k"), 32)

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func TestHashPassword_ProducesArgon2idPHCString(t *testing.T) {
	h1, err := owners.HashPassword(context.Background(), "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := owners.HashPassword(context.Background(), "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h1, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("hash = %q", h1)
	}
	if h1 == h2 {
		t.Error("two hashes of one password are equal: the salt is not random")
	}
}

func TestVerifyPassword_AcceptsRightRejectsWrong(t *testing.T) {
	ctx := context.Background()
	h, err := owners.HashPassword(ctx, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := owners.VerifyPassword(ctx, "correct horse", h); err != nil || !ok {
		t.Errorf("right password: ok=%v err=%v", ok, err)
	}
	if ok, err := owners.VerifyPassword(ctx, "wrong horse!", h); err != nil || ok {
		t.Errorf("wrong password: ok=%v err=%v", ok, err)
	}
}

func TestVerifyPassword_RejectsMalformedOrOversizedHash(t *testing.T) {
	for name, hash := range map[string]string{
		"empty":           "",
		"not PHC":         "plaintext",
		"argon2i":         "$argon2i$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"old version":     "$argon2id$v=16$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"memory too big":  "$argon2id$v=19$m=262145,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"time too big":    "$argon2id$v=19$m=19456,t=11,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"threads too big": "$argon2id$v=19$m=19456,t=2,p=5$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"zero time":       "$argon2id$v=19$m=19456,t=0,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaA",
		"bad salt":        "$argon2id$v=19$m=19456,t=2,p=1$!!!$aGFzaA",
		"bad hash":        "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$!!!",
		"empty hash":      "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$",
		"missing fields":  "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA",
	} {
		t.Run(name, func(t *testing.T) {
			ok, err := owners.VerifyPassword(context.Background(), "whatever1", hash)
			if ok || err == nil {
				t.Errorf("ok=%v err=%v, want false and an error", ok, err)
			}
		})
	}
}

func TestNewTokens_RejectsShortKey(t *testing.T) {
	if _, err := owners.NewTokens(bytes.Repeat([]byte("k"), 31), clock.System{}); err == nil {
		t.Fatal("accepted a 31-byte key")
	}
}

func newTokens(t *testing.T, clk clock.Clock) *owners.Tokens {
	t.Helper()
	tok, err := owners.NewTokens(testKey, clk)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestTokens_IssueThenVerifyReturnsOwner(t *testing.T) {
	tok := newTokens(t, clock.NewFake(t0))
	id := uuid.New()
	token, exp, err := tok.Issue(id)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(t0.Add(15 * time.Minute)) {
		t.Errorf("expires_at = %s", exp)
	}
	got, err := tok.Verify(token)
	if err != nil || got != id {
		t.Errorf("Verify = %v, %v; want %v", got, err, id)
	}
}

func TestTokens_ExpireAtFifteenMinutes(t *testing.T) {
	clk := clock.NewFake(t0)
	tok := newTokens(t, clk)
	token, _, err := tok.Issue(uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(14*time.Minute + 59*time.Second)
	if _, err := tok.Verify(token); err != nil {
		t.Errorf("rejected at 14m59s: %v", err)
	}
	clk.Advance(time.Second)
	if _, err := tok.Verify(token); err == nil {
		t.Error("accepted at exactly 15m00s")
	}
}

func TestTokens_RejectForgedTokens(t *testing.T) {
	tok := newTokens(t, clock.NewFake(t0))
	good := func() jwt.RegisteredClaims {
		return jwt.RegisteredClaims{
			Issuer:    "allowance",
			Subject:   uuid.NewString(),
			IssuedAt:  jwt.NewNumericDate(t0),
			ExpiresAt: jwt.NewNumericDate(t0.Add(time.Minute)),
		}
	}
	sign := func(m jwt.SigningMethod, key any, c jwt.RegisteredClaims) string {
		s, err := jwt.NewWithClaims(m, c).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	noExp := good()
	noExp.ExpiresAt = nil
	wrongIss := good()
	wrongIss.Issuer = "someone-else"
	badSub := good()
	badSub.Subject = "not-a-uuid"

	if _, err := tok.Verify(sign(jwt.SigningMethodHS256, testKey, good())); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}
	for name, token := range map[string]string{
		"other key":    sign(jwt.SigningMethodHS256, bytes.Repeat([]byte("x"), 32), good()),
		"HS512":        sign(jwt.SigningMethodHS512, testKey, good()),
		"none":         sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, good()),
		"no exp":       sign(jwt.SigningMethodHS256, testKey, noExp),
		"wrong issuer": sign(jwt.SigningMethodHS256, testKey, wrongIss),
		"bad subject":  sign(jwt.SigningMethodHS256, testKey, badSub),
		"garbage":      "not.a.token",
		"empty":        "",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := tok.Verify(token); err == nil {
				t.Error("forged token accepted")
			}
		})
	}
}

func TestNormalizeEmail(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"a@b.co", "a@b.co", true},
		{"  Alice@Example.COM ", "alice@example.com", true},
		{"Name <a@b.co>", "", false},
		{"a@b.co, c@d.co", "", false},
		{"no-at-sign", "", false},
		{"", "", false},
		{"é@b.co", "", false},
		{"a@bücher.de", "", false},
		{"ab", "", false},
		{strings.Repeat("a", 250) + "@b.co", "", false},
	}
	for _, c := range cases {
		got, err := owners.NormalizeEmail(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("NormalizeEmail(%q) = %q, %v; want %q ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	cases := []struct {
		name string
		pw   string
		ok   bool
	}{
		{"7 runes", "1234567", false},
		{"8 runes", "12345678", true},
		{"8 multibyte runes", strings.Repeat("é", 8), true},
		{"256 bytes", strings.Repeat("a", 256), true},
		{"257 bytes", strings.Repeat("a", 257), false},
	}
	for _, c := range cases {
		if err := owners.ValidatePassword(c.pw); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// eip55Vector is a mixed-case test vector from the EIP-55 text.
const eip55Vector = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"

func TestValidateAddress_BadChecksumRefused(t *testing.T) {
	for name, in := range map[string]string{
		"one letter flipped":      "0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		"mixed case, no checksum": "0x" + strings.Repeat("aB", 20),
		"last letter flipped":     "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeD",
	} {
		if got, err := owners.NormalizeDeliveryAddress(in); err == nil || got != "" {
			t.Errorf("%s: got %q, %v; want a refusal", name, got, err)
		}
	}
}

func TestValidateAddress_LowercaseAcceptedAndChecksummed(t *testing.T) {
	for name, in := range map[string]string{
		"lowercase": strings.ToLower(eip55Vector),
		"uppercase": "0x" + strings.ToUpper(eip55Vector[2:]),
	} {
		if got, err := owners.NormalizeDeliveryAddress(in); err != nil || got != eip55Vector {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, eip55Vector)
		}
	}
	digitsOnly := "0x" + strings.Repeat("1", 40)
	if got, err := owners.NormalizeDeliveryAddress(digitsOnly); err != nil || got != digitsOnly {
		t.Errorf("digits only: got %q, %v", got, err)
	}
}

func TestValidateAddress_ValidChecksumAccepted(t *testing.T) {
	for _, in := range []string{
		eip55Vector,
		"0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
		"0xdbF03B407c01E7cD3CBea99509d93f8DDDC8C6FB",
		"0xD1220A0cf47c7B9Be7A2E6BA89F429762e7b9aDb",
	} {
		if got, err := owners.NormalizeDeliveryAddress(in); err != nil || got != in {
			t.Errorf("%s: got %q, %v", in, got, err)
		}
	}
}

func TestNormalizeDeliveryAddress(t *testing.T) {
	hex40 := strings.Repeat("aB", 20)
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"empty", "", "", true},
		{"no prefix", hex40, "", false},
		{"39 digits", "0x" + hex40[:39], "", false},
		{"41 digits", "0x" + hex40 + "a", "", false},
		{"non-hex", "0x" + strings.Repeat("g", 40), "", false},
		{"zero address", "0x" + strings.Repeat("0", 40), "", false},
		{"uppercase prefix", "0X" + hex40, "", false},
		{"spaces", " 0x" + hex40, "", false},
	}
	for _, c := range cases {
		got, err := owners.NormalizeDeliveryAddress(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: got %q, %v; want %q ok=%v", c.name, got, err, c.want, c.ok)
		}
	}
}

func TestTokens_RenewKeepsTheLoginTimeAndStopsAfterTheCap(t *testing.T) {
	clk := clock.NewFake(t0)
	tok := newTokens(t, clk)
	id := uuid.New()
	token, _, err := tok.Issue(id)
	if err != nil {
		t.Fatal(err)
	}
	for elapsed := time.Duration(0); elapsed+10*time.Minute < owners.MaxSession; elapsed += 10 * time.Minute {
		clk.Advance(10 * time.Minute)
		fresh, owner, err := tok.Renew(token)
		if err != nil || owner != id {
			t.Fatalf("renew after %s: %v, %v", elapsed+10*time.Minute, owner, err)
		}
		token = fresh
	}
	clk.Advance(owners.MaxSession - clk.Now().Sub(t0)) // exactly the cap since the login
	if _, _, err := tok.Renew(token); err == nil {
		t.Error("renewed a session that is as old as the cap")
	}
	if _, err := tok.Verify(token); err != nil {
		t.Errorf("the last token still works for its own 15 minutes: %v", err)
	}
}

func TestTokens_RenewRefusesAnExpiredOrForgedToken(t *testing.T) {
	clk := clock.NewFake(t0)
	tok := newTokens(t, clk)
	token, _, _ := tok.Issue(uuid.New())
	if _, _, err := tok.Renew("not-a-token"); err == nil {
		t.Error("renewed garbage")
	}
	clk.Advance(owners.TokenLifetime)
	if _, _, err := tok.Renew(token); err == nil {
		t.Error("renewed an expired token")
	}
}
