package api

import (
	"net/http"
	"net/netip"

	"github.com/Dentsun/allowance/internal/ratelimit"
)

// limitAddress refuses a call to route (method and pattern) over its client address's limit. It runs before the
// idempotency transaction, so a refused sign-up or log-in takes no pool connection and hashes no password.
func limitAddress(route, reason string, l *ratelimit.Limiter, trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method+" "+routePattern(r) == route {
				if ok, retry := l.Allow(ratelimit.ClientIP(r, trusted)); !ok {
					ratelimit.SetRetryAfter(w.Header(), retry)
					writeError(w, http.StatusTooManyRequests, reason)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// limitAgent refuses a runner call over its agent's limit. It runs after runnerAuth, so an unknown key is a 401 first.
func limitAgent(l *ratelimit.Limiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ok, retry := l.Allow(agentFrom(r.Context()).ID.String()); !ok {
				ratelimit.SetRetryAfter(w.Header(), retry)
				writeError(w, http.StatusTooManyRequests, reasonTooManyCalls)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
