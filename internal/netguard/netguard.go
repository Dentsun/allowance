// Package netguard refuses connections to addresses that are not public. Its Control hook serves the webhook client
// (ADR 0091) and the client for seller hosts the agent names (ADR 0098).
package netguard

import (
	"errors"
	"net/netip"
	"syscall"
)

// Ranges the address check refuses beyond what netip classifies: this network (0.0.0.0/8), carrier-grade NAT, IETF
// protocol assignments, benchmarking and reserved IPv4 space, and the IPv6 ranges that map to or embed an IPv4 address or
// are not global: IPv4-compatible (::/96), NAT64 (64:ff9b::/96 and 64:ff9b:1::/48), 6to4, Teredo and site-local.
var refusedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("fec0::/10"),
}

// ErrRefused is the error a refused connection wraps.
var ErrRefused = errors.New("netguard: the address is not a public one")

// Control is a net.Dialer Control hook. It sees the address actually being dialed, so a name that resolves to a public
// address at one lookup and an internal one at the next is caught on the connection that matters.
func Control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return ErrRefused
	}
	ip := ap.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return ErrRefused
	}
	for _, p := range refusedRanges {
		if p.Contains(ip) {
			return ErrRefused
		}
	}
	return nil
}
