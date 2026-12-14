//go:build integration

package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/dbtest"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/wallet"
)

const hookURL = "https://hooks.example.com/allowance"

var secretShape = regexp.MustCompile(`^whsec_[0-9A-Za-z]{43}$`)

func webhookKeystore(t *testing.T) wallet.Keystore {
	t.Helper()
	ks, err := wallet.NewKeystore(testKey, "webhook secrets")
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

// webhooksOn turns the webhook routes on; allowHTTP is what ALLOWANCE_ENV=local does.
func webhooksOn(t *testing.T, allowHTTP bool) func(*api.Deps) {
	ks := webhookKeystore(t)
	return func(d *api.Deps) { d.Webhooks, d.WebhooksHTTP = ks, allowHTTP }
}

func newWebhookEnv(t *testing.T) *env {
	return newEnvWith(t, dbtest.New(t), true, nil, nil, webhooksOn(t, false))
}

func putWebhook(e *env, token, key, url string) *httptest.ResponseRecorder {
	return e.call(http.MethodPut, "/v1/webhook", token, key, `{"url":"`+url+`"}`)
}

// storedSecret opens the secret the gateway holds for the owner.
func storedSecret(t *testing.T, e *env, owner uuid.UUID) (url, secret string) {
	t.Helper()
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), `select url, secret from owner_webhooks where owner_id = $1`, owner).Scan(&url, &sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("whsec_")) {
		t.Fatal("the secret is stored in the clear")
	}
	plain, err := webhookKeystore(t).Open(sealed, events.SecretAAD(owner))
	if err != nil {
		t.Fatal(err)
	}
	return url, string(plain)
}

func TestWebhook_Put_Duplicate(t *testing.T) {
	e := newWebhookEnv(t)
	owner, token := e.signUp("a@example.com")
	first := putWebhook(e, token, "w1", hookURL)
	second := putWebhook(e, token, "w1", hookURL)
	if first.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var got api.WebhookWithSecret
	decode(t, first, &got)
	if got.Url != hookURL || !secretShape.MatchString(got.Secret) || got.CreatedAt.IsZero() {
		t.Fatalf("reply = %+v", got)
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 1 {
		t.Fatalf("%d webhooks, want 1", n)
	}
	if url, secret := storedSecret(t, e, owner); url != hookURL || secret != got.Secret {
		t.Fatalf("stored %q and a secret that is not the one shown", url)
	}
	if rec := putWebhook(e, token, "w1", "https://other.example.com/x"); rec.Code != http.StatusConflict || reasonOf(t, rec) != "idempotency_conflict" {
		t.Fatalf("the same key for another request: %d %s", rec.Code, rec.Body)
	}
	delKey := "d1"
	a := e.call(http.MethodDelete, "/v1/webhook", token, delKey, "")
	b := e.call(http.MethodDelete, "/v1/webhook", token, delKey, "")
	if a.Code != http.StatusNoContent || b.Code != http.StatusNoContent || a.Body.Len() != 0 || b.Body.Len() != 0 {
		t.Fatalf("delete %d %q then %d %q", a.Code, a.Body, b.Code, b.Body)
	}
}

func TestWebhook_Put_Concurrent(t *testing.T) {
	e := newEnvWith(t, dbtest.NewLimited(t, 2), true, nil, nil, webhooksOn(t, false))
	owner, token := e.signUp("a@example.com")
	var mu sync.Mutex
	replies := map[string]string{} // secret -> url
	for i, rec := range burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPut, "/v1/webhook", token, uuid.NewString(), `{"url":"https://hooks.example.com/`+uuid.NewString()+`"}`)
	}) {
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, rec.Code, rec.Body)
		}
		var got api.WebhookWithSecret
		decode(t, rec, &got)
		mu.Lock()
		replies[got.Secret] = got.Url
		mu.Unlock()
	}
	if len(replies) != 20 {
		t.Fatalf("%d distinct secrets in 20 replies; every PUT makes a new secret", len(replies))
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 1 {
		t.Fatalf("%d webhooks, want 1", n)
	}
	url, secret := storedSecret(t, e, owner)
	if replies[secret] != url {
		t.Fatalf("the stored webhook is not the one any reply described")
	}
}

type captureSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureSink) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureSink) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func TestWebhook_B26_SecretShownOnce(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	logs := &captureSink{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	e := newWebhookEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	if rec := e.call(http.MethodGet, "/v1/webhook", token, "", ""); rec.Code != http.StatusNotFound || reasonOf(t, rec) != "not_found" {
		t.Fatalf("no webhook yet: %d %s", rec.Code, rec.Body)
	}
	var first, second api.WebhookWithSecret
	decode(t, putWebhook(e, token, "k1", hookURL), &first)
	decode(t, putWebhook(e, token, "k2", hookURL), &second)
	if first.Secret == second.Secret {
		t.Fatal("a second PUT must make a new secret")
	}
	rec := e.call(http.MethodGet, "/v1/webhook", token, "", "")
	var shown map[string]any
	decode(t, rec, &shown)
	if rec.Code != http.StatusOK || shown["url"] != hookURL || shown["created_at"] == nil || len(shown) != 2 {
		t.Fatalf("GET = %d %s, want only url and created_at", rec.Code, rec.Body)
	}
	// Refusals and the stored rows never hold it either.
	bad := putWebhook(e, token, "k3", "http://hooks.example.com/x")
	e.endPurchase(agent, "sec-1")
	rows, err := e.pool.Query(context.Background(), `select input::text || output::text from activity`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	corpus := rec.Body.String() + bad.Body.String() + logs.String()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		corpus += s
	}
	for _, secret := range []string{first.Secret, second.Secret} {
		if strings.Contains(corpus, secret) {
			t.Fatalf("a secret reached a GET reply, an error, a log line or an activity row")
		}
	}
	if _, stored := storedSecret(t, e, owner); stored != second.Secret {
		t.Fatal("the newest secret is not the stored one")
	}
}

func TestWebhook_B26_OffWhenHosted(t *testing.T) {
	e := newEnv(t) // no Webhooks keystore, as a hosted gateway runs
	_, token := e.signUp("a@example.com")
	for _, c := range []struct{ method, body string }{{http.MethodPut, `{"url":"` + hookURL + `"}`}, {http.MethodGet, ""}, {http.MethodDelete, ""}} {
		rec := e.call(c.method, "/v1/webhook", token, uuid.NewString(), c.body)
		if rec.Code != http.StatusServiceUnavailable || reasonOf(t, rec) != "webhooks_off" {
			t.Errorf("%s: %d %s", c.method, rec.Code, rec.Body)
		}
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 0 {
		t.Fatalf("%d webhooks saved while off", n)
	}
}

func TestWebhook_B26_URLRules(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowHTTP bool
		url       string
		ok        bool
	}{
		{"https", false, "https://hooks.example.com/a?b=c", true},
		{"https with a port", false, "https://hooks.example.com:8443/a", true},
		{"http outside local", false, "http://hooks.example.com/a", false},
		{"http in local", true, "http://host.docker.internal:9000/a", true},
		{"another scheme", true, "ftp://hooks.example.com/a", false},
		{"no host", false, "https:///a", false},
		{"user info", false, "https://user:pass@hooks.example.com/a", false},
		{"fragment", false, "https://hooks.example.com/a#f", false},
		{"not a URL", false, "hooks.example.com/a", false},
		{"empty", false, "", false},
		{"too long", false, "https://hooks.example.com/" + strings.Repeat("a", 2100), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWith(t, dbtest.New(t), true, nil, nil, webhooksOn(t, tc.allowHTTP))
			owner, token := e.signUp("a@example.com")
			rec := putWebhook(e, token, uuid.NewString(), tc.url)
			if tc.ok && rec.Code != http.StatusOK || !tc.ok && (rec.Code != http.StatusBadRequest || reasonOf(t, rec) != "invalid_request") {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if !tc.ok {
				if n := e.count(`select count(*) from owner_webhooks where owner_id = $1`, owner); n != 0 {
					t.Fatal("a refused URL was saved")
				}
				if strings.Contains(rec.Body.String(), "hooks.example.com") {
					t.Fatalf("the refusal repeats the URL: %s", rec.Body)
				}
			}
		})
	}
	e := newWebhookEnv(t)
	_, token := e.signUp("a@example.com")
	for _, body := range []string{`{}`, `{"url":5}`, `{"url":"` + hookURL + `","x":1}`, `not json`} {
		if rec := e.call(http.MethodPut, "/v1/webhook", token, uuid.NewString(), body); rec.Code != http.StatusBadRequest {
			t.Errorf("%.30s: %d %s", body, rec.Code, rec.Body)
		}
	}
}

func TestWebhook_B26_IsTheCallersOnly(t *testing.T) {
	e := newWebhookEnv(t)
	_, a := e.signUp("a@example.com")
	_, b := e.signUp("b@example.com")
	decode(t, putWebhook(e, a, "ka", hookURL), new(api.WebhookWithSecret))
	if rec := e.call(http.MethodGet, "/v1/webhook", b, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("B read A's webhook: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodDelete, "/v1/webhook", b, "kb", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("B's delete: %d", rec.Code)
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 1 {
		t.Fatalf("%d webhooks left, want A's", n)
	}
}

// ADR 0091: an event is scheduled only if the owner has a webhook when it is written, and removing the webhook gives up the
// pending ones, so none is sent to a webhook the owner no longer has.
func TestDeliver_B26_RemovedWebhookEndsPendingRows(t *testing.T) {
	e := newEnvWith(t, dbtest.New(t), true, nil, nil, webhooksOn(t, true))
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)

	before := e.endPurchase(agent, "r-0")
	if n := e.count(`select count(*) from events where purchase_id = $1 and next_attempt_at is null`, before.ID); n != 1 {
		t.Fatal("an event written with no webhook was scheduled")
	}
	if rec := putWebhook(e, token, "p1", "http://127.0.0.1:9/hook"); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	pending := e.endPurchase(agent, "r-1")
	if n := e.count(`select count(*) from events where purchase_id = $1 and next_attempt_at is not null and gave_up_at is null`, pending.ID); n != 1 {
		t.Fatal("an event written with a webhook was not scheduled")
	}
	if rec := e.call(http.MethodDelete, "/v1/webhook", token, "d1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n := e.count(`select count(*) from events where purchase_id = $1 and gave_up_at is not null and delivered_at is null`, pending.ID); n != 1 {
		t.Fatal("the pending event was not given up")
	}
	if n := e.count(`select count(*) from events where purchase_id = $1 and gave_up_at is not null`, before.ID); n != 0 {
		t.Fatal("an event that was never scheduled was given up")
	}
	// A webhook set again does not revive it, and a purchase that ends now is scheduled once more.
	putWebhook(e, token, "p2", "http://127.0.0.1:9/hook")
	if n := e.count(`select count(*) from events where purchase_id = $1 and gave_up_at is not null`, pending.ID); n != 1 {
		t.Fatal("the given-up event came back")
	}
	again := e.endPurchase(agent, "r-2")
	if n := e.count(`select count(*) from events where purchase_id = $1 and next_attempt_at is not null and gave_up_at is null`, again.ID); n != 1 {
		t.Fatal("an event written after the webhook was set again was not scheduled")
	}
}

func TestWebhook_Delete_Duplicate(t *testing.T) {
	e := newWebhookEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	putWebhook(e, token, "p1", hookURL)
	e.endPurchase(agent, "d-1")
	first := e.call(http.MethodDelete, "/v1/webhook", token, "d1", "")
	second := e.call(http.MethodDelete, "/v1/webhook", token, "d1", "")
	if first.Code != http.StatusNoContent || second.Code != http.StatusNoContent || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %q, second %d %q", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 0 {
		t.Fatalf("%d webhooks left", n)
	}
	if n := e.count(`select count(*) from events where gave_up_at is not null`); n != 1 {
		t.Fatalf("%d events given up, want the 1 pending one", n)
	}
	if rec := e.call(http.MethodDelete, "/v1/webhook", token, "d2", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("a new key with nothing left to remove: %d %s", rec.Code, rec.Body)
	}
}

func TestWebhook_Delete_Concurrent(t *testing.T) {
	e := newEnvWith(t, dbtest.NewLimited(t, 2), true, nil, nil, webhooksOn(t, false))
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	putWebhook(e, token, "p1", hookURL)
	for i := range 3 {
		e.endPurchase(agent, "c-"+strconv.Itoa(i))
	}
	for i, rec := range burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodDelete, "/v1/webhook", token, uuid.NewString(), "")
	}) {
		if rec.Code != http.StatusNoContent {
			t.Fatalf("call %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 0 {
		t.Fatalf("%d webhooks left", n)
	}
	if n := e.count(`select count(*) from events where gave_up_at is not null and delivered_at is null and next_attempt_at is null`); n != 3 {
		t.Fatalf("%d events given up, want the 3 that were pending", n)
	}
	if n := e.count(`select count(*) from events`); n != 3 {
		t.Fatalf("%d events, want 3", n)
	}
}

func TestWebhook_Put_ConcurrentSameKey(t *testing.T) {
	e := newEnvWith(t, dbtest.NewLimited(t, 2), true, nil, nil, webhooksOn(t, false))
	owner, token := e.signUp("a@example.com")
	recs := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPut, "/v1/webhook", token, "same-key", `{"url":"`+hookURL+`"}`)
	})
	var first api.WebhookWithSecret
	decode(t, recs[0], &first)
	for i, rec := range recs {
		if rec.Code != http.StatusOK || rec.Body.String() != recs[0].Body.String() {
			t.Fatalf("call %d: %d %s, want the first reply %s", i, rec.Code, rec.Body, recs[0].Body)
		}
	}
	if n := e.count(`select count(*) from owner_webhooks`); n != 1 {
		t.Fatalf("%d webhooks, want 1", n)
	}
	if _, secret := storedSecret(t, e, owner); secret != first.Secret {
		t.Fatal("the stored secret is not the one every reply showed")
	}
}

