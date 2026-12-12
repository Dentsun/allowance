//go:build integration

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/issuer/fake"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/wallet"
)

const usd = 1_000_000 // one USD in micros

func issuerPath(agent uuid.UUID, suffix string) string {
	return "/v1/agents/" + agent.String() + "/issuer" + suffix
}

// connectedOwner signs an owner up and links an issuer account holding funds USD.
func (e *env) connectedOwner(email string, funds int64) (string, issuer.Connection) {
	e.t.Helper()
	_, token := e.signUp(email)
	conn := e.issuer.Connect(funds * usd)
	if rec := e.link(token, uuid.NewString(), conn); rec.Code != http.StatusOK {
		e.t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	return token, conn
}

func (e *env) connect(token string, agent uuid.UUID, key, opening string) *httptest.ResponseRecorder {
	return e.call(http.MethodPost, issuerPath(agent, ""), token, key, `{"opening_allocation":"`+opening+`"}`)
}

// onboarded creates an agent and connects it with opening USD, returning its ID.
func (e *env) onboarded(token, opening string) uuid.UUID {
	e.t.Helper()
	a := e.mustCreateAgent(token)
	if rec := e.connect(token, a.Id, uuid.NewString(), opening); rec.Code != http.StatusCreated {
		e.t.Fatalf("connect: %d %s", rec.Code, rec.Body)
	}
	return a.Id
}

func (e *env) mainBalance(c issuer.Connection) int64 {
	e.t.Helper()
	a, err := e.issuer.Account(context.Background(), c)
	if err != nil {
		e.t.Fatal(err)
	}
	return a.AvailableMicros
}

func (e *env) linkRow(agent uuid.UUID) db.AgentIssuerLink {
	e.t.Helper()
	l, err := db.New(e.pool).GetAgentIssuerLink(context.Background(), agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) issuerID(agent uuid.UUID) string { return e.linkRow(agent).IssuerAgentID }

func (e *env) linkRows() int { return e.count("select count(*) from agent_issuer_links") }

func (e *env) agentStatus(agent uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), "select status from agents where id = $1", agent).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) patch(token string, agent uuid.UUID, body string) {
	e.t.Helper()
	if rec := e.call(http.MethodPatch, "/v1/agents/"+agent.String(), token, uuid.NewString(), body); rec.Code != http.StatusOK {
		e.t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
}

func (e *env) loop() {
	e.t.Helper()
	if err := e.links.Once(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func decodeLink(t *testing.T, rec *httptest.ResponseRecorder) api.AgentIssuer {
	t.Helper()
	var l api.AgentIssuer
	decode(t, rec, &l)
	return l
}

// B10: connecting an agent creates its card at the issuer, moves the opening allocation, keeps the number sealed and
// sends the agent's rules.
func TestOnboard_ConnectsAndSealsTheCard(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)

	rec := e.connect(token, a.Id, "k1", "10.00")
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	got := decodeLink(t, rec)
	if got.Issuer != "drizzle" || got.Status != api.AgentIssuerStatus("active") || got.OpeningAllocation == nil ||
		*got.OpeningAllocation != api.AgentIssuerOpeningAllocation("allocated") || got.Card.Last4 != "0002" ||
		len(got.Card.Expiry) != 4 || !got.Synced || !got.OnboardedAt.Equal(t0) {
		t.Fatalf("reply %+v", got)
	}
	if bal := e.mainBalance(conn); bal != 90*usd {
		t.Errorf("main balance %d, want 90 USD after the allocation", bal)
	}
	link := e.linkRow(a.Id)
	if l := e.issuer.Limits(link.IssuerAgentID); l.PerTxnMinor != 150 || l.DailyMinor != 1000 {
		t.Errorf("issuer limits %+v, want the agent's rules (150 and 1000 cents)", l)
	}
	number, err := e.links.OpenCard(link)
	if err != nil || number != fake.CardApproved {
		t.Fatalf("stored card %q, %v; want the issuer's number sealed", number, err)
	}
	if link.CardLast4 != "0002" || link.IssuerAgentID != e.issuer.AgentID(conn, a.Id.String()) || link.IssuerAgentID == "" || link.OnboardedAt == nil || link.Status != "active" {
		t.Errorf("link row %+v", link)
	}
}

// P4: the card number is in no reply, no stored reply, no log line and not in the clear in the row.
func TestOnboard_CardNumberNeverInReplyOrStore(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	replies := []*httptest.ResponseRecorder{
		e.connect(token, a.Id, "k1", "5.00"),
		e.connect(token, a.Id, "k1", "5.00"),
		e.call(http.MethodPost, issuerPath(a.Id, "/card"), token, "k2", ""),
		e.call(http.MethodPost, issuerPath(a.Id, "/allocations"), token, "k3", `{"amount":"1.00"}`),
		e.call(http.MethodDelete, issuerPath(a.Id, ""), token, "k4", ""),
	}
	number := fake.CardApproved
	for i, rec := range replies {
		if rec.Code >= 300 || strings.Contains(rec.Body.String(), number) || strings.Contains(rec.Body.String(), "card_enc") {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if strings.Contains(logs.String(), number) {
		t.Errorf("a log line holds the card number: %s", logs.String())
	}
	var sealed []byte
	if err := e.pool.QueryRow(context.Background(), "select card_enc from agent_issuer_links").Scan(&sealed); err != nil || bytes.Contains(sealed, []byte(number)) {
		t.Errorf("the number is stored in the clear: %v", err)
	}
	replyKeys, err := wallet.NewKeystore(testKey, "idempotency replies")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := e.pool.Query(context.Background(), "select owner_id, key, response from idempotency where response <> ''")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var owner uuid.UUID
		var key string
		var sealed []byte
		if err := rows.Scan(&owner, &key, &sealed); err != nil {
			t.Fatal(err)
		}
		plain, err := replyKeys.Open(sealed, []byte(owner.String()+"\n"+key))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plain), number) {
			t.Errorf("the stored reply for %s holds the card number", key)
		}
	}
}

// B10: the rules did not reach the issuer right after onboarding. The request still succeeds, the link is saved
// unsynced and the card stays at the 1-cent opening limits until the loop sends the rules.
func TestOnboard_SyncRulesFails_SavesUnsyncedThenTheLoopSyncs(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.failNextSyncRules = true

	rec := e.connect(token, a.Id, "k1", "10.00")
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := decodeLink(t, rec); got.Synced {
		t.Errorf("reply %+v, want synced=false", got)
	}
	link := e.linkRow(a.Id)
	if e.linkRows() != 1 || link.RulesSyncedVersion != 0 {
		t.Fatalf("%d link rows, synced version %d, want one unsynced link", e.linkRows(), link.RulesSyncedVersion)
	}
	if l := e.issuer.Limits(link.IssuerAgentID); l.PerTxnMinor != 1 || l.DailyMinor != 1 {
		t.Errorf("issuer limits %+v, want the opening 1 cent and 1 cent", l)
	}

	e.loop()
	if l := e.issuer.Limits(link.IssuerAgentID); l.PerTxnMinor != 150 || l.DailyMinor != 1000 {
		t.Errorf("issuer limits %+v after the loop, want the agent's rules (150 and 1000 cents)", l)
	}
	if v := e.linkRow(a.Id).RulesSyncedVersion; v != 1 {
		t.Errorf("synced version %d after the loop, want 1", v)
	}
}

// B10: the issuer made the agent and its reply was lost. The repeat finds the same agent without a card number, asks
// for a card, and neither makes a second agent nor moves the allocation again, even though the owner changed the
// agent's rules in between.
func TestOnboard_LostReply_RecoversWithReplaceCard(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true

	rec := e.connect(token, a.Id, "k1", "10.00")
	if rec.Code != http.StatusBadGateway || reasonOf(t, rec) != "issuer_unavailable" {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	// ADR 0070: the failed request leaves its intent, which no reader takes for a link.
	if n := e.pendingLinks(); n != 1 || e.linkRows() != 1 {
		t.Fatalf("%d pending of %d link rows after a failed request, want the one intent", n, e.linkRows())
	}
	if _, err := db.New(e.pool).GetAgentIssuerLink(context.Background(), a.Id); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the intent read as a link: %v", err)
	}
	if bal := e.mainBalance(conn); bal != 90*usd {
		t.Fatalf("main balance %d, want the issuer to have moved 10 USD already", bal)
	}
	e.patch(token, a.Id, `{"rules":{"per_purchase":"3.00"}}`)
	issuerID := e.issuer.AgentID(conn, a.Id.String())
	if issuerID == "" {
		t.Fatal("the issuer made no agent")
	}
	e.issuer.SetOutcome(issuerID, fake.OutcomeOverLimit) // the card ReplaceCard hands out is the one with number ...0028

	rec = e.connect(token, a.Id, "k1", "10.00")
	if rec.Code != http.StatusCreated {
		t.Fatalf("the repeat: %d %s", rec.Code, rec.Body)
	}
	got := decodeLink(t, rec)
	if got.Card.Last4 != "0028" || !got.Synced {
		t.Errorf("reply %+v, want the card from ReplaceCard and synced rules", got)
	}
	if bal := e.mainBalance(conn); bal != 90*usd {
		t.Errorf("main balance %d, want 90 USD: the allocation moved once", bal)
	}
	if n, r := e.spy.n("Onboard"), e.spy.n("ReplaceCard"); n != 2 || r != 1 {
		t.Errorf("%d Onboard and %d ReplaceCard calls, want 2 and 1", n, r)
	}
	if l := e.issuer.Limits(issuerID); l.PerTxnMinor != 300 {
		t.Errorf("issuer cap %d cents, want the changed rule (300)", l.PerTxnMinor)
	}
	link := e.linkRow(a.Id)
	if number, _ := e.links.OpenCard(link); number != fake.CardOverLimit || link.IssuerAgentID != issuerID || e.linkRows() != 1 {
		t.Errorf("stored number %q, issuer agent %q", number, link.IssuerAgentID)
	}
}

// ADR 0070: the issuer made the agent and the gateway lost the reply (or died). A pending link row records the intent,
// so the gateway knows the issuer may hold an agent and an allocation of the owner's money.
func TestOnboard_CrashAfterIssuerCreate_RecoveryFinishesOnce(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true

	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	if n := e.count("select count(*) from agent_issuer_links where status = 'pending' and opening_micros = $1", 10*usd); n != 1 {
		t.Fatalf("%d pending link rows after the lost reply, want the intent", n)
	}

	e.recoverLinks() // the request may still be finishing it
	if n := e.spy.n("Onboard"); n != 1 {
		t.Fatalf("%d Onboard calls before the intent is 30 s old, want only the request's", n)
	}
	e.clk.Advance(31 * time.Second)
	e.recoverLinks()
	link := e.linkRow(a.Id)
	if link.Status != "active" || link.OnboardedAt == nil || link.CardLast4 == "" || link.RulesSyncedVersion != 1 {
		t.Fatalf("link after recovery %+v, want active with a card and the rules synced", link)
	}
	if number, err := e.links.OpenCard(link); err != nil || number == "" {
		t.Errorf("stored card: %v", err)
	}
	if n, r := e.spy.n("Onboard"), e.spy.n("ReplaceCard"); n != 2 || r != 1 {
		t.Errorf("%d Onboard and %d ReplaceCard calls, want 2 and 1", n, r)
	}
	if id := e.issuer.AgentID(conn, a.Id.String()); id == "" || id != link.IssuerAgentID {
		t.Errorf("issuer agent %q, link holds %q: want the one agent", id, link.IssuerAgentID)
	}
	if bal := e.mainBalance(conn); bal != 90*usd {
		t.Errorf("main balance %d, want 90 USD: the allocation moved once", bal)
	}
	calls := e.spy.total()
	e.recoverLinks()
	if e.spy.total() != calls {
		t.Errorf("a second recovery pass called the issuer")
	}
}

func (e *env) recoverLinks() {
	e.t.Helper()
	if err := e.links.RecoverOnce(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pendingLinks() int {
	return e.count("select count(*) from agent_issuer_links where status = 'pending'")
}

// total is how many issuer calls the spy saw.
func (s *spyIssuer) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		n += c
	}
	return n
}

// ADR 0070: a pending link is not a link. Nothing answers with it, moves money through it or sends it to the issuer,
// but it keeps the connection in use, and a repeat of the connect finishes it.
func TestOnboard_PendingLinkNotReadAsLinked(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.issuer.SetUnavailable(true)
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("connect with the issuer down: %d %s", rec.Code, rec.Body)
	}
	e.issuer.SetUnavailable(false)
	if n := e.pendingLinks(); n != 1 {
		t.Fatalf("%d pending links, want 1", n)
	}

	calls := e.spy.total()
	if rec := e.call(http.MethodDelete, issuerPath(a.Id, ""), token, uuid.NewString(), ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
		t.Errorf("disconnect: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"/allocations", "/returns", "/card"} {
		if rec := e.call(http.MethodPost, issuerPath(a.Id, p), token, uuid.NewString(), `{"amount":"1.00"}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	if code, b := e.balances(token, a.Id); code != http.StatusOK || b.Card.Connected || b.Card.Status != nil || b.Card.Available != nil {
		t.Errorf("balances %d %+v, want the card not connected", code, b.Card)
	}
	if _, err := e.links.CardBalance(context.Background(), a.Id); !errors.Is(err, links.ErrNotLinked) {
		t.Errorf("CardBalance: %v, want ErrNotLinked", err)
	}
	e.loop()
	if n := e.spy.total(); n != calls {
		t.Errorf("%d issuer calls for a pending link, want none", n-calls)
	}
	if rec := e.call(http.MethodDelete, drizzlePath, token, uuid.NewString(), ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "connection_in_use" {
		t.Errorf("removing the connection: %d %s", rec.Code, rec.Body)
	}
	if n := e.pendingLinks(); n != 1 {
		t.Fatalf("%d pending links after the reads, want 1", n)
	}

	rec := e.connect(token, a.Id, "k2", "10.00")
	if rec.Code != http.StatusCreated || decodeLink(t, rec).Status != api.AgentIssuerStatus("active") {
		t.Fatalf("the repeat with a new key: %d %s", rec.Code, rec.Body)
	}
	if e.pendingLinks() != 0 || e.mainBalance(conn) != 90*usd {
		t.Errorf("%d pending links, main balance %d; want the link finished and 10 USD moved", e.pendingLinks(), e.mainBalance(conn))
	}

	b := e.mustCreateAgent(token)
	e.issuer.SetUnavailable(true)
	if rec := e.connect(token, b.Id, "k3", "1.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("connect b with the issuer down: %d %s", rec.Code, rec.Body)
	}
	e.issuer.SetUnavailable(false)
	before := e.spy.n("Onboard")
	if rec := e.connect(token, b.Id, "k4", "2.00"); rec.Code != http.StatusConflict || reasonOf(t, rec) != "issuer_conflict" {
		t.Errorf("a repeat with another amount: %d %s", rec.Code, rec.Body)
	}
	if n := e.spy.n("Onboard"); n != before {
		t.Errorf("%d Onboard calls for a repeat with another amount, want none", n-before)
	}
}

// B10, ADR 0070: after a lost reply, the same request twice: the first finishes the intent, the second replays it.
func TestOnboard_Duplicate_OneIssuerAgent(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	first := e.connect(token, a.Id, "k1", "10.00")
	second := e.connect(token, a.Id, "k1", "10.00")
	if first.Code != http.StatusCreated || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if id := e.issuer.AgentID(conn, a.Id.String()); id == "" || id != e.issuerID(a.Id) {
		t.Errorf("issuer agent %q, link holds %q: want the one agent", id, e.issuerID(a.Id))
	}
	if n := e.spy.n("Onboard"); n != 2 || e.linkRows() != 1 || e.mainBalance(conn) != 90*usd {
		t.Errorf("%d Onboard calls, %d links, balance %d; want 2, 1 and 90 USD", n, e.linkRows(), e.mainBalance(conn))
	}
}

// B10, ADR 0070: connects with different keys race the recovery job for one stranded intent. One of them finishes it,
// the rest see the link, and nothing hangs on the two-connection pool.
func TestOnboard_Concurrent_OneLink(t *testing.T) {
	e := newLimitedEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true
	if rec := e.connect(token, a.Id, "k0", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	e.clk.Advance(31 * time.Second)

	var recoverErr error
	replies := burst(t, 21, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		if i == 0 {
			recoverErr = e.links.RecoverOnce(ctx)
			return nil
		}
		return e.callCtx(ctx, http.MethodPost, issuerPath(a.Id, ""), token, uuid.NewString(), `{"opening_allocation":"10.00"}`)
	})
	if recoverErr != nil {
		t.Fatal(recoverErr)
	}
	created := 0
	for i, rec := range replies[1:] {
		switch {
		case rec.Code == http.StatusCreated:
			created++
		case rec.Code == http.StatusConflict && reasonOf(t, rec) == "already_connected":
		default:
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if created > 1 {
		t.Errorf("%d connects answered 201, want at most one", created)
	}
	if n := e.count("select count(*) from agent_issuer_links where status = 'active'"); n != 1 || e.linkRows() != 1 {
		t.Errorf("%d active links of %d, want one", n, e.linkRows())
	}
	if bal, r := e.mainBalance(conn), e.spy.n("ReplaceCard"); bal != 90*usd || r != 1 {
		t.Errorf("main balance %d, %d ReplaceCard calls; want 90 USD and 1", bal, r)
	}
}

// ADR 0070: with the issuer down, recovery tries ten times, then stops with one error line that names the agent and
// nothing secret. The owner's repeat still finishes the link.
func TestRecovery_GivesUpAfterTenAttemptsAndLogsByID(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.issuer.SetUnavailable(true)
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("connect with the issuer down: %d %s", rec.Code, rec.Body)
	}
	e.clk.Advance(31 * time.Second)
	for range 12 {
		e.recoverLinks()
	}
	if n := e.spy.n("Onboard"); n != 11 {
		t.Errorf("%d Onboard calls, want the request's and 10 recovery attempts", n)
	}
	if n := e.count("select onboard_attempts from agent_issuer_links where agent_id = $1 and status = 'pending'", a.Id); n != 10 {
		t.Errorf("%d attempts recorded, want 10 and the link still pending", n)
	}
	var gaveUp []map[string]any
	for line := range strings.Lines(logs.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["level"] == "ERROR" && strings.Contains(rec["msg"].(string), "gave up finishing a link intent") {
			gaveUp = append(gaveUp, rec)
		}
	}
	if len(gaveUp) != 1 || gaveUp[0]["agent"] != a.Id.String() {
		t.Fatalf("give-up lines %v, want one naming the agent", gaveUp)
	}
	for k := range gaveUp[0] {
		if k != "time" && k != "level" && k != "msg" && k != "agent" && k != "error" {
			t.Errorf("the give-up line carries %q", k)
		}
	}
	if strings.Contains(logs.String(), conn.Secret) {
		t.Error("a log line holds the client secret")
	}

	e.issuer.SetUnavailable(false)
	if rec := e.connect(token, a.Id, "k2", "10.00"); rec.Code != http.StatusCreated {
		t.Fatalf("the owner's repeat: %d %s", rec.Code, rec.Body)
	}
	if e.pendingLinks() != 0 || e.mainBalance(conn) != 90*usd {
		t.Errorf("%d pending links, main balance %d", e.pendingLinks(), e.mainBalance(conn))
	}
}

// ADR 0070: an agent closed while its link was pending. Recovery finishes the link, so the gateway learns the issuer
// agent, and starts closing it; the loop then returns the opening allocation to the owner.
func TestRecovery_ClosedAgentIsFinishedThenOffboarded(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(http.MethodDelete, "/v1/agents/"+a.Id.String(), token, "kc", ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	e.clk.Advance(31 * time.Second)
	e.recoverLinks()
	if s := e.linkRow(a.Id).Status; s != "closing" {
		t.Fatalf("link %q after recovery, want closing", s)
	}
	for range 3 { // the first pass asks the issuer to close the agent, a later one sees it closed
		e.loop()
	}
	if s, bal := e.linkRow(a.Id).Status, e.mainBalance(conn); s != "closed" || bal != 100*usd {
		t.Errorf("link %q, main balance %d; want closed and the money back", s, bal)
	}
}

// ADR 0070: recovery leaves an agent alone while a request holds it.
func TestRecovery_SkipsAnAgentARequestHolds(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.spy.loseOnboardReply = true
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
	}
	e.clk.Advance(31 * time.Second)

	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "select id from agents where id = $1 for update", a.Id); err != nil {
		t.Fatal(err)
	}
	calls := e.spy.total()
	e.recoverLinks()
	if n := e.spy.total(); n != calls {
		t.Errorf("%d issuer calls for an agent a request holds", n-calls)
	}
	if n := e.count("select onboard_attempts from agent_issuer_links where agent_id = $1", a.Id); n != 0 {
		t.Errorf("%d attempts counted, want none", n)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	e.recoverLinks()
	if s := e.linkRow(a.Id).Status; s != "active" {
		t.Errorf("link %q once the request let go, want active", s)
	}
}

// B10: an opening allocation the main balance cannot cover leaves the agent connected with nothing on the card.
func TestOnboard_AllocationRefused_ConnectedWithZero(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)

	rec := e.connect(token, a.Id, "k1", "500.00")
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	got := decodeLink(t, rec)
	if got.OpeningAllocation == nil || *got.OpeningAllocation != api.AgentIssuerOpeningAllocation("refused") || got.Status != api.AgentIssuerStatus("active") {
		t.Fatalf("reply %+v", got)
	}
	if bal := e.mainBalance(conn); bal != 100*usd {
		t.Errorf("main balance %d, want 100 USD untouched", bal)
	}
	if e.linkRow(a.Id).OnboardedAt == nil {
		t.Error("the agent is not connected")
	}
	if rec := e.call(http.MethodPost, issuerPath(a.Id, "/allocations"), token, "k2", `{"amount":"20.00"}`); rec.Code != http.StatusOK {
		t.Errorf("topping up afterwards: %d %s", rec.Code, rec.Body)
	}
	if bal := e.mainBalance(conn); bal != 80*usd {
		t.Errorf("main balance %d, want 80 USD", bal)
	}
}

func TestOnboard_Refusals(t *testing.T) {
	e := newEnv(t)
	_, noConn := e.signUp("none@example.com")
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)

	check := func(name string, rec *httptest.ResponseRecorder, code int, reason string) {
		t.Helper()
		if rec.Code != code || reasonOf(t, rec) != reason {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, code, reason)
		}
	}
	other := e.call(http.MethodPost, "/v1/agents", noConn, uuid.NewString(), createBody)
	var oa agentReply
	decode(t, other, &oa)
	check("no connection", e.connect(noConn, oa.Id, "k0", "1.00"), http.StatusConflict, "no_connection")
	for name, opening := range map[string]string{"sub-cent": "1.005", "sign": "-1.00", "text": "ten", "empty": ""} {
		check(name, e.connect(token, a.Id, uuid.NewString(), opening), http.StatusBadRequest, "invalid_request")
	}
	if rec := e.call(http.MethodPost, issuerPath(a.Id, ""), token, "kx", `{"opening_allocation":"1.00","extra":1}`); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown field: %d", rec.Code)
	}

	e.issuer.Revoke(conn)
	check("revoked pair", e.connect(token, a.Id, "k1", "1.00"), http.StatusUnprocessableEntity, "connection_rejected")
	// ADR 0070: the refusals before the issuer call write nothing; the revoked pair leaves a's intent.
	if n := e.pendingLinks(); n != 1 || e.linkRows() != 1 {
		t.Fatalf("%d pending of %d link rows after refusals, want a's intent only", n, e.linkRows())
	}

	token2, _ := e.connectedOwner("b@example.com", 100)
	b := e.mustCreateAgent(token2)
	e.issuer.SetUnavailable(true)
	check("issuer down", e.connect(token2, b.Id, "k2", "1.00"), http.StatusBadGateway, "issuer_unavailable")
	e.issuer.SetUnavailable(false)
	// ADR 0070: the outage leaves b's intent too, and the next connect finishes it.
	if n := e.pendingLinks(); n != 2 || e.linkRows() != 2 {
		t.Fatalf("%d pending of %d link rows after an outage, want a's and b's intents", n, e.linkRows())
	}
	check("first", e.connect(token2, b.Id, "k3", "1.00"), http.StatusCreated, "")
	if n := e.pendingLinks(); n != 1 {
		t.Fatalf("%d pending links after b's connect, want a's only", n)
	}
	check("again with another key", e.connect(token2, b.Id, "k4", "1.00"), http.StatusConflict, "already_connected")
	if rec := e.call(http.MethodDelete, "/v1/agents/"+b.Id.String(), token2, "kc", ""); rec.Code != http.StatusOK {
		t.Fatalf("close: %d", rec.Code)
	}
	check("closed agent", e.connect(token2, b.Id, "k5", "1.00"), http.StatusConflict, "agent_closed")
}

// B10: a repeat of the same request replays the first reply and calls the issuer once.
func TestOnboard_Duplicate(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	first := e.connect(token, a.Id, "k1", "10.00")
	second := e.connect(token, a.Id, "k1", "10.00")
	if first.Code != http.StatusCreated || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.spy.n("Onboard"); n != 1 || e.linkRows() != 1 || e.mainBalance(conn) != 90*usd {
		t.Fatalf("%d Onboard calls, %d links, balance %d", n, e.linkRows(), e.mainBalance(conn))
	}
	if rec := e.connect(token, a.Id, "k1", "11.00"); rec.Code != http.StatusConflict || reasonOf(t, rec) != "idempotency_conflict" {
		t.Fatalf("the same key with another amount: %d %s", rec.Code, rec.Body)
	}
}

// B10: parallel requests with one key make one agent at the issuer; with different keys exactly one wins.
func TestOnboard_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, issuerPath(a.Id, ""), token, "shared", `{"opening_allocation":"10.00"}`)
	})
	for i, rec := range replies {
		if rec.Code != http.StatusCreated || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.spy.n("Onboard"); n != 1 || e.linkRows() != 1 || e.mainBalance(conn) != 90*usd {
		t.Errorf("%d Onboard calls, %d links, balance %d", n, e.linkRows(), e.mainBalance(conn))
	}

	b := e.mustCreateAgent(token)
	var mu sync.Mutex
	codes := map[int]int{}
	burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		rec := e.callCtx(ctx, http.MethodPost, issuerPath(b.Id, ""), token, uuid.NewString(), `{"opening_allocation":"1.00"}`)
		mu.Lock()
		codes[rec.Code]++
		mu.Unlock()
		return rec
	})
	if codes[http.StatusCreated] != 1 || codes[http.StatusConflict] != 19 {
		t.Errorf("replies by status %v, want one 201 and 19 409", codes)
	}
	if n := e.spy.n("Onboard"); n != 2 || e.linkRows() != 2 {
		t.Errorf("%d Onboard calls, %d links, want 2 and 2", n, e.linkRows())
	}
}

func TestMoney_AllocateAndReturn(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")

	rec := e.call(http.MethodPost, issuerPath(agent, "/allocations"), token, "k1", `{"amount":"15.50"}`)
	if rec.Code != http.StatusOK || decodeLink(t, rec).Status != api.AgentIssuerStatus("active") {
		t.Fatalf("allocate: %d %s", rec.Code, rec.Body)
	}
	if bal := e.mainBalance(conn); bal != 74_500_000 {
		t.Errorf("main balance %d after allocating 15.50", bal)
	}
	if rec = e.call(http.MethodPost, issuerPath(agent, "/returns"), token, "k2", `{"amount":"5.25"}`); rec.Code != http.StatusOK {
		t.Fatalf("return: %d %s", rec.Code, rec.Body)
	}
	if bal := e.mainBalance(conn); bal != 79_750_000 {
		t.Errorf("main balance %d after returning 5.25", bal)
	}

	cases := []struct {
		name, path, body string
		code             int
		reason           string
	}{
		{"allocate above the main balance", "/allocations", `{"amount":"500.00"}`, 422, "insufficient_funds"},
		{"return above the card balance", "/returns", `{"amount":"500.00"}`, 422, "insufficient_funds"},
		{"sub-cent", "/allocations", `{"amount":"1.005"}`, 400, "invalid_request"},
		{"zero", "/returns", `{"amount":"0.00"}`, 400, "invalid_request"},
		{"negative", "/allocations", `{"amount":"-1.00"}`, 400, "invalid_request"},
		{"no body", "/allocations", ``, 400, "invalid_request"},
		{"unknown field", "/returns", `{"amount":"1.00","agent":"x"}`, 400, "invalid_request"},
	}
	for _, c := range cases {
		if rec := e.call(http.MethodPost, issuerPath(agent, c.path), token, uuid.NewString(), c.body); rec.Code != c.code || reasonOf(t, rec) != c.reason {
			t.Errorf("%s: %d %s, want %d %s", c.name, rec.Code, rec.Body, c.code, c.reason)
		}
	}

	bare := e.mustCreateAgent(token)
	for _, p := range []string{"/allocations", "/returns"} {
		if rec := e.call(http.MethodPost, issuerPath(bare.Id, p), token, uuid.NewString(), `{"amount":"1.00"}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
			t.Errorf("%s without a card: %d %s", p, rec.Code, rec.Body)
		}
	}
	e.issuer.SetUnavailable(true)
	if rec = e.call(http.MethodPost, issuerPath(agent, "/allocations"), token, "k9", `{"amount":"1.00"}`); rec.Code != http.StatusBadGateway || reasonOf(t, rec) != "issuer_unavailable" {
		t.Errorf("issuer down: %d %s", rec.Code, rec.Body)
	}
}

// A repeat of an allocation or a return with the same key moves money once: the gateway replays its reply, and the
// issuer gets the same key.
func TestMoney_Duplicate(t *testing.T) {
	for _, route := range []struct{ path, method string }{{"/allocations", "Allocate"}, {"/returns", "Return"}} {
		t.Run(route.method, func(t *testing.T) {
			e := newEnv(t)
			token, conn := e.connectedOwner("a@example.com", 100)
			agent := e.onboarded(token, "20.00")
			before := e.mainBalance(conn)
			first := e.call(http.MethodPost, issuerPath(agent, route.path), token, "k1", `{"amount":"5.00"}`)
			second := e.call(http.MethodPost, issuerPath(agent, route.path), token, "k1", `{"amount":"5.00"}`)
			if first.Code != http.StatusOK || second.Code != first.Code || second.Body.String() != first.Body.String() {
				t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
			}
			want := before - 5*usd
			if route.method == "Return" {
				want = before + 5*usd
			}
			if n := e.spy.n(route.method); n != 1 || e.mainBalance(conn) != want {
				t.Errorf("%d issuer calls, balance %d, want 1 and %d", n, e.mainBalance(conn), want)
			}
			if rec := e.call(http.MethodPost, issuerPath(agent, route.path), token, "k1", `{"amount":"6.00"}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "idempotency_conflict" {
				t.Errorf("same key, other amount: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// The issuer moved the money and its reply was lost, so the gateway stored nothing. A repeat with the same key reaches
// the issuer with the same key, and the issuer moves nothing more.
func TestMoney_LostReply_RepeatMovesOnce(t *testing.T) {
	for _, route := range []struct{ path, method string }{{"/allocations", "Allocate"}, {"/returns", "Return"}} {
		t.Run(route.method, func(t *testing.T) {
			e := newEnv(t)
			token, conn := e.connectedOwner("a@example.com", 100)
			agent := e.onboarded(token, "20.00")
			before := e.mainBalance(conn)
			want := before - 5*usd
			if route.method == "Return" {
				want = before + 5*usd
			}
			e.spy.loseMoveReply = true
			if rec := e.call(http.MethodPost, issuerPath(agent, route.path), token, "k1", `{"amount":"5.00"}`); rec.Code != http.StatusBadGateway || reasonOf(t, rec) != "issuer_unavailable" {
				t.Fatalf("the lost reply: %d %s", rec.Code, rec.Body)
			}
			if got := e.mainBalance(conn); got != want {
				t.Fatalf("balance %d after the lost reply, want the issuer to have moved the money (%d)", got, want)
			}
			if rec := e.call(http.MethodPost, issuerPath(agent, route.path), token, "k1", `{"amount":"5.00"}`); rec.Code != http.StatusOK {
				t.Fatalf("the repeat: %d %s", rec.Code, rec.Body)
			}
			if n, got := e.spy.n(route.method), e.mainBalance(conn); n != 2 || got != want {
				t.Errorf("%d issuer calls, balance %d, want 2 and %d (moved once)", n, got, want)
			}
		})
	}
}

func TestMoney_Concurrent(t *testing.T) {
	for _, route := range []struct{ path, method string }{{"/allocations", "Allocate"}, {"/returns", "Return"}} {
		t.Run(route.method, func(t *testing.T) {
			e := newLimitedEnv(t)
			token, conn := e.connectedOwner("a@example.com", 100)
			agent := e.onboarded(token, "20.00")
			before := e.mainBalance(conn)
			replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
				return e.callCtx(ctx, http.MethodPost, issuerPath(agent, route.path), token, "shared", `{"amount":"5.00"}`)
			})
			for i, rec := range replies {
				if rec.Code != http.StatusOK || rec.Body.String() != replies[0].Body.String() {
					t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
				}
			}
			want := before - 5*usd
			if route.method == "Return" {
				want = before + 5*usd
			}
			if n := e.spy.n(route.method); n != 1 || e.mainBalance(conn) != want {
				t.Errorf("%d issuer calls, balance %d, want 1 and %d", n, e.mainBalance(conn), want)
			}
		})
	}
}

func TestReplaceCard_KeepsTheNewNumberSealed(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")
	e.issuer.SetOutcome(e.issuerID(agent), fake.OutcomeNotPermitted)

	rec := e.call(http.MethodPost, issuerPath(agent, "/card"), token, "k1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := decodeLink(t, rec); got.Card.Last4 != "0036" {
		t.Errorf("reply %+v, want the new card's last four", got)
	}
	number, err := e.links.OpenCard(e.linkRow(agent))
	if err != nil || number != fake.CardNotPermitted {
		t.Errorf("stored number %q, %v", number, err)
	}
	if strings.Contains(rec.Body.String(), fake.CardNotPermitted) {
		t.Error("the reply holds the number")
	}
	bare := e.mustCreateAgent(token)
	if rec := e.call(http.MethodPost, issuerPath(bare.Id, "/card"), token, "k2", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
		t.Errorf("without a card: %d %s", rec.Code, rec.Body)
	}
}

// ReplaceCard sends no issuer key of the owner's (ADR 0035), so a duplicate must be stopped by the gateway: one new card, not two.
func TestReplaceCard_Duplicate(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")
	first := e.call(http.MethodPost, issuerPath(agent, "/card"), token, "k1", "")
	second := e.call(http.MethodPost, issuerPath(agent, "/card"), token, "k1", "")
	if first.Code != http.StatusOK || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := e.spy.n("ReplaceCard"); n != 1 {
		t.Fatalf("%d ReplaceCard calls, want 1", n)
	}
}

func TestReplaceCard_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPost, issuerPath(agent, "/card"), token, "shared", "")
	})
	for i, rec := range replies {
		if rec.Code != http.StatusOK || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.spy.n("ReplaceCard"); n != 1 {
		t.Errorf("%d ReplaceCard calls, want 1", n)
	}
}

// ADR 0028 and 0035: a rule change reaches the issuer in the same request, floored to cents; with the issuer down it reaches it
// from the loop, and the link says it is not in step until then.
func TestSync_RuleChangeReachesTheIssuer(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")

	e.patch(token, agent, `{"rules":{"per_purchase":"2.349999","daily":"7"}}`)
	if l := e.issuer.Limits(e.issuerID(agent)); l.PerTxnMinor != 234 || l.DailyMinor != 700 {
		t.Errorf("issuer limits %+v, want the cap floored to 234 cents and 700", l)
	}
	if e.spy.n("SyncRules") != 2 { // once after onboarding, once for the change
		t.Errorf("%d SyncRules calls, want 2", e.spy.n("SyncRules"))
	}

	e.issuer.SetUnavailable(true)
	e.patch(token, agent, `{"rules":{"per_purchase":"4.00"}}`)
	link := e.linkRow(agent)
	if link.RulesSyncedVersion != 2 {
		t.Fatalf("synced version %d while the issuer is down, want the old 2", link.RulesSyncedVersion)
	}
	e.loop() // still down: nothing changes, and nothing breaks
	if e.linkRow(agent).RulesSyncedVersion != 2 {
		t.Fatal("the loop synced against a dead issuer")
	}
	e.issuer.SetUnavailable(false)
	e.loop()
	if v := e.linkRow(agent).RulesSyncedVersion; v != 3 {
		t.Errorf("synced version %d after the loop, want 3", v)
	}
	if l := e.issuer.Limits(e.issuerID(agent)); l.PerTxnMinor != 400 {
		t.Errorf("issuer cap %d cents, want 400", l.PerTxnMinor)
	}
	before := e.spy.n("SyncRules")
	e.loop()
	if e.spy.n("SyncRules") != before {
		t.Error("the loop sent rules the issuer already holds")
	}
}

// A rule change on an agent whose connection is broken is not sent: the checker owns a broken connection.
func TestSync_BrokenConnectionIsLeftAlone(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")
	if _, err := e.pool.Exec(context.Background(), "update issuer_connections set status = 'broken'"); err != nil {
		t.Fatal(err)
	}
	before := e.spy.n("SyncRules")
	e.patch(token, agent, `{"rules":{"per_purchase":"4.00"}}`)
	e.loop()
	if e.spy.n("SyncRules") != before || e.linkRow(agent).RulesSyncedVersion != 1 {
		t.Error("rules were sent through a broken connection")
	}
}

// ADR 0035: the gateway freezes first, and the issuer is told after that is committed. A failing issuer leaves the agent
// frozen here, and the loop freezes the card later.
func TestFreeze_GatewayBeforeIssuer(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "5.00")

	var gatewaySaw string
	e.spy.onFreeze = func(bool) { gatewaySaw = e.agentStatus(agent) } // a second connection: only committed state shows
	e.patch(token, agent, `{"frozen":true}`)
	if gatewaySaw != "frozen" {
		t.Errorf("the issuer was asked to freeze while the gateway said %q", gatewaySaw)
	}
	if !e.linkRow(agent).IssuerFrozen {
		t.Error("the issuer was not told")
	}

	e.spy.onFreeze = nil
	e.issuer.SetUnavailable(true)
	e.patch(token, agent, `{"frozen":false}`)
	if e.agentStatus(agent) != "active" || !e.linkRow(agent).IssuerFrozen {
		t.Fatal("the unfreeze should be saved here and wait for the issuer")
	}
	e.patch(token, agent, `{"frozen":true}`) // frozen again: the issuer never heard of the unfreeze
	e.issuer.SetUnavailable(false)
	e.loop()
	if e.agentStatus(agent) != "frozen" || !e.linkRow(agent).IssuerFrozen {
		t.Fatal("state after the outage")
	}

	e.issuer.SetUnavailable(true)
	e.patch(token, agent, `{"frozen":false}`)
	e.issuer.SetUnavailable(false)
	e.loop()
	if link := e.linkRow(agent); link.IssuerFrozen || e.agentStatus(agent) != "active" {
		t.Errorf("after the loop the issuer is still frozen: %+v", link)
	}
}

// B17: disconnecting marks the link closing at once and leaves it so until the issuer reports the agent closed.
func TestOffboard_ClosingUntilIssuerClosed(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")

	rec := e.call(http.MethodDelete, issuerPath(agent, ""), token, "k1", "")
	if rec.Code != http.StatusOK || decodeLink(t, rec).Status != api.AgentIssuerStatus("closing") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if e.spy.n("Offboard") != 1 || e.linkRow(agent).Status != "closing" {
		t.Fatalf("%d Offboard calls, link %q", e.spy.n("Offboard"), e.linkRow(agent).Status)
	}
	e.loop() // the issuer still reports closing
	if e.linkRow(agent).Status != "closing" || e.mainBalance(conn) != 90*usd {
		t.Fatalf("link %q, balance %d: the link must stay closing until the issuer says closed", e.linkRow(agent).Status, e.mainBalance(conn))
	}
	e.loop()
	if e.linkRow(agent).Status != "closed" || e.mainBalance(conn) != 100*usd {
		t.Errorf("link %q, balance %d, want closed and the money back", e.linkRow(agent).Status, e.mainBalance(conn))
	}
	if e.spy.n("Offboard") != 1 {
		t.Errorf("%d Offboard calls, want the one", e.spy.n("Offboard"))
	}
	if agentJSON := e.call(http.MethodGet, "/v1/agents/"+agent.String(), token, "", ""); agentJSON.Code != http.StatusOK {
		t.Error("the agent itself stays")
	}
	for _, p := range []string{"/allocations", "/returns", "/card"} {
		if rec := e.call(http.MethodPost, issuerPath(agent, p), token, uuid.NewString(), `{"amount":"1.00"}`); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
			t.Errorf("%s on a closed link: %d %s", p, rec.Code, rec.Body)
		}
	}
	if rec := e.connect(token, agent, "k2", "1.00"); rec.Code != http.StatusConflict || reasonOf(t, rec) != "already_connected" {
		t.Errorf("reconnecting: %d %s", rec.Code, rec.Body)
	}
}

// With the issuer down, the link is still marked closing and the loop asks later.
func TestOffboard_IssuerDown_LoopFinishes(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")
	e.issuer.SetUnavailable(true)
	if rec := e.call(http.MethodDelete, issuerPath(agent, ""), token, "k1", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	e.issuer.SetUnavailable(false)
	for range 3 {
		e.loop()
	}
	if e.linkRow(agent).Status != "closed" || e.mainBalance(conn) != 100*usd {
		t.Errorf("link %q, balance %d", e.linkRow(agent).Status, e.mainBalance(conn))
	}
}

func TestOffboard_NotConnected(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	if rec := e.call(http.MethodDelete, issuerPath(a.Id, ""), token, "k1", ""); rec.Code != http.StatusConflict || reasonOf(t, rec) != "not_connected" {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if n := e.spy.n("Offboard"); n != 0 {
		t.Errorf("%d Offboard calls for an agent with no link", n)
	}
}

func TestOffboard_Duplicate(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")
	first := e.call(http.MethodDelete, issuerPath(agent, ""), token, "k1", "")
	second := e.call(http.MethodDelete, issuerPath(agent, ""), token, "k1", "")
	other := e.call(http.MethodDelete, issuerPath(agent, ""), token, "k2", "")
	if first.Code != http.StatusOK || second.Body.String() != first.Body.String() || other.Code != http.StatusOK {
		t.Fatalf("first %d %s, second %d %s, other %d", first.Code, first.Body, second.Code, second.Body, other.Code)
	}
	if n := e.spy.n("Offboard"); n != 1 {
		t.Errorf("%d Offboard calls, want 1", n)
	}
}

func TestOffboard_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodDelete, issuerPath(agent, ""), token, "shared", "")
	})
	for i, rec := range replies {
		if rec.Code != http.StatusOK || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.spy.n("Offboard"); n != 1 {
		t.Errorf("%d Offboard calls, want 1", n)
	}
}

// B17: closing an agent that has a card closes the card too, after the agent is closed here.
func TestCloseAgent_OffboardsTheIssuer(t *testing.T) {
	e := newEnv(t)
	token, conn := e.connectedOwner("a@example.com", 100)
	agent := e.onboarded(token, "10.00")

	if rec := e.call(http.MethodDelete, "/v1/agents/"+agent.String(), token, "k1", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if e.agentStatus(agent) != "closed" || e.linkRow(agent).Status != "closing" || e.spy.n("Offboard") != 1 {
		t.Fatalf("agent %q, link %q, %d Offboard calls", e.agentStatus(agent), e.linkRow(agent).Status, e.spy.n("Offboard"))
	}
	e.loop()
	e.loop()
	if e.linkRow(agent).Status != "closed" || e.mainBalance(conn) != 100*usd {
		t.Errorf("link %q, balance %d", e.linkRow(agent).Status, e.mainBalance(conn))
	}
	// An agent with no card closes as before, with no issuer call.
	bare := e.mustCreateAgent(token)
	before := e.spy.n("Offboard")
	if rec := e.call(http.MethodDelete, "/v1/agents/"+bare.Id.String(), token, "k2", ""); rec.Code != http.StatusOK || e.spy.n("Offboard") != before {
		t.Errorf("closing an agent with no card: %d, %d extra Offboard calls", rec.Code, e.spy.n("Offboard")-before)
	}
}

// ADR 0034: removing a connection or linking another account waits for an onboarding that holds the connection row,
// and then sees the link it made.
func TestConnection_RemovalWaitsForOnboarding(t *testing.T) {
	e := newEnv(t)
	owner, token := e.signUp("a@example.com")
	conn := e.issuer.Connect(0)
	e.link(token, "kl", conn)
	agent := e.insertAgent(owner)

	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// What an onboarding does: the connection for share, then the link row.
	row, err := db.New(tx).GetActiveIssuerConnectionForShare(ctx, db.GetActiveIssuerConnectionForShareParams{OwnerID: owner, Issuer: "drizzle"})
	if err != nil {
		t.Fatal(err)
	}

	removed := make(chan *httptest.ResponseRecorder, 1)
	go func() { removed <- e.call(http.MethodDelete, drizzlePath, token, "kd", "") }()
	select {
	case rec := <-removed:
		t.Fatalf("the removal did not wait for the onboarding: %d %s", rec.Code, rec.Body)
	case <-time.After(500 * time.Millisecond):
	}
	if _, err := db.New(tx).InsertAgentIssuerLink(ctx, db.InsertAgentIssuerLinkParams{AgentID: agent, ConnectionID: row.ID}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-removed:
		if rec.Code != http.StatusConflict || reasonOf(t, rec) != "connection_in_use" {
			t.Fatalf("the removal after the onboarding: %d %s", rec.Code, rec.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the removal never finished")
	}
	if e.count("select count(*) from issuer_connections where status = 'removed'") != 0 {
		t.Error("a connection with a connected agent was removed")
	}
}

// P6: another owner cannot connect, top up, replace the card of or disconnect an agent that is not theirs, and
// nothing changes at the issuer.
func TestP6_AnotherOwnersAgentCannotBeConnected(t *testing.T) {
	e := newEnv(t)
	aToken, _ := e.connectedOwner("a@example.com", 100)
	bToken, _ := e.connectedOwner("b@example.com", 100)
	agent := e.onboarded(aToken, "5.00")
	bare := e.mustCreateAgent(aToken)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, issuerPath(bare.Id, ""), `{"opening_allocation":"1.00"}`},
		{http.MethodPost, issuerPath(agent, "/allocations"), `{"amount":"1.00"}`},
		{http.MethodPost, issuerPath(agent, "/returns"), `{"amount":"1.00"}`},
		{http.MethodPost, issuerPath(agent, "/card"), ``},
		{http.MethodDelete, issuerPath(agent, ""), ``},
	} {
		if rec := e.call(c.method, c.path, bToken, uuid.NewString(), c.body); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s as another owner: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	if e.linkRows() != 1 || e.linkRow(agent).Status != "active" || e.spy.n("Allocate")+e.spy.n("Return")+e.spy.n("ReplaceCard")+e.spy.n("Offboard") != 0 {
		t.Error("another owner's call reached the link or the issuer")
	}
}

func TestOnboard_WithoutAnIssuerIs404(t *testing.T) {
	e := newEnvWithoutAgentIssuer(t)
	_, token := e.signUp("a@example.com")
	a := e.mustCreateAgent(token)
	if rec := e.connect(token, a.Id, "k1", "1.00"); rec.Code != http.StatusNotFound {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if e.linkRows() != 0 {
		t.Error("a link was saved")
	}
}

// B22: with the issuer off, a pending link intent is neither tried nor counted, so it is not given up after ten passes
// in which nothing failed.
func TestRecovery_B22_IssuerOffCountsNoAttempts(t *testing.T) {
	e := newEnv(t)
	token, _ := e.connectedOwner("a@example.com", 100)
	a := e.mustCreateAgent(token)
	e.issuer.SetUnavailable(true)
	if rec := e.connect(token, a.Id, "k1", "10.00"); rec.Code != http.StatusBadGateway {
		t.Fatalf("connect with the issuer down: %d %s", rec.Code, rec.Body)
	}
	off := newEnvWith(t, e.pool, false, e.clk, nil)
	e.clk.Advance(31 * time.Second)
	for range 3 {
		off.recoverLinks()
	}
	if n := off.count("select onboard_attempts from agent_issuer_links where agent_id = $1 and status = 'pending'", a.Id); n != 0 {
		t.Errorf("%d attempts counted with the issuer off, want 0 and the link still pending", n)
	}
	if n := off.spy.total(); n != 0 {
		t.Errorf("%d issuer calls with the issuer off", n)
	}
}
