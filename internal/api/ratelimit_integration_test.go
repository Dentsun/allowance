//go:build integration

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/ratelimit"
)

const tooManySignups = "Too many sign-ups from this address. Try again later."

// postFrom sends one POST from the client address remote; an empty key is left off.
func (e *env) postFrom(remote, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = remote
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) signUpFrom(remote, email string) *httptest.ResponseRecorder {
	return e.postFrom(remote, "/v1/owners", uuid.NewString(), jsonBody(email, fakePassword))
}

func TestSignup_OverLimit_429_BeforeDatabase(t *testing.T) {
	e := newEnv(t)
	e.withLimits(ratelimit.New(rate.Every(time.Hour/2), 2, e.clk), nil)
	for _, email := range []string{"a@example.com", "b@example.com"} {
		if rec := e.signUpFrom("203.0.113.7:4000", email); rec.Code != http.StatusCreated {
			t.Fatalf("sign-up %s inside the limit: %d %s", email, rec.Code, rec.Body)
		}
	}
	acquired := e.pool.Stat().AcquireCount()
	rec := e.signUpFrom("203.0.113.7:4001", "c@example.com")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1800" {
		t.Fatalf("third sign-up: %d, Retry-After %q; want 429 and 1800", rec.Code, rec.Header().Get("Retry-After"))
	}
	var body api.Error
	decode(t, rec, &body)
	if body.Reason != "too_many_signups" || body.Message != tooManySignups {
		t.Errorf("refusal body %+v", body)
	}
	if n := e.pool.Stat().AcquireCount(); n != acquired {
		t.Errorf("the refused sign-up took %d pool connections, want none", n-acquired)
	}
	if n := e.count("select count(*) from owners"); n != 2 {
		t.Errorf("%d owners, want 2", n)
	}
	if rec := e.signUpFrom("198.51.100.9:4000", "d@example.com"); rec.Code != http.StatusCreated {
		t.Errorf("another address was refused: %d %s", rec.Code, rec.Body)
	}
	if rec := e.postFrom("203.0.113.7:4002", "/v1/sessions", "", jsonBody("a@example.com", fakePassword)); rec.Code != http.StatusOK {
		t.Errorf("log-in from the limited address: %d, want it unlimited", rec.Code)
	}
}

func TestSignup_Concurrent_UnderLimit_OneOwnerPerEmail(t *testing.T) {
	e := newLimitedEnv(t)
	e.withLimits(ratelimit.New(rate.Every(time.Hour/20), 20, e.clk), nil)
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, "/v1/owners", "", uuid.NewString(), jsonBody("g@example.com", fakePassword))
	})
	created, taken := 0, 0
	for _, rec := range replies {
		switch rec.Code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			taken++
		default:
			t.Errorf("unexpected %d %s", rec.Code, rec.Body)
		}
	}
	if created != 1 || taken != 19 {
		t.Errorf("created %d, taken %d; want 1 and 19", created, taken)
	}
	if n := e.count("select count(*) from owners"); n != 1 {
		t.Errorf("%d owner rows", n)
	}
	if rec := e.call(http.MethodPost, "/v1/owners", "", uuid.NewString(), jsonBody("h@example.com", fakePassword)); rec.Code != http.StatusTooManyRequests {
		t.Errorf("the 21st sign-up: %d, want 429", rec.Code)
	}
}

func TestRunner_AgentRate_OverBurst_429_AfterTheKey(t *testing.T) {
	e := newEnv(t)
	token := e.signUpToken("a@example.com")
	agent, other := e.mustCreateAgent(token), e.mustCreateAgent(token)
	e.withLimits(nil, ratelimit.New(5, 2, e.clk))
	for range 5 {
		if rec := e.runner(context.Background(), claimPath, "alw_not-a-key", uuid.NewString(), "{}"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("an unknown key: %d, want 401 before any limiter", rec.Code)
		}
	}
	for i := range 2 {
		if rec := e.runner(context.Background(), claimPath, agent.Key, uuid.NewString(), "{}"); rec.Code != http.StatusNotFound {
			t.Fatalf("claim %d inside the burst: %d %s", i, rec.Code, rec.Body)
		}
	}
	rec := e.runner(context.Background(), claimPath, agent.Key, uuid.NewString(), "{}")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" || reasonOf(t, rec) != "too_many_calls" {
		t.Fatalf("over the burst: %d, Retry-After %q, %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if rec := e.runner(context.Background(), claimPath, other.Key, uuid.NewString(), "{}"); rec.Code != http.StatusNotFound {
		t.Errorf("another agent of the same owner: %d, want its own allowance", rec.Code)
	}
}