// ADR 0091: a purchase transaction that has read the webhook holds it, so a DELETE waits for that transaction and then gives
// up the event it wrote, and no event scheduled for the removed webhook survives.
func TestWebhook_B26_DeleteWaitsForAnEventBeingWritten(t *testing.T) {
	e := newWebhookEnv(t)
	owner, token := e.signUp("a@example.com")
	agent := e.insertAgent(owner)
	putWebhook(e, token, "p1", hookURL)

	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	now := time.Now().UTC()
	p, err := q.InsertPurchase(ctx, db.InsertPurchaseParams{AgentID: agent, SellerHost: "shop.example", Rail: "x402", Source: "wallet", DedupeKey: "race-1",
		AmountMicro: 1_500_000, Currency: "USDC", Status: "declined", Reason: "limit_exceeded", Raw: []byte(`{}`), CreatedAt: now})
	if err == nil {
		err = events.Record(ctx, q, now, p)
	}
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- e.call(http.MethodDelete, "/v1/webhook", token, "race-d", "") }()
	select {
	case rec := <-done:
		t.Fatalf("the DELETE finished (%d) while a transaction held the webhook it was removing", rec.Code)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := <-done; rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n := e.count(`select count(*) from events where purchase_id = $1 and gave_up_at is not null and next_attempt_at is null`, p.ID); n != 1 {
		t.Fatal("the event written before the DELETE took the webhook was left scheduled")
	}
}
