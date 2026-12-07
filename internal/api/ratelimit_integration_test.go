//go:build integration

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	agent := e.mustCreateAgent(token)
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
}
