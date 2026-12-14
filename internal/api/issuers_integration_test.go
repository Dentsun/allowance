//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/wallet"
)

const drizzlePath = "/v1/issuer-connections/drizzle"

func pairBody(c issuer.Connection) string {
	b, _ := json.Marshal(map[string]string{"client_id": c.ClientID, "client_secret": c.Secret})
	return string(b)
}

func (e *env) link(token, key string, c issuer.Connection) *httptest.ResponseRecorder {
	return e.call(http.MethodPut, drizzlePath, token, key, pairBody(c))
}

func (e *env) connectionRows() int { return e.count("select count(*) from issuer_connections") }

func (e *env) idempotencyRows(key string) int {
	return e.count("select count(*) from idempotency where key = $1", key)
}

func reasonOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var e api.Error
	decode(t, rec, &e)
	return e.Reason
}

func TestConnect_LinksAndSealsTheSecret(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)

	rec := e.link(token, "k1", conn)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got api.IssuerConnection
	decode(t, rec, &got)
	if got.Issuer != "drizzle" || got.Status != api.IssuerConnectionStatus("active") || got.ClientId != conn.ClientID ||
		got.AccountId != conn.AccountID || got.BaseUrl != "http://drizzle.test" || got.CheckedAt == nil || !got.CheckedAt.Equal(t0) {
		t.Fatalf("connection %+v", got)
	}
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), "select secret_enc from issuer_connections where owner_id = $1", owner).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	opened, err := newIssuerKeystore(t).Open(sealed, connections.SecretAAD(owner, "drizzle"))
	if err != nil || string(opened) != conn.Secret {
		t.Fatalf("the stored secret opens to %q, %v; want the pair's secret", opened, err)
	}
	var list []api.IssuerConnection
	decode(t, e.call(http.MethodGet, "/v1/issuer-connections", token, "", ""), &list)
	var one api.IssuerConnection
	decode(t, e.call(http.MethodGet, drizzlePath, token, "", ""), &one)
	if len(list) != 1 || !reflect.DeepEqual(list[0], got) || !reflect.DeepEqual(one, got) {
		t.Fatalf("list %+v, get %+v; want the same connection as the PUT reply", list, one)
	}
}

// B10, P4: a wrong secret is refused, and neither the connection nor the idempotency key is kept, so the owner can
// fix the secret and send the same request again.
func TestConnect_WrongSecret_SavesNothing(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	wrong := conn
	wrong.Secret = "not-the-secret"

	rec := e.link(token, "k1", wrong)
	if rec.Code != http.StatusUnprocessableEntity || reasonOf(t, rec) != "connection_rejected" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n := e.connectionRows(); n != 0 {
		t.Fatalf("%d connection rows after a refused link", n)
	}
	if n := e.idempotencyRows("k1"); n != 0 {
		t.Fatalf("the refused request kept its idempotency key (%d rows)", n)
	}
	if rec = e.link(token, "k1", conn); rec.Code != http.StatusOK {
		t.Fatalf("the corrected request with the same key: %d %s", rec.Code, rec.Body)
	}
}

// B10: a client without the sub-accounts scope is refused and nothing is saved.
func TestConnect_MissingScope_SavesNothing(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	rec := e.link(token, "k1", e.issuer.WithoutScope(e.issuer.Connect(0)))
	if rec.Code != http.StatusUnprocessableEntity || reasonOf(t, rec) != "missing_scope" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n := e.connectionRows() + e.idempotencyRows("k1"); n != 0 {
		t.Fatalf("%d rows kept after a refused link", n)
	}
}

