package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/owners"
)

var (
	testKey = bytes.Repeat([]byte("k"), 32)
	t0      = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
)

// unitRouter has no database: the guard answers before any query, which is what these tests check.
func unitRouter(t *testing.T) (http.Handler, *owners.Tokens) {
	t.Helper()
	tokens, err := owners.NewTokens(testKey, clock.NewFake(t0))
	if err != nil {
		t.Fatal(err)
	}
	return api.NewRouter(api.Deps{Tokens: tokens, FingerprintKey: testKey}), tokens
}

func do(h http.Handler, method, path, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func errorReason(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Reason, Message string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not an error JSON: %q", rec.Body.String())
	}
	if body.Message == "" {
		t.Errorf("error has no message: %q", rec.Body.String())
	}
	return body.Reason
}

func TestUnknownPathIsJSON404(t *testing.T) {
	h, _ := unitRouter(t)
	for _, path := range []string{"/nope", "/v1/nope"} {
		rec := do(h, http.MethodGet, path, "")
		if rec.Code != http.StatusNotFound || errorReason(t, rec) != "not_found" {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestWrongMethodIsJSON405(t *testing.T) {
	h, _ := unitRouter(t)
	rec := do(h, http.MethodPut, "/v1/owners/me", "")
	if rec.Code != http.StatusMethodNotAllowed || errorReason(t, rec) != "method_not_allowed" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func v1Routes(t *testing.T, h http.Handler) [][2]string {
	t.Helper()
	var routes [][2]string
	err := chi.Walk(h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/v1/") {
			routes = append(routes, [2]string{method, strings.ReplaceAll(route, "{id}", uuid.NewString())})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) < 12 {
		t.Fatalf("walk found %d /v1 routes, want at least 12", len(routes))
	}
	return routes
}

func TestV1_EveryRouteButSignUpAndLoginNeedsAToken(t *testing.T) {
	h, _ := unitRouter(t)
	for _, r := range v1Routes(t, h) {
		method, path := r[0], r[1]
		rec := do(h, method, path, "")
		public := (method == http.MethodPost && (path == "/v1/owners" || path == "/v1/sessions"))
		if public {
			if rec.Code == http.StatusUnauthorized {
				t.Errorf("%s %s is public but answered 401", method, path)
			}
			continue
		}
		if rec.Code != http.StatusUnauthorized || errorReason(t, rec) != "unauthorized" {
			t.Errorf("%s %s without a token: %d %s", method, path, rec.Code, rec.Body)
		}
	}
}

func TestV1_BadTokensAre401(t *testing.T) {
	h, tokens := unitRouter(t)
	good, _, err := tokens.Issue(uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	sign := func(method jwt.SigningMethod, key any, c jwt.RegisteredClaims) string {
		s, err := jwt.NewWithClaims(method, c).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	claims := func(mod func(*jwt.RegisteredClaims)) jwt.RegisteredClaims {
		c := jwt.RegisteredClaims{
			Issuer: "allowance", Subject: uuid.NewString(),
			IssuedAt: jwt.NewNumericDate(t0), ExpiresAt: jwt.NewNumericDate(t0.Add(time.Minute)),
		}
		mod(&c)
		return c
	}
	keep := func(*jwt.RegisteredClaims) {}
	cases := map[string]string{
		"missing header":     "",
		"wrong scheme":       "Basic " + good,
		"no scheme":          good,
		"empty bearer":       "Bearer ",
		"not a jwt":          "Bearer abc.def",
		"other key":          "Bearer " + sign(jwt.SigningMethodHS256, bytes.Repeat([]byte("x"), 32), claims(keep)),
		"HS512":              "Bearer " + sign(jwt.SigningMethodHS512, testKey, claims(keep)),
		"alg none":           "Bearer " + sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, claims(keep)),
		"expired":            "Bearer " + sign(jwt.SigningMethodHS256, testKey, claims(func(c *jwt.RegisteredClaims) { c.ExpiresAt = jwt.NewNumericDate(t0.Add(-time.Second)) })),
		"wrong issuer":       "Bearer " + sign(jwt.SigningMethodHS256, testKey, claims(func(c *jwt.RegisteredClaims) { c.Issuer = "other" })),
		"subject not a uuid": "Bearer " + sign(jwt.SigningMethodHS256, testKey, claims(func(c *jwt.RegisteredClaims) { c.Subject = "owner-1" })),
	}
	var want *httptest.ResponseRecorder
	for name, authorization := range cases {
		rec := do(h, http.MethodGet, "/v1/owners/me", authorization)
		if rec.Code != http.StatusUnauthorized || errorReason(t, rec) != "unauthorized" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			continue
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("%s: WWW-Authenticate = %q", name, got)
		}
		if want == nil {
			want = rec
		} else if rec.Body.String() != want.Body.String() {
			t.Errorf("%s: body differs from the others: %s vs %s", name, rec.Body, want.Body)
		}
	}
}

func TestMCP_MountedOutsideTheOwnerAPI(t *testing.T) {
	tokens, err := owners.NewTokens(testKey, clock.NewFake(t0))
	if err != nil {
		t.Fatal(err)
	}
	var sawBody int
	mcp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sawBody = len(b)
		w.WriteHeader(http.StatusTeapot)
	})
	h := api.NewRouter(api.Deps{Tokens: tokens, FingerprintKey: testKey, MCP: mcp})

	// No owner token and no Idempotency-Key are needed: the handler does its own auth.
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot || sawBody != 2 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("POST /mcp = %d, body %d bytes, Cache-Control %q", rec.Code, sawBody, rec.Header().Get("Cache-Control"))
	}

	// The body limit still applies.
	big := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(strings.Repeat("a", 1<<20+1)))
	var readErr error
	limited := api.NewRouter(api.Deps{Tokens: tokens, FingerprintKey: testKey, MCP: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
	})})
	limited.ServeHTTP(httptest.NewRecorder(), big)
	if readErr == nil {
		t.Error("a body over 1 MiB was read in full")
	}

	// Without a handler the path does not exist.
	plain, _ := unitRouter(t)
	if rec := do(plain, http.MethodPost, "/mcp", ""); rec.Code != http.StatusNotFound {
		t.Errorf("POST /mcp with no MCP handler = %d, want 404", rec.Code)
	}
}