func TestSignup_TrustedProxy_LimitsTheForwardedClient(t *testing.T) {
	e := newEnv(t)
	e.deps.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	e.withLimits(ratelimit.New(rate.Every(time.Hour), 1, e.clk), nil)
	signUp := func(remote, forwarded, email string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/owners", strings.NewReader(jsonBody(email, fakePassword)))
		req.RemoteAddr = remote
		req.Header.Set("Idempotency-Key", uuid.NewString())
		req.Header.Set("X-Forwarded-For", forwarded)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := signUp("10.0.0.2:80", "198.51.100.1", "a@example.com"); code != http.StatusCreated {
		t.Fatalf("first client through the proxy: %d", code)
	}
	if code := signUp("10.0.0.2:80", "198.51.100.2", "b@example.com"); code != http.StatusCreated {
		t.Errorf("a second client through the same proxy: %d, want its own allowance", code)
	}
	if code := signUp("203.0.113.7:4000", "198.51.100.3", "c@example.com"); code != http.StatusCreated {
		t.Fatalf("a direct client: %d", code)
	}
	if code := signUp("203.0.113.7:4000", "198.51.100.4", "d@example.com"); code != http.StatusTooManyRequests {
		t.Errorf("a direct client that changed its X-Forwarded-For: %d, want 429", code)
	}
}

const tooManyLogins = "Too many log-in attempts. Try again later."

func (e *env) withLoginLimits(address, email *ratelimit.Limiter) {
	e.deps.LoginAddressLimit, e.deps.LoginEmailLimit = address, email
	e.h = api.NewRouter(e.deps)
}

func (e *env) logInFrom(remote, email string) *httptest.ResponseRecorder {
	return e.postFrom(remote, "/v1/sessions", "", jsonBody(email, fakePassword))
}

// assertLoginRefused checks the one 429 every log-in refusal answers, whichever limit refused it.
func assertLoginRefused(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1800" {
		t.Fatalf("refused log-in: %d, Retry-After %q; want 429 and 1800", rec.Code, rec.Header().Get("Retry-After"))
	}
	var body api.Error
	decode(t, rec, &body)
	if body.Reason != "too_many_logins" || body.Message != tooManyLogins {
		t.Errorf("refusal body %+v", body)
	}
}

func TestLogin_OverAddressLimit_Refused(t *testing.T) {
	e := newEnv(t)
	e.signUpToken("a@example.com")
	e.withLoginLimits(ratelimit.New(rate.Every(time.Hour/2), 2, e.clk), nil)
	for _, email := range []string{"a@example.com", "nobody@example.com"} {
		if rec := e.logInFrom("203.0.113.7:4000", email); rec.Code != http.StatusOK && rec.Code != http.StatusUnauthorized {
			t.Fatalf("log-in %s inside the limit: %d %s", email, rec.Code, rec.Body)
		}
	}
	acquired := e.pool.Stat().AcquireCount()
	assertLoginRefused(t, e.logInFrom("203.0.113.7:4001", "a@example.com"))
	if n := e.pool.Stat().AcquireCount(); n != acquired {
		t.Errorf("the refused log-in took %d pool connections, want none", n-acquired)
	}
	if rec := e.logInFrom("198.51.100.9:4000", "a@example.com"); rec.Code != http.StatusOK {
		t.Errorf("another address was refused: %d %s", rec.Code, rec.Body)
	}
}

// The email limit answers alike for a registered and an unknown email, before any database read, so a 429 never
// tells whether an email exists.
func TestLogin_OverEmailLimit_Refused(t *testing.T) {
	e := newEnv(t)
	e.signUpToken("a@example.com")
	e.withLoginLimits(nil, ratelimit.New(rate.Every(time.Hour/2), 2, e.clk))
	var refused [2]string
	for i, email := range []string{"a@example.com", "never@example.com"} {
		for j, remote := range []string{"203.0.113.1:4000", "203.0.113.2:4000"} {
			if rec := e.logInFrom(remote, email); rec.Code != http.StatusOK && rec.Code != http.StatusUnauthorized {
				t.Fatalf("log-in %d for %s inside the limit: %d %s", j, email, rec.Code, rec.Body)
			}
		}
		acquired := e.pool.Stat().AcquireCount()
		rec := e.logInFrom("203.0.113.3:4000", strings.ToUpper(email[:1])+email[1:])
		assertLoginRefused(t, rec)
		if n := e.pool.Stat().AcquireCount(); n != acquired {
			t.Errorf("the refused log-in for %s took %d pool connections, want none", email, n-acquired)
		}
		refused[i] = rec.Body.String()
	}
	if refused[0] != refused[1] {
		t.Errorf("a known and an unknown email are refused differently:\n%s\n%s", refused[0], refused[1])
	}
	if rec := e.logInFrom("203.0.113.3:4000", "b@example.com"); rec.Code != http.StatusUnauthorized {
		t.Errorf("another email was refused: %d %s", rec.Code, rec.Body)
	}
}