func TestConnect_IssuerAnswers_SavesNothing(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		reason string
	}{
		"down":               {issuer.ErrUnavailable, http.StatusBadGateway, "issuer_unavailable"},
		"unexpected":         {context.DeadlineExceeded, http.StatusBadGateway, "issuer_unavailable"},
		"not exactly one":    {issuer.ErrNoSingleAccount, http.StatusUnprocessableEntity, "account_not_single"},
		"revoked in between": {issuer.ErrBroken, http.StatusUnprocessableEntity, "connection_rejected"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			_, token := e.signUp("a@example.com")
			e.verifier.failWith = tc.err
			rec := e.link(token, "k1", e.issuer.Connect(0))
			if rec.Code != tc.status || reasonOf(t, rec) != tc.reason {
				t.Fatalf("%d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.reason)
			}
			if n := e.connectionRows() + e.idempotencyRows("k1"); n != 0 {
				t.Fatalf("%d rows kept after a refused link", n)
			}
		})
	}
}

// P4: the secret is in no reply, no stored idempotency reply, no log line and not in the clear in the database.
func TestConnection_SecretNeverInReply(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	secret := conn.Secret

	replies := []*httptest.ResponseRecorder{e.link(token, "k1", conn)}
	replies = append(replies, e.link(token, "k1", conn)) // the replay
	replies = append(replies, e.call(http.MethodGet, drizzlePath, token, "", ""), e.call(http.MethodGet, "/v1/issuer-connections", token, "", ""))
	bad := conn
	bad.Secret = "not-" + secret
	replies = append(replies, e.link(token, "k2", bad))
	e.verifier.failWith = issuer.ErrUnavailable
	replies = append(replies, e.link(token, "k3", conn))
	e.verifier.failWith = nil
	replies = append(replies, e.call(http.MethodDelete, drizzlePath, token, "k4", ""))
	for i, rec := range replies {
		if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), bad.Secret) || strings.Contains(rec.Body.String(), "secret_enc") {
			t.Errorf("reply %d holds the secret: %s", i, rec.Body)
		}
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), bad.Secret) {
		t.Errorf("a log line holds the secret: %s", logs.String())
	}

	replyKeys, err := wallet.NewKeystore(testKey, "idempotency replies")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := e.pool.Query(context.Background(), "select key, response from idempotency where owner_id = $1 and response <> ''", owner)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	stored := 0
	for rows.Next() {
		var key string
		var sealed []byte
		if err := rows.Scan(&key, &sealed); err != nil {
			t.Fatal(err)
		}
		plain, err := replyKeys.Open(sealed, []byte(owner.String()+"\n"+key))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plain), secret) {
			t.Errorf("the stored reply for %s holds the secret: %s", key, plain)
		}
		stored++
	}
	if stored == 0 {
		t.Fatal("no stored reply was checked")
	}
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), "select secret_enc from issuer_connections").Scan(&sealed); err == nil && bytes.Contains(sealed, []byte(secret)) {
		t.Error("the secret is stored in the clear")
	}
}

// B10: the same key and body replays the first reply byte for byte and calls the issuer once.
func TestConnect_Duplicate(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	first := e.link(token, "k1", conn)
	second := e.link(token, "k1", conn)
	if first.Code != http.StatusOK || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.verifier.calls.Load(); n != 1 {
		t.Fatalf("%d issuer calls, want 1", n)
	}
	if n := e.connectionRows(); n != 1 {
		t.Fatalf("%d connection rows, want 1", n)
	}
	other := e.issuer.Connect(0)
	if rec := e.link(token, "k1", other); rec.Code != http.StatusConflict || reasonOf(t, rec) != "idempotency_conflict" {
		t.Fatalf("the same key with another pair: %d %s", rec.Code, rec.Body)
	}
}

// B10: parallel requests with one key make one connection and one issuer call.
func TestConnect_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)

	same := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPut, drizzlePath, token, "same-key", pairBody(conn))
	})
	for i, rec := range same {
		if rec.Code != http.StatusOK || rec.Body.String() != same[0].Body.String() {
			t.Fatalf("call %d: %d %s, want the first reply %s", i, rec.Code, rec.Body, same[0].Body)
		}
	}
	if n := e.verifier.calls.Load(); n != 1 {
		t.Fatalf("%d issuer calls for one key, want 1", n)
	}

	// Distinct keys race on the one (owner, issuer) row: every call links, one row remains.
	other := e.issuer.Connect(0)
	diff := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		c := conn
		if i%2 == 1 {
			c = other
		}
		return e.callCtx(ctx, http.MethodPut, drizzlePath, token, uuid.NewString(), pairBody(c))
	})
	for i, rec := range diff {
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.connectionRows(); n != 1 {
		t.Fatalf("%d connection rows, want 1", n)
	}
}

