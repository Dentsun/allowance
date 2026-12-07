package scenario

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// rememberOrder keeps the order a pay_checkout reply names under its session, for a later shop step. A reply with no
// order (a decline) keeps nothing.
func (x *run) rememberOrder(session string, reply any) {
	if m, ok := reply.(map[string]any); ok {
		if id, ok := m["order_id"].(string); ok && id != "" {
			x.orders[session] = id
		}
	}
}

// shopStep ships or refunds the order of a session at Shop3's admin routes. Each call carries a fresh Idempotency-Key.
func (x *run) shopStep(ctx context.Context, a ShopAction) error {
	session, verb := a.Ship, "ship"
	if a.Refund != "" {
		session, verb = a.Refund, "refund"
	}
	order, ok := x.orders[session]
	switch {
	case !ok:
		return fmt.Errorf("session %q has no approved order to %s: an earlier pay_checkout step must be approved", session, verb)
	case x.Shop == "" || x.ShopAdminKey == "":
		return errors.New("a shop step needs the runner's Shop URL and ShopAdminKey")
	}
	return adminPost(ctx, x.Shop+"/v1/orders/"+url.PathEscape(order)+"/"+verb, x.ShopAdminKey)
}

// adminPost calls one of Shop3's admin routes with the admin key. Its error names the route and the status, never the
// reply.
func adminPost(ctx context.Context, target, adminKey string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminKey)
	req.Header.Set("Idempotency-Key", "scenario-"+uuid.NewString())
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req) //nolint:gosec // the shop URL is the test's own setting
	if err != nil {
		return fmt.Errorf("shop %s: %w", req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("shop %s answered %d", req.URL.Path, resp.StatusCode)
	}
	return nil
}
