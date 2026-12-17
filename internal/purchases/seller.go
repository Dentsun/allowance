package purchases

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Dentsun/allowance/internal/netguard"
	"github.com/Dentsun/allowance/internal/telemetry"
	"github.com/Dentsun/allowance/internal/x402"
)

const (
	maxSellerRead    = 1 << 20 // the most the gateway reads from a seller
	maxStoredBody    = 32 << 10
	maxHeaderBytes   = 64 << 10
	firstCallTimeout = 10 * time.Second
)

// guardedDialer is http.DefaultTransport's dialer with the connect-time address check (ADR 0098).
var guardedDialer = &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: netguard.Control}

// newSellerClient returns a client that follows no redirect (a 3xx is returned as the seller's reply) and
// ignores proxy settings in the environment. A non-nil dial replaces the transport's dialer.
func newSellerClient(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.MaxResponseHeaderBytes = maxHeaderBytes
	if dial != nil {
		t.DialContext = dial
	}
	return &http.Client{
		Transport:     telemetry.Transport(t),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type sellerReply struct {
	status int
	header http.Header
	body   []byte
}

// call sends a request to a seller, with the request's headers and the payment header when there is one, and reads at
// most 1 MiB of the reply. The timeout covers the whole exchange, body included. A host the operator did not list goes
// through the guarded client, unless r is the operator's own URL (ADR 0098).
func (s *Service) call(ctx context.Context, r request, paymentHeader string, timeout time.Duration) (sellerReply, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, body)
	if err != nil {
		return sellerReply{}, err
	}
	if r.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	if paymentHeader != "" {
		req.Header.Set(x402.HeaderSignature, paymentHeader)
	}
	client := s.guarded
	if r.operator || slices.Contains(s.trusted, strings.ToLower(req.URL.Hostname())) {
		client = s.client
	}
	resp, err := client.Do(req)
	if err != nil {
		if op := (*net.OpError)(nil); errors.Is(err, netguard.ErrRefused) && errors.As(err, &op) && op.Addr != nil {
			slog.WarnContext(ctx, "purchases: refused a seller at a non-public address", "host", req.URL.Hostname(), "address", op.Addr.String())
		}
		return sellerReply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSellerRead))
	if err != nil {
		return sellerReply{}, err
	}
	return sellerReply{status: resp.StatusCode, header: resp.Header, body: b}, nil
}

// response keeps the reply as data: the body is cut at 32 KB (Truncated says so) and stored as text when it is UTF-8 without a NUL
// byte (Postgres JSON cannot hold one), else as base64.
func (r sellerReply) response() SellerResponse {
	out := SellerResponse{Status: r.status, ContentType: r.header.Get("Content-Type"), Truncated: len(r.body) > maxStoredBody}
	body := r.body
	if len(body) > maxStoredBody {
		body = body[:maxStoredBody]
		// The cut may split a rune; step back to its start so valid text stays text.
		for i := 0; i < utf8.UTFMax-1 && !utf8.Valid(body); i++ {
			body = body[:len(body)-1]
		}
	}
	if utf8.Valid(body) && !strings.ContainsRune(string(body), 0) {
		out.Body = string(body)
		return out
	}
	out.Body, out.Encoding = base64.StdEncoding.EncodeToString(r.body[:min(len(r.body), maxStoredBody)]), "base64"
	return out
}