func TestConnect_LinkingAgainRestoresABrokenConnection(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	first := e.issuer.Connect(0)
	e.link(token, "k1", first)
	if _, err := e.pool.Exec(context.Background(), "update issuer_connections set status = 'broken'"); err != nil {
		t.Fatal(err)
	}
	second := e.issuer.Connect(0)
	rec := e.link(token, "k2", second)
	var got api.IssuerConnection
	decode(t, rec, &got)
	if rec.Code != http.StatusOK || got.Status != api.IssuerConnectionStatus("active") || got.ClientId != second.ClientID {
		t.Fatalf("%d %+v; want the new pair, active", rec.Code, got)
	}
	if n := e.connectionRows(); n != 1 {
		t.Fatalf("%d rows, want the row replaced", n)
	}
}

func TestConnect_BadInput(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	long := strings.Repeat("x", 513)
	for name, body := range map[string]string{ //nolint:gosec // request bodies that must be refused, not credentials
		"no secret":        `{"client_id":"c","client_secret":""}`,
		"no id":            `{"client_secret":"s"}`,
		"space in secret":  `{"client_id":"c","client_secret":"a b"}`,
		"newline in id":    `{"client_id":"a\nb","client_secret":"s"}`,
		"secret too long":  `{"client_id":"c","client_secret":"` + long + `"}`,
		"unknown field":    `{"client_id":"c","client_secret":"s","base_url":"http://evil.test"}`,
		"not json":         `nope`,
		"trailing content": `{"client_id":"c","client_secret":"s"} {}`,
	} {
		if rec := e.call(http.MethodPut, drizzlePath, token, uuid.NewString(), body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.verifier.calls.Load(); n != 0 {
		t.Errorf("%d issuer calls for invalid input", n)
	}
}

func TestConnect_UnknownIssuerIs404WithoutAKey(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := e.call(m, "/v1/issuer-connections/stripe", token, "k1", pairBody(e.issuer.Connect(0)))
		if rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
			t.Errorf("%s: %d %s", m, rec.Code, rec.Body)
		}
	}
	if n := e.idempotencyRows("k1"); n != 0 {
		t.Errorf("an unknown issuer used a key")
	}
}

func TestConnect_NeedsAnOwnerToken(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if rec := e.call(m, drizzlePath, "", "k1", "{}"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", m, rec.Code)
		}
	}
	if rec := e.call(http.MethodGet, "/v1/issuer-connections", "", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("list: %d", rec.Code)
	}
}

func TestDisconnect_RemovesTheConnectionAndItsSecret(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	e.link(token, "k1", conn)

	rec := e.call(http.MethodDelete, drizzlePath, token, "k2", "")
	var got api.IssuerConnection
	decode(t, rec, &got)
	if rec.Code != http.StatusOK || got.Status != api.IssuerConnectionStatus("removed") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec = e.call(http.MethodGet, drizzlePath, token, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete: %d", rec.Code)
	}
	var list []api.IssuerConnection
	decode(t, e.call(http.MethodGet, "/v1/issuer-connections", token, "", ""), &list)
	if len(list) != 0 {
		t.Fatalf("list after delete: %+v", list)
	}
	if n := e.count("select count(*) from issuer_connections where length(secret_enc) = 0 and status = 'removed'"); n != 1 {
		t.Fatalf("the removed row must keep no secret (%d)", n)
	}
	if rec = e.call(http.MethodDelete, drizzlePath, token, "k3", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a second delete: %d %s", rec.Code, rec.Body)
	}
	if rec = e.link(token, "k4", conn); rec.Code != http.StatusOK {
		t.Fatalf("linking again after a delete: %d %s", rec.Code, rec.Body)
	}
}

