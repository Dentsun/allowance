package events

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

const sendTimeout = 10 * time.Second

// Ranges the address check refuses beyond what netip classifies: this network (0.0.0.0/8), carrier-grade NAT, IETF
// protocol assignments, benchmarking and reserved IPv4 space, and the IPv6 ranges that map to or embed an IPv4 address or
// are not global: IPv4-compatible (::/96), NAT64 (64:ff9b::/96 and 64:ff9b:1::/48), 6to4, Teredo and site-local.
var refusedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("fec0::/10"),
}

var errRefusedAddress = errors.New("events: the address is not a public one")

// guard is a net.Dialer Control hook. It sees the address actually being dialed, so a name that resolves to a public
// address at one lookup and an internal one at the next is caught on the connection that matters.
func guard(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errRefusedAddress
	}
	ip := ap.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return errRefusedAddress
	}
	for _, p := range refusedRanges {
		if p.Contains(ip) {
			return errRefusedAddress
		}
	}
	return nil
}

// NewClient returns the HTTP client that sends webhooks. It uses no proxy, follows no redirect, gives up after 10
// seconds and is not traced, so the owner's URL reaches no span and nothing about the gateway reaches the receiver.
// Unless local, it refuses to connect to a non-public address (ADR 0091). The seller, issuer and chain clients reach
// private hosts on purpose and are not changed.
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
