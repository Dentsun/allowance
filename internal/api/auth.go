package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/owners"
)

type ctxKey int

const (
	ownerKey ctxKey = iota
	txKey
	agentKey // the db.Agent a runner route authenticated
)

// publicRoutes are the only /v1 routes served without a token; every other route is denied by default.
var publicRoutes = map[string]bool{
	http.MethodPost + " /v1/owners":   true,
	http.MethodPost + " /v1/sessions": true,
}

func routePattern(r *http.Request) string {
	return chi.RouteContext(r.Context()).RoutePattern()
}

func ownerFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(ownerKey).(uuid.UUID)
	return id, ok
}

// guard answers 401 unless the route is public or carries a valid bearer token. Every failure looks the same.
func guard(tokens *owners.Tokens) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if publicRoutes[r.Method+" "+routePattern(r)] {
				next.ServeHTTP(w, r)
				return
			}
			scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
				writeUnauthorized(w)
				return
			}
			owner, err := tokens.Verify(token)
			if err != nil {
				writeUnauthorized(w)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ownerKey, owner)))
		})
	}
}
