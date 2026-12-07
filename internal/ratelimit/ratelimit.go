// Package ratelimit limits how often one key, a client address or an agent, may act (ADR 0056). The limiters live in
// this process, so one gateway replica is assumed.
package ratelimit

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/Dentsun/allowance/internal/clock"
)

const (
	idleAfter = 10 * time.Minute
	maxKeys   = 10_000
	// fullRetry is the wait a new key is told when every slot holds a busy limiter.
	fullRetry = time.Minute
)

// Limiter holds one token bucket per key, in a bounded map. A nil *Limiter allows everything, so test rigs leave it out.
type Limiter struct {
	limit rate.Limit
	burst int
	clock clock.Clock
	max   int

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	lim  *rate.Limiter
	last time.Time
}

// New returns a Limiter that gives each key burst tokens, refilled at limit a second.
func New(limit rate.Limit, burst int, clk clock.Clock) *Limiter {
	return &Limiter{limit: limit, burst: burst, clock: clk, max: maxKeys, buckets: map[string]*bucket{}}
}

// Allow takes a token from key's bucket. With none left it takes nothing and returns how long until one is back.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.max {
			l.evict(now)
		}
		// Refusing a new key fails closed; dropping a busy limiter would hand its key a fresh burst.
		if len(l.buckets) >= l.max {
			return false, fullRetry
		}
		b = &bucket{lim: rate.NewLimiter(l.limit, l.burst)}
		l.buckets[key] = b
	}
	b.last = now
	if b.lim.AllowN(now, 1) {
		return true, 0
	}
	return false, time.Duration((1 - b.lim.TokensAt(now)) / float64(l.limit) * float64(time.Second))
}

// evict drops the limiters idle for 10 minutes that are full again. A new limiter starts full, so dropping one never
// loosens a limit: a sign-up limiter at 5 an hour needs an hour to refill, not 10 minutes.
func (l *Limiter) evict(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.last) >= idleAfter && b.lim.TokensAt(now) >= float64(l.burst) {
			delete(l.buckets, k)
		}
	}
}

func (l *Limiter) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// SetRetryAfter sets Retry-After to d in whole seconds, rounded up, and at least 1.
func SetRetryAfter(h http.Header, d time.Duration) {
	h.Set("Retry-After", strconv.FormatInt(max(1, int64((d+time.Second-1)/time.Second)), 10))
}

// ClientIP is the address a request came from: the peer, unless the peer is in trusted; then the rightmost
// X-Forwarded-For address that is not itself trusted. An untrusted peer's header is never read, because a client can
// write anything there; entries left of the first untrusted one are the client's own writing too. A malformed hop, or
// none, gives the peer.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return r.RemoteAddr
	}
	peer = peer.Unmap()
	if !inAny(peer, trusted) {
		return peer.String()
	}
	// A proxy may add its own header line instead of appending to the client's, so every line counts, in order.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		if hop = hop.Unmap(); !inAny(hop, trusted) {
			return hop.String()
		}
	}
	return peer.String()
}

func inAny(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
