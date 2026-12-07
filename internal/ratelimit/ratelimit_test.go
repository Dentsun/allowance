package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/Dentsun/allowance/internal/clock"
)

var t0 = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func TestAgentRate_IsolatedPerAgent(t *testing.T) {
	l := New(5, 3, clock.NewFake(t0))
	for i := range 3 {
		if ok, _ := l.Allow("agent-a"); !ok {
			t.Fatalf("call %d of agent a refused inside its burst", i)
		}
	}
	if ok, _ := l.Allow("agent-a"); ok {
		t.Fatal("agent a passed its burst")
	}
	for i := range 3 {
		if ok, _ := l.Allow("agent-b"); !ok {
			t.Fatalf("agent b's call %d refused after agent a spent its own burst", i)
		}
	}
}

func TestAgentRate_ConcurrentBurst_NeverExceedsBurst(t *testing.T) {
	const burst = 20
	l := New(5, burst, clock.NewFake(t0)) // the clock never moves, so no token comes back during the burst
	var passed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 100 {
		wg.Go(func() {
			<-start
			if ok, _ := l.Allow("agent"); ok {
				passed.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if passed.Load() != burst {
		t.Errorf("%d of 100 concurrent calls passed, want exactly the burst of %d", passed.Load(), burst)
	}
}

func TestAgentRate_RefusalSaysWhenATokenIsBack_AndTakesNone(t *testing.T) {
	clk := clock.NewFake(t0)
	l := New(rate.Every(time.Hour/5), 5, clk) // the sign-up default: 5 an hour, a burst of 5
	for range 5 {
		l.Allow("203.0.113.7")
	}
	ok, retry := l.Allow("203.0.113.7")
	if ok || retry != 12*time.Minute {
		t.Fatalf("over the burst: ok %v, retry %v, want a refusal for 12m", ok, retry)
	}
	// Refusals must not run the bucket into debt, or a client that keeps retrying would never get through.
	for range 50 {
		l.Allow("203.0.113.7")
	}
	clk.Advance(12 * time.Minute)
	if ok, _ := l.Allow("203.0.113.7"); !ok {
		t.Error("refused 12 minutes after the last token was spent, though refusals take no token")
	}
}

func TestAgentRate_IdleLimitersEvicted(t *testing.T) {
	clk := clock.NewFake(t0)
	l := New(5, 2, clk)
	l.max = 3
	for _, k := range []string{"a", "b", "c"} {
		l.Allow(k)
	}
	if ok, _ := l.Allow("d"); ok {
		t.Error("a fourth key passed while the map was full of busy limiters")
	}
	clk.Advance(10 * time.Minute)
	if ok, _ := l.Allow("d"); !ok {
		t.Error("a fourth key was refused after the others were idle for 10 minutes")
	}
	if n := l.len(); n > 3 {
		t.Errorf("%d limiters kept, want at most 3", n)
	}
}

func TestSignupRate_IdleButNotRefilled_IsKept(t *testing.T) {
	clk := clock.NewFake(t0)
	l := New(rate.Every(time.Hour/5), 5, clk)
	l.max = 1
	for range 5 {
		l.Allow("203.0.113.7")
	}
	clk.Advance(11 * time.Minute)
	l.Allow("198.51.100.9") // a new key while the map is full tries to evict
	if ok, _ := l.Allow("203.0.113.7"); ok {
		t.Error("an address that spent its burst got a fresh one after 11 idle minutes")
	}
}

func TestNilLimiter_AllowsEverything(t *testing.T) {
	var l *Limiter
	if ok, _ := l.Allow("anyone"); !ok {
		t.Error("a nil limiter refused")
	}
}

func TestSetRetryAfter_WholeSecondsRoundedUp(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "1", 200 * time.Millisecond: "1", time.Second: "1", 1500 * time.Millisecond: "2", 12 * time.Minute: "720"} {
		h := http.Header{}
		SetRetryAfter(h, d)
		if got := h.Get("Retry-After"); got != want {
			t.Errorf("%v: Retry-After %q, want %q", d, got, want)
		}
	}
}

func request(remote string, forwarded ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/owners", nil)
	r.RemoteAddr = remote
	for _, f := range forwarded {
		r.Header.Add("X-Forwarded-For", f)
	}
	return r
}

var proxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}

func TestClientIP_UntrustedPeer_IgnoresForwardedFor(t *testing.T) {
	for _, trusted := range [][]netip.Prefix{nil, proxies} {
		if got := ClientIP(request("203.0.113.7:4444", "198.51.100.1"), trusted); got != "203.0.113.7" {
			t.Errorf("trusted %v: client %q, want the peer 203.0.113.7", trusted, got)
		}
	}
}

func TestClientIP_TrustedProxy_RightmostUntrusted(t *testing.T) {
	cases := []struct {
		name string
		r    *http.Request
		want string
	}{
		{"one proxy", request("10.0.0.2:80", "198.51.100.1"), "198.51.100.1"},
		{"a client-written entry left of the real one", request("10.0.0.2:80", "6.6.6.6, 198.51.100.1"), "198.51.100.1"},
		{"two trusted hops", request("10.0.0.2:80", "198.51.100.1, 10.0.0.9"), "198.51.100.1"},
		{"a second header line the proxy added", request("10.0.0.2:80", "6.6.6.6", "198.51.100.1"), "198.51.100.1"},
		{"an IPv4-mapped proxy", request("[::ffff:10.0.0.2]:80", "198.51.100.1"), "198.51.100.1"},
		{"an IPv6 proxy", request("[fd00::1]:80", "2001:db8::7"), "2001:db8::7"},
		{"no header", request("10.0.0.2:80"), "10.0.0.2"},
		{"every hop trusted", request("10.0.0.2:80", "10.0.0.3"), "10.0.0.2"},
		{"a malformed hop", request("10.0.0.2:80", "198.51.100.1, not-an-ip"), "10.0.0.2"},
	}
	for _, c := range cases {
		if got := ClientIP(c.r, proxies); got != c.want {
			t.Errorf("%s: client %q, want %q", c.name, got, c.want)
		}
	}
}
