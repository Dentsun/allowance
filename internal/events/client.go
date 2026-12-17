package events

import (
	"net"
	"net/http"
	"time"

	"github.com/Dentsun/allowance/internal/netguard"
)

const sendTimeout = 10 * time.Second

// guard is the shared connect-time address check (ADR 0091, ADR 0098).
var guard = netguard.Control

// NewClient returns the HTTP client that sends webhooks. It uses no proxy, follows no redirect, gives up after 10
// seconds and is not traced, so the owner's URL reaches no span and nothing about the gateway reaches the receiver.
// Unless local, it refuses to connect to a non-public address (ADR 0091).
func NewClient(local bool) *http.Client {
	dialer := &net.Dialer{Timeout: sendTimeout}
	if !local {
		dialer.Control = guard
	}
	return &http.Client{
		Timeout:       sendTimeout,
		Transport:     &http.Transport{Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: sendTimeout, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
