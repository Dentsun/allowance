// Package mcpclient opens MCP client sessions the way every runner and test here does: Streamable HTTP, no
// standalone event stream (the gateway is stateless), and an optional bearer key on every request.
package mcpclient

import (
	"context"
	"net/http"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// Connect opens a session on the MCP endpoint. An empty key sends no Authorization header.
func Connect(ctx context.Context, endpoint, key string, timeout time.Duration) (*sdk.ClientSession, error) {
	client := &http.Client{Timeout: timeout}
	if key != "" {
		client.Transport = bearer{key}
	}
	return ConnectClient(ctx, endpoint, client)
}

// ConnectClient opens a session on the MCP endpoint through the caller's HTTP client, which adds its own headers.
func ConnectClient(ctx context.Context, endpoint string, client *http.Client) (*sdk.ClientSession, error) {
	transport := &sdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true}
	return sdk.NewClient(&sdk.Implementation{Name: "allowance-runner", Version: "v0"}, nil).Connect(ctx, transport, nil)
}

// Text joins the text blocks of a tool result.
func Text(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
