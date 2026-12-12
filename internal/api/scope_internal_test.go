package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestEveryParameterisedV1RouteHasAnOwnerScope(t *testing.T) {
	seen := 0
	err := chi.Walk(NewRouter(Deps{}).(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/v1/") && strings.Contains(route, "{") {
			seen++
			if _, ok := scopeRuleFor(scopeRules(nil), route); !ok {
				t.Errorf("%s %s has no owner scope rule", method, route)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("walk found no parameterised /v1 route")
	}
}
