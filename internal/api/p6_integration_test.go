//go:build integration

package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

func (e *env) insertAgent(owner uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	u := uuid.NewString()
	err := e.pool.QueryRow(context.Background(),
		`insert into agents (owner_id, name, key_hash, key_prefix, wallet_address, wallet_key_ref)
		 values ($1, 'test agent', $2, 'alw_test', $3, $4) returning id`,
		owner, []byte(u), "0x"+u, u).Scan(&id)
	if err == nil {
		_, err = e.pool.Exec(context.Background(), "insert into rules (agent_id, per_purchase_micro, daily_micro) values ($1, 1000000, 5000000)", id)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) insertPurchase(agent uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	err := e.pool.QueryRow(context.Background(),
		`insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status)
		 values ($1, 'seller.test', 'x402', 'wallet', $2, 1500000, 'USDC', 'approved') returning id`,
		agent, uuid.NewString()).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// routesUnder lists "METHOD route" for every registered route that starts with prefix.
func (e *env) routesUnder(prefix string) [][2]string {
	e.t.Helper()
	var routes [][2]string
	err := chi.Walk(e.h.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, prefix) {
			routes = append(routes, [2]string{method, route})
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if len(routes) == 0 {
		e.t.Fatalf("no routes under %s", prefix)
	}
	return routes
}

// checkScope calls every route under prefix as A: B's ID, an unknown ID and a malformed ID must give one
// identical 404, and A's own ID must reach the handler (neither 404 nor 500). {task} is a task of A's own ID, so only
// the scope can refuse it. Each call has a short deadline, because the activity stream never ends on its own.
func (e *env) checkScope(prefix, token string, own, foreign uuid.UUID) {
	e.t.Helper()
	task := ""
	for _, r := range e.routesUnder(prefix) {
		if task == "" && strings.Contains(r[1], "{task}") {
			task = e.insertTask(own).String()
		}
		call := func(id string) (int, string) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			rec := e.callCtx(ctx, r[0], strings.NewReplacer("{id}", id, "{task}", task).Replace(r[1]), token, uuid.NewString(), "")
			return rec.Code, rec.Body.String()
		}
		code, want := call(uuid.NewString())
		if code != http.StatusNotFound || !strings.Contains(want, `"not_found"`) {
			e.t.Errorf("%s %s unknown id: %d %s", r[0], r[1], code, want)
		}
		for name, id := range map[string]string{"foreign": foreign.String(), "malformed": "not-a-uuid"} {
			if c, b := call(id); c != code || b != want {
				e.t.Errorf("%s %s %s id: %d %s, want the unknown-id answer %d %s", r[0], r[1], name, c, b, code, want)
			}
		}
		if c, b := call(own.String()); c == http.StatusNotFound || c == http.StatusInternalServerError {
			e.t.Errorf("%s %s own id: %d %s, want the handler to answer without an error", r[0], r[1], c, b)
		}
	}
}

func TestP6_OwnerProfileIsTheCallersOnly(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	var o api.Owner
	decode(t, e.call(http.MethodGet, "/v1/owners/me", a, "", ""), &o)
	if o.Id != aID {
		t.Errorf("A read %s, want itself", o.Id)
	}
	rec := e.call(http.MethodPatch, "/v1/owners/me", a, "k", `{"delivery_address":"0x1111111111111111111111111111111111111111"}`)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got string
	if err := e.pool.QueryRow(context.Background(), "select delivery_address from owners where id = $1", bID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("A's PATCH changed B's row to %q", got)
	}
}

func TestP6_AnotherOwnersAgentIs404(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	e.checkScope("/v1/agents/{id}", a, e.insertAgent(aID), e.insertAgent(bID))
}

func TestP6_AnotherOwnersPurchaseIs404(t *testing.T) {
	e := newEnv(t)
	aID, a := e.signUp("a@example.com")
	bID, _ := e.signUp("b@example.com")
	own := e.insertPurchase(e.insertAgent(aID))
	foreign := e.insertPurchase(e.insertAgent(bID))
	e.checkScope("/v1/purchases/{id}", a, own, foreign)
}

func TestV1_MutatingRoutesNeedAnIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	ownerID, token := e.signUp("a@example.com")
	agent := e.insertAgent(ownerID)
	purchase := e.insertPurchase(agent)
	n := 0
	for _, r := range e.routesUnder("/v1/") {
		method := r[0]
		if method == http.MethodGet || (method == http.MethodPost && r[1] == "/v1/sessions") {
			continue
		}
		n++
		id := agent
		if strings.HasPrefix(r[1], "/v1/purchases/") {
			id = purchase // the scope check answers 404 for an ID that is not the owner's, before the key is read
		}
		path := strings.NewReplacer("{id}", id.String(), "{issuer}", "drizzle").Replace(r[1])
		for name, key := range map[string]string{"no key": "", "256 bytes": strings.Repeat("k", 256), "space": "has space"} {
			rec := e.call(method, path, token, key, "{}")
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_request"`) {
				t.Errorf("%s %s with %s: %d %s", method, path, name, rec.Code, rec.Body)
			}
		}
	}
	if n != 21 {
		t.Errorf("checked only %d mutating routes", n)
	}
}
