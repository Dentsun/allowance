//go:build integration

package api_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func TestCreateOwner_Returns201AndStoresArgon2idHash(t *testing.T) {
	e := newEnv(t)
	rec := e.call(http.MethodPost, "/v1/owners", "", "k1", jsonBody("Alice@Example.COM", fakePassword))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var o api.Owner
	decode(t, rec, &o)
	if o.Id.Version() != 7 {
		t.Errorf("id %s is version %d, want 7", o.Id, o.Id.Version())
	}
	if o.Email != "alice@example.com" || o.DeliveryAddress != "" {
		t.Errorf("owner = %+v", o)
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "password") || strings.Contains(rec.Body.String(), fakePassword) {
		t.Errorf("body mentions a password: %s", rec.Body)
	}
	var hash string
	if err := e.pool.QueryRow(context.Background(), "select password_hash from owners where id = $1", o.Id).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("stored hash = %q", hash)
	}
}

func TestCreateOwner_RejectsBadInput(t *testing.T) {
	big := `{"email":"a@b.co","password":"` + strings.Repeat("x", 1<<20) + `"}`
	cases := []struct {
		name, body string
		want       int
	}{
		{"malformed json", `{"email":`, 400},
		{"unknown field", `{"email":"a@b.co","password":"long enough pw","admin":true}`, 400},
		{"trailing data", `{"email":"a@b.co","password":"long enough pw"} {}`, 400},
		{"missing email", `{"password":"long enough pw"}`, 400},
		{"bad email", jsonBody("not-an-email", "long enough pw"), 400},
		{"short password", jsonBody("a@b.co", "1234567"), 400},
		{"long password", jsonBody("a@b.co", strings.Repeat("p", 257)), 400},
		{"over 1 MiB", big, 413},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			rec := e.call(http.MethodPost, "/v1/owners", "", "k1", tc.body)
			if rec.Code != tc.want {
				t.Errorf("status %d, want %d: %.200s", rec.Code, tc.want, rec.Body)
			}
			if n := e.count("select count(*) from owners"); n != 0 {
				t.Errorf("%d owner rows", n)
			}
			if n := e.count("select count(*) from idempotency"); n != 0 {
				t.Errorf("%d idempotency rows", n)
			}
		})
	}
}

func TestCreateOwner_EmailTakenIs409(t *testing.T) {
	e := newEnv(t)
	e.signUp("bob@example.com")
	rec := e.call(http.MethodPost, "/v1/owners", "", "other-key", jsonBody("BOB@example.com", fakePassword))
	var body api.Error
	decode(t, rec, &body)
	if rec.Code != http.StatusConflict || body.Reason != "email_taken" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
}

func TestCreateOwner_DuplicateRequestReplaysTheFirstReply(t *testing.T) {
	e := newEnv(t)
	body := jsonBody("carol@example.com", fakePassword)
	first := e.call(http.MethodPost, "/v1/owners", "", "same", body)
	second := e.call(http.MethodPost, "/v1/owners", "", "same", body)
	if first.Code != 201 || second.Code != 201 {
		t.Fatalf("statuses %d and %d", first.Code, second.Code)
	}
	if first.Body.String() != second.Body.String() {
		t.Errorf("replies differ:\n%s\n%s", first.Body, second.Body)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
}

func TestCreateOwner_SameKeyDifferentBodyIs409(t *testing.T) {
	e := newEnv(t)
	e.call(http.MethodPost, "/v1/owners", "", "same", jsonBody("d1@example.com", fakePassword))
	rec := e.call(http.MethodPost, "/v1/owners", "", "same", jsonBody("d2@example.com", fakePassword))
	var body api.Error
	decode(t, rec, &body)
	if rec.Code != http.StatusConflict || body.Reason != "idempotency_conflict" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
}

func TestCreateOwner_FailedRequestIsNotStored(t *testing.T) {
	e := newEnv(t)
	if rec := e.call(http.MethodPost, "/v1/owners", "", "retry", `{"email":"x"}`); rec.Code != 400 {
		t.Fatalf("first: %d", rec.Code)
	}
	if rec := e.call(http.MethodPost, "/v1/owners", "", "retry", jsonBody("e@example.com", fakePassword)); rec.Code != 201 {
		t.Fatalf("retry with a valid body: %d %s", rec.Code, rec.Body)
	}
}

func TestCreateOwner_ConcurrentSameKeyCreatesOneOwner(t *testing.T) {
	e := newLimitedEnv(t)
	body := jsonBody("f@example.com", fakePassword)
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/owners", "", "same", body)
	})
	for i, rec := range replies {
		if rec.Code != 201 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
	if n := e.count("select count(*) from idempotency"); n != 1 {
		t.Errorf("%d idempotency rows", n)
	}
}

