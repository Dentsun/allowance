package purchases

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/netguard"
)

// countingServer answers 200 to every request and counts them.
func countingServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if h != nil {
			h(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func serviceWith(cfg Settings) *Service {
	return NewService(nil, clock.System{}, nil, nil, nil, nil, cfg)
}

// ADR 0098: a host the operator lists is trusted and reached over the plain client, outside local mode too; a host on
// neither list is refused at connect time.
func TestSellerGuard_ListedPrivateHostIsReached(t *testing.T) {
	srv, hits := countingServer(t, nil)
	url := strings.Replace(srv.URL, "127.0.0.1", "LocalHost", 1) + "/v1/merchant"
	for _, tc := range []struct {
		name string
		cfg  Settings
	}{
		{"private hosts", Settings{PrivateHosts: []string{"localhost"}}},
		{"plain-http hosts", Settings{HTTPHosts: []string{"localhost"}}},
	} {
		reply, err := serviceWith(tc.cfg).call(context.Background(), request{method: http.MethodGet, url: url}, "", firstCallTimeout)
		if err != nil || reply.status != http.StatusOK {
			t.Errorf("%s: status %d, err %v; want the listed host reached", tc.name, reply.status, err)
		}
	}
	if _, err := serviceWith(Settings{PrivateHosts: []string{"other.internal"}}).call(context.Background(), request{method: http.MethodGet, url: url}, "", firstCallTimeout); !errors.Is(err, netguard.ErrRefused) {
		t.Errorf("an unlisted host: err %v, want the guard's refusal", err)
	}
	if hits.Load() != 2 {
		t.Errorf("the seller saw %d requests, want 2", hits.Load())
	}
}

// ADR 0098: in local mode every seller call is made as before, with no address check.
func TestSellerGuard_LocalModeUnchanged(t *testing.T) {
	srv, hits := countingServer(t, nil)
	s := serviceWith(Settings{Local: true})
	if s.guarded != s.client {
		t.Fatal("a local gateway must use one seller client for every host")
	}
	reply, err := s.call(context.Background(), request{method: http.MethodGet, url: strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)}, "", firstCallTimeout)
	if err != nil || reply.status != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d, err %v, %d hits; want the unlisted local seller reached", reply.status, err, hits.Load())
	}
}

// ADR 0098: the payment provider's URL is the operator's, so the token call is not guarded even on a loopback address.
func TestSellerGuard_ProviderURLNotGuarded(t *testing.T) {
	expires := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	srv, hits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"spt_test","expires_at":"` + expires.Format(time.RFC3339) + `"}`))
	})
	s := serviceWith(Settings{})
	var tr tokenRequest
	tr.Allowance.ExpiresAt = expires
	token, refusal := s.paymentToken(context.Background(), srv.URL, uuid.New(), tr)
	if token != "spt_test" || refusal != "" || hits.Load() != 1 {
		t.Fatalf("token %q, refusal %q, %d hits; want the provider on 127.0.0.1 reached", token, refusal, hits.Load())
	}
	if _, err := s.call(context.Background(), request{method: http.MethodGet, url: srv.URL}, "", firstCallTimeout); !errors.Is(err, netguard.ErrRefused) {
		t.Fatalf("the same address as a seller: err %v, want the guard's refusal", err)
	}
}
