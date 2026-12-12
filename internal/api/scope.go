package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/db"
)

// scopeRule says whether the caller may address the resource a route parameter names. param is the chi parameter
// the rule reads and value is what the path held in it.
type scopeRule struct {
	prefix string
	param  string
	owns   func(ctx context.Context, q *db.Queries, value string, owner uuid.UUID) (bool, error)
}

// byID adapts a lookup keyed on a UUID. A value that is not a UUID is owned by no one.
func byID(owns func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error)) func(context.Context, *db.Queries, string, uuid.UUID) (bool, error) {
	return func(ctx context.Context, q *db.Queries, value string, owner uuid.UUID) (bool, error) {
		id, err := uuid.Parse(value)
		if err != nil {
			return false, nil
		}
		return owns(ctx, q, id, owner)
	}
}

// scopeRules is the one table of owner scopes: every /v1 route with a path parameter must match a prefix here. known is
// every issuer adapter the gateway has.
func scopeRules(known map[string]bool) []scopeRule {
	return []scopeRule{
		{"/v1/agents/{id}", "id", byID(func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error) {
			return q.AgentBelongsToOwner(ctx, db.AgentBelongsToOwnerParams{ID: id, OwnerID: owner})
		})},
		{"/v1/purchases/{id}", "id", byID(func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error) {
			return q.PurchaseBelongsToOwner(ctx, db.PurchaseBelongsToOwnerParams{ID: id, OwnerID: owner})
		})},
		// A connection is addressed by an issuer name, not an ID, and its row key is (the caller, the name): every query
		// takes the owner from the token, so another owner's connection cannot be named at all. All that is left to
		// check is that the name is an issuer adapter that exists, so an unknown one is a 404 before any key or body is read.
		// A known adapter that is switched off passes, so a leftover connection can still be read and removed.
		{"/v1/issuer-connections/{issuer}", "issuer", func(_ context.Context, _ *db.Queries, name string, _ uuid.UUID) (bool, error) {
			return known[name], nil
		}},
	}
}

func scopeRuleFor(rules []scopeRule, pattern string) (scopeRule, bool) {
	for _, rule := range rules {
		if pattern == rule.prefix || strings.HasPrefix(pattern, rule.prefix+"/") {
			return rule, true
		}
	}
	return scopeRule{}, false
}

// scope answers 404 when the path parameter does not name something the caller may address. An unknown, a malformed and another
// owner's ID get the same answer, so a caller cannot tell which IDs exist. Handlers still filter by owner.
func scope(pool *pgxpool.Pool, known map[string]bool) func(http.Handler) http.Handler {
	rules := scopeRules(known)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rule, ok := scopeRuleFor(rules, routePattern(r))
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			owner, _ := ownerFrom(r.Context())
			owned, err := rule.owns(r.Context(), db.New(pool), chi.URLParam(r, rule.param), owner)
			if err != nil {
				writeInternal(w, r, "scope: owner check failed", err)
				return
			}
			if !owned {
				writeError(w, http.StatusNotFound, reasonNotFound)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