func TestCreateOwner_ConcurrentSameEmailCreatesOneOwner(t *testing.T) {
	e := newLimitedEnv(t)
	replies := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/owners", "", uuid.NewString(), jsonBody("g@example.com", fakePassword))
	})
	created, taken := 0, 0
	for _, rec := range replies {
		var body api.Error
		switch rec.Code {
		case 201:
			created++
		case 409:
			decode(t, rec, &body)
			if body.Reason == "email_taken" {
				taken++
			}
		default:
			t.Errorf("unexpected %d %s", rec.Code, rec.Body)
		}
	}
	if created != 1 || taken != 19 {
		t.Errorf("created %d, taken %d", created, taken)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
	if n := e.count("select count(*) from idempotency"); n != 1 {
		t.Errorf("%d idempotency rows", n)
	}
}

func TestCreateOwner_ConcurrentSameKeyAfterFailureIsNotStored(t *testing.T) {
	e := newLimitedEnv(t)
	e.signUp("j@example.com")
	before := e.count("select count(*) from idempotency")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/owners", "", "shared", jsonBody("j@example.com", fakePassword))
	})
	for i, rec := range replies {
		var body api.Error
		decode(t, rec, &body)
		if rec.Code != http.StatusConflict || body.Reason != "email_taken" {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if after := e.count("select count(*) from idempotency"); after != before {
		t.Errorf("idempotency rows %d, want %d", after, before)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
}

func TestCreateOwner_StoresNoPasswordOutsideTheHash(t *testing.T) {
	e := newEnv(t)
	body := jsonBody("h@example.com", fakePassword)
	e.call(http.MethodPost, "/v1/owners", "", "k", body)
	var response, requestHash []byte
	if err := e.pool.QueryRow(context.Background(), "select response, request_hash from idempotency").Scan(&response, &requestHash); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(response), fakePassword) {
		t.Errorf("stored reply holds the password: %s", response)
	}
	plain := sha256.Sum256([]byte(http.MethodPost + "\n/v1/owners\n\n" + body))
	bodyOnly := sha256.Sum256([]byte(body))
	if string(requestHash) == string(plain[:]) || string(requestHash) == string(bodyOnly[:]) {
		t.Error("request_hash is a plain SHA-256 of the request")
	}
	if n := e.count("select count(*) from idempotency where position(convert_to($1, 'utf8') in request_hash) > 0 or position(convert_to($1, 'utf8') in response) > 0", fakePassword); n != 0 {
		t.Errorf("password found in %d idempotency rows", n)
	}
}

func TestCreateSession_TokenWorksForFifteenMinutes(t *testing.T) {
	e := newEnv(t)
	e.signUp("ivy@example.com")
	rec := e.call(http.MethodPost, "/v1/sessions", "", "", jsonBody("IVY@Example.com", fakePassword))
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	var s api.Session
	decode(t, rec, &s)
	if !s.ExpiresAt.Equal(t0.Add(15 * time.Minute)) {
		t.Errorf("expires_at = %s", s.ExpiresAt)
	}
	if got := e.call(http.MethodGet, "/v1/owners/me", s.Token, "", "").Code; got != 200 {
		t.Errorf("GET /v1/owners/me = %d", got)
	}
	e.clk.Advance(15 * time.Minute)
	if got := e.call(http.MethodGet, "/v1/owners/me", s.Token, "", "").Code; got != 401 {
		t.Errorf("after 15 minutes GET /v1/owners/me = %d, want 401", got)
	}
}

func TestCreateSession_WrongPasswordAndUnknownEmailLookTheSame(t *testing.T) {
	e := newEnv(t)
	e.signUp("jo@example.com")
	wrong := e.call(http.MethodPost, "/v1/sessions", "", "", jsonBody("jo@example.com", "not the password"))
	unknown := e.call(http.MethodPost, "/v1/sessions", "", "", jsonBody("nobody@example.com", fakePassword))
	shortPw := e.call(http.MethodPost, "/v1/sessions", "", "", jsonBody("jo@example.com", "x"))
	for name, rec := range map[string]*httptest.ResponseRecorder{"wrong": wrong, "unknown": unknown, "short": shortPw} {
		if rec.Code != 401 || rec.Body.String() != wrong.Body.String() {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	var body api.Error
	decode(t, wrong, &body)
	if body.Reason != "invalid_credentials" {
		t.Errorf("reason = %q", body.Reason)
	}
	if got := e.call(http.MethodPost, "/v1/sessions", "", "", `{"email":`).Code; got != 400 {
		t.Errorf("malformed json = %d, want 400", got)
	}
}

func TestCreateSession_IsNotStoredForReplay(t *testing.T) {
	e := newEnv(t)
	e.signUp("kim@example.com")
	before := e.count("select count(*) from idempotency")
	for range 2 {
		if rec := e.call(http.MethodPost, "/v1/sessions", "", "same", jsonBody("kim@example.com", fakePassword)); rec.Code != 200 {
			t.Fatalf("login: %d %s", rec.Code, rec.Body)
		}
	}
	if after := e.count("select count(*) from idempotency"); after != before {
		t.Errorf("login stored %d idempotency rows", after-before)
	}
}

func TestGetOwner_ReturnsTheCaller(t *testing.T) {
	e := newEnv(t)
	id, token := e.signUp("lee@example.com")
	rec := e.call(http.MethodGet, "/v1/owners/me", token, "", "")
	var o api.Owner
	decode(t, rec, &o)
	if rec.Code != 200 || o.Id != id || o.Email != "lee@example.com" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if _, err := e.pool.Exec(context.Background(), "delete from owners where id = $1", id); err != nil {
		t.Fatal(err)
	}
	if got := e.call(http.MethodGet, "/v1/owners/me", token, "", "").Code; got != 401 {
		t.Errorf("token of a deleted owner = %d, want 401", got)
	}
}

// addr is an EIP-55 test vector: the owner types it in lowercase and reads it back checksummed.
const addr = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"

func TestUpdateOwner_SetsAndClearsDeliveryAddress(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("mia@example.com")
	rec := e.call(http.MethodPatch, "/v1/owners/me", token, "k1", `{"delivery_address":"`+strings.ToLower(addr)+`"}`)
	var o api.Owner
	decode(t, rec, &o)
	if rec.Code != 200 || o.DeliveryAddress != addr {
		t.Fatalf("set: %d %s", rec.Code, rec.Body)
	}
	rec = e.call(http.MethodPatch, "/v1/owners/me", token, "k2", `{"delivery_address":""}`)
	decode(t, rec, &o)
	if rec.Code != 200 || o.DeliveryAddress != "" {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body)
	}
}

func TestUpdateOwner_RejectsBadAddress(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("ned@example.com")
	for name, body := range map[string]string{
		"missing field": `{}`,
		"null":          `{"delivery_address":null}`,
		"number":        `{"delivery_address":5}`,
		"no prefix":     `{"delivery_address":"abcdef0123456789abcdef0123456789abcdef01"}`,
		"39 digits":     `{"delivery_address":"0xabcdef0123456789abcdef0123456789abcdef0"}`,
		"non hex":       `{"delivery_address":"0xzzcdef0123456789abcdef0123456789abcdef01"}`,
		"zero address":  `{"delivery_address":"0x0000000000000000000000000000000000000000"}`,
		"bad checksum":  `{"delivery_address":"0x5aaeb6053F3E94C9b9A09f33669435E7Ef1BeAed"}`,
		"unknown field": `{"delivery_address":"","x":1}`,
	} {
		if rec := e.call(http.MethodPatch, "/v1/owners/me", token, uuid.NewString(), body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from owners where delivery_address <> ''"); n != 0 {
		t.Errorf("%d owners changed", n)
	}
}

func TestUpdateOwner_DuplicateRequestReplaysTheFirstReply(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("oz@example.com")
	x := `{"delivery_address":"0x1111111111111111111111111111111111111111"}`
	y := `{"delivery_address":"0x2222222222222222222222222222222222222222"}`
	first := e.call(http.MethodPatch, "/v1/owners/me", token, "K", x)
	e.call(http.MethodPatch, "/v1/owners/me", token, "K2", y)
	replay := e.call(http.MethodPatch, "/v1/owners/me", token, "K", x)
	if first.Code != 200 || replay.Code != 200 || first.Body.String() != replay.Body.String() {
		t.Errorf("first %d %s, replay %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	if !strings.Contains(replay.Body.String(), "0x1111") {
		t.Errorf("replay does not show X: %s", replay.Body)
	}
	var got string
	if err := e.pool.QueryRow(context.Background(), "select delivery_address from owners where email = 'oz@example.com'").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "0x2222222222222222222222222222222222222222" {
		t.Errorf("row holds %s, want Y", got)
	}
}

func TestUpdateOwner_SameKeyDifferentBodyIs409(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("pat@example.com")
	e.call(http.MethodPatch, "/v1/owners/me", token, "K", `{"delivery_address":""}`)
	rec := e.call(http.MethodPatch, "/v1/owners/me", token, "K", `{"delivery_address":"0x1111111111111111111111111111111111111111"}`)
	var body api.Error
	decode(t, rec, &body)
	if rec.Code != 409 || body.Reason != "idempotency_conflict" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestUpdateOwner_ConcurrentSameKeyAppliesOnce(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("quin@example.com")
	body := `{"delivery_address":"0x1111111111111111111111111111111111111111"}`
	before := e.count("select count(*) from idempotency")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPatch, "/v1/owners/me", token, "same", body)
	})
	for i, rec := range replies {
		if rec.Code != 200 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if after := e.count("select count(*) from idempotency"); after-before != 1 {
		t.Errorf("%d new idempotency rows, want 1", after-before)
	}
}

func TestIdempotencyKey_IsScopedToTheOwner(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("ann@example.com")
	_, b := e.signUp("ben@example.com")
	for token, address := range map[string]string{a: "0x1111111111111111111111111111111111111111", b: "0x2222222222222222222222222222222222222222"} {
		rec := e.call(http.MethodPatch, "/v1/owners/me", token, "shared-key", `{"delivery_address":"`+address+`"}`)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), address) {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
}