// B10: a repeated disconnect with the same key replays the first reply and removes the connection once.
func TestDisconnect_Duplicate(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	e.link(token, "k1", e.issuer.Connect(0))
	first := e.call(http.MethodDelete, drizzlePath, token, "k2", "")
	second := e.call(http.MethodDelete, drizzlePath, token, "k2", "")
	if first.Code != http.StatusOK || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.count("select count(*) from issuer_connections where status = 'removed'"); n != 1 {
		t.Fatalf("%d removed rows, want 1", n)
	}
}

// B10: parallel disconnects with one key remove the connection once.
func TestDisconnect_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("a@example.com")
	e.link(token, "k1", e.issuer.Connect(0))

	same := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodDelete, drizzlePath, token, "same-key", "")
	})
	for i, rec := range same {
		if rec.Code != http.StatusOK || rec.Body.String() != same[0].Body.String() {
			t.Fatalf("call %d: %d %s, want the first reply %s", i, rec.Code, rec.Body, same[0].Body)
		}
	}

	e.link(token, "k5", e.issuer.Connect(0))
	diff := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodDelete, drizzlePath, token, uuid.NewString(), "")
	})
	ok, notFound := 0, 0
	for _, rec := range diff {
		switch rec.Code {
		case http.StatusOK:
			ok++
		case http.StatusNotFound:
			notFound++
		default:
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	if ok != 1 || notFound != 19 {
		t.Fatalf("%d removed and %d not found, want 1 and 19", ok, notFound)
	}
}

// insertLink connects an agent of the owner to the connection, as onboarding will.
func (e *env) insertLink(owner uuid.UUID, status string) {
	e.t.Helper()
	agent := e.insertAgent(owner)
	_, err := e.pool.Exec(context.Background(),
		"insert into agent_issuer_links (agent_id, connection_id, status) select $1, id, $2 from issuer_connections where owner_id = $3", agent, status, owner)
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestDisconnect_RefusedWhileAnAgentIsConnected(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	e.link(token, "k1", e.issuer.Connect(0))
	e.insertLink(owner, "active")

	rec := e.call(http.MethodDelete, drizzlePath, token, "k2", "")
	if rec.Code != http.StatusConflict || reasonOf(t, rec) != "connection_in_use" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec = e.call(http.MethodGet, drizzlePath, token, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("the connection must still be there: %d", rec.Code)
	}
	if _, err := e.pool.Exec(context.Background(), "update agent_issuer_links set status = 'closed'"); err != nil {
		t.Fatal(err)
	}
	if rec = e.call(http.MethodDelete, drizzlePath, token, "k3", ""); rec.Code != http.StatusOK {
		t.Fatalf("with every link closed: %d %s", rec.Code, rec.Body)
	}
}

func TestConnect_OtherAccountRefusedWhileAnAgentIsConnected(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	e.link(token, "k1", conn)
	e.insertLink(owner, "active")

	rec := e.link(token, "k2", e.issuer.Connect(0))
	if rec.Code != http.StatusConflict || reasonOf(t, rec) != "connection_in_use" {
		t.Fatalf("a pair for another account: %d %s", rec.Code, rec.Body)
	}
	sameAccount := e.issuer.WithoutScope(conn) // same account, new pair, but no scope: refused earlier
	if rec = e.link(token, "k3", sameAccount); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec = e.link(token, "k4", conn); rec.Code != http.StatusOK {
		t.Fatalf("the same account again: %d %s", rec.Code, rec.Body)
	}
}

// P6: one owner never reads, replaces or removes another owner's connection, whatever the names in the path.
func TestP6_AnotherOwnersConnectionIsUntouchable(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("a@example.com")
	_, b := e.signUp("b@example.com")
	connA := e.issuer.Connect(0)
	e.link(a, "ka", connA)

	if rec := e.call(http.MethodGet, drizzlePath, b, "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("B reads A's connection: %d %s", rec.Code, rec.Body)
	}
	var list []api.IssuerConnection
	decode(t, e.call(http.MethodGet, "/v1/issuer-connections", b, "", ""), &list)
	if len(list) != 0 {
		t.Errorf("B lists %+v", list)
	}
	if rec := e.call(http.MethodDelete, drizzlePath, b, "kb1", ""); rec.Code != http.StatusNotFound {
		t.Errorf("B deletes A's connection: %d %s", rec.Code, rec.Body)
	}
	connB := e.issuer.Connect(0)
	if rec := e.link(b, "kb2", connB); rec.Code != http.StatusOK {
		t.Fatalf("B links its own: %d %s", rec.Code, rec.Body)
	}
	var got api.IssuerConnection
	decode(t, e.call(http.MethodGet, drizzlePath, a, "", ""), &got)
	if got.ClientId != connA.ClientID || got.Status != api.IssuerConnectionStatus("active") {
		t.Errorf("A's connection after B's calls: %+v", got)
	}
	if n := e.connectionRows(); n != 2 {
		t.Errorf("%d rows, want one each", n)
	}
	// A secret sealed for A does not open on B's row.
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), "select secret_enc from issuer_connections where client_id = $1", connA.ClientID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if _, err := newIssuerKeystore(t).Open(sealed, connections.SecretAAD(uuid.New(), "drizzle")); err == nil {
		t.Error("a sealed secret opened under another owner")
	}
}

// B22: with no issuer offered the gateway has no PUT and no agent card route, but a connection saved while one was
// offered can still be read and removed.
func TestIssuerConnections_B22_NoIssuer(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("a@example.com")
	if rec := e.link(token, "k1", e.issuer.Connect(0)); rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	agent := e.mustCreateAgent(token)
	off := newEnvWith(t, e.pool, false, nil, nil)

	if rec := off.link(token, "k2", e.issuer.Connect(0)); rec.Code != http.StatusNotFound {
		t.Errorf("PUT: %d %s", rec.Code, rec.Body)
	}
	if rec := off.connect(token, agent.Id, "k3", "1.00"); rec.Code != http.StatusNotFound {
		t.Errorf("POST agent issuer: %d %s", rec.Code, rec.Body)
	}
	if rec := off.call(http.MethodGet, "/v1/issuer-connections/nosuch", token, "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET unknown: %d %s", rec.Code, rec.Body)
	}
	if rec := off.call(http.MethodGet, drizzlePath, token, "", ""); rec.Code != http.StatusOK {
		t.Errorf("GET leftover: %d %s", rec.Code, rec.Body)
	}
	rec := off.call(http.MethodGet, "/v1/issuer-connections", token, "", "")
	var list []api.IssuerConnection
	decode(t, rec, &list)
	if rec.Code != http.StatusOK || len(list) != 1 || list[0].Issuer != "drizzle" {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := off.call(http.MethodDelete, drizzlePath, token, "k4", ""); rec.Code != http.StatusOK {
		t.Errorf("DELETE: %d %s", rec.Code, rec.Body)
	}
	if n := off.count("select count(*) from issuer_connections where length(secret_enc) = 0 and status = 'removed'"); n != 1 {
		t.Errorf("the leftover row was not removed (%d)", n)
	}
}

// B22: a leftover connection that an agent still holds a card through is not removed: the owner turns the issuer back on
// and disconnects the agent first, so no money is stranded at the issuer.
func TestIssuerConnections_B22_LinkedAgentKeepsTheConnection(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	e.onboarded(token, "10.00")
	off := newEnvWith(t, e.pool, false, nil, nil)

	if rec := off.call(http.MethodDelete, drizzlePath, token, "k1", ""); rec.Code != http.StatusConflict {
		t.Errorf("DELETE: %d %s", rec.Code, rec.Body)
	}
	if n := off.count("select count(*) from issuer_connections where status = 'active' and length(secret_enc) > 0"); n != 1 {
		t.Errorf("the connection was changed (%d active)", n)
	}
}
