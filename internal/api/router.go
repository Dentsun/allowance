package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/owners"
)

const maxBodyBytes = 1 << 20

// Deps is what the router needs. Pool and Tokens may be nil in tests that never reach them.
type Deps struct {
	Ready          Pinger
	Pool           *pgxpool.Pool
	Tokens         *owners.Tokens
	FingerprintKey []byte
}

// NewRouter returns the gateway's routes: /healthz and /readyz, and the /v1 API behind its middlewares.
func NewRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, reasonNotFound) })
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, reasonMethodNotAllowed)
	})
	r.Get("/healthz", healthz)
	r.Get("/readyz", readyz(d.Ready))

	srv := &server{pool: d.Pool, tokens: d.Tokens}
	// A group, not ChiServerOptions.Middlewares: the generated wrapper binds parameters before those run,
	// so a missing header would answer 400 where an unauthenticated caller must get 401.
	r.Group(func(v1 chi.Router) {
		v1.Use(limitBody, guard(d.Tokens), scope(d.Pool), idempotency(d.Pool, d.FingerprintKey))
		HandlerWithOptions(srv, ChiServerOptions{
			BaseRouter: v1,
			ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, _ error) {
				writeError(w, http.StatusBadRequest, reasonInvalidRequest)
			},
		})
	})
	return r
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}
