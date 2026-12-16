package purchases

import (
	"context"
	"net"
)

// ResolveSellerHosts makes the guarded seller client dial the address names gives a host, as a DNS answer would, so a
// test can name a host that resolves to any address. The guard still checks the address dialed.
func (s *Service) ResolveSellerHosts(names map[string]string) {
	s.guarded = newSellerClient(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(addr); err == nil && names[host] != "" {
			addr = net.JoinHostPort(names[host], port)
		}
		return guardedDialer.DialContext(ctx, network, addr)
	})
}
