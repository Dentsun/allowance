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

type scopeRule struct {
	prefix string
	owns   func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error)
}

// scopeRules is the one table of owner scopes: every /v1 route with an {id} must match a prefix here.
var scopeRules = []scopeRule{
	{"/v1/agents/{id}", func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error) {
		return q.AgentBelongsToOwner(ctx, db.AgentBelongsToOwnerParams{ID: id, OwnerID: owner})
	}},
	{"/v1/purchases/{id}", func(ctx context.Context, q *db.Queries, id, owner uuid.UUID) (bool, error) {
		return q.PurchaseBelongsToOwner(ctx, db.PurchaseBelongsToOwnerParams{ID: id, OwnerID: owner})
	}},
}

func scopeRuleFor(pattern string) (scopeRule, bool) {
	for _, rule := range scopeRules {
		if pattern == rule.prefix || strings.HasPrefix(pattern, rule.prefix+"/") {
			return rule, true
		}
	}
	return scopeRule{}, false
}

// scope answers 404 when the {id} in the path is not the caller's. An unknown, a malformed and another
// owner's ID get the same answer, so a caller cannot tell which IDs exist. Handlers still filter by owner.
func scope(pool *pgxpool.Pool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rule, ok := scopeRuleFor(routePattern(r))
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			owner, _ := ownerFrom(r.Context())
			id, err := uuid.Parse(chi.URLParam(r, "id"))
			if err != nil {
				writeError(w, http.StatusNotFound, reasonNotFound)
				return
			}
			owned, err := rule.owns(r.Context(), db.New(pool), id, owner)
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
