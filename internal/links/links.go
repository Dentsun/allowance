// Package links connects an agent to an owner's card issuer and keeps the two in step: it onboards the agent, seals
// its card, sends the rules and the freeze state the issuer enforces, and walks a disconnecting agent from closing to
// closed. The gateway's own rules stay authoritative (ADR 0015): a failure here can only make a card payment wait.
package links

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
	"github.com/Dentsun/allowance/internal/wallet"
)

// callTimeout bounds one issuer call made on behalf of one agent.
const callTimeout = 10 * time.Second

// Link statuses. A pending link is an intent written before the issuer call (ADR 0070); no reader treats it as a link.
const (
	StatusPending = "pending"
	StatusActive  = "active"
	StatusClosing = "closing"
	StatusClosed  = "closed"
)

// The recovery job finishes a pending link once no request can still be finishing it, and gives up after
// maxOnboardAttempts failed tries (ADR 0070).
const (
	intentMinAge       = 30 * time.Second
	maxOnboardAttempts = 10
)

// ErrAlreadyLinked is an agent that has a link already. An agent is connected once, so a closed link stays closed:
// the issuer would answer a second onboarding of the same agent ID with the closed agent.
var ErrAlreadyLinked = errors.New("links: the agent already has a link")

// ErrNotOffered is a connection whose issuer this gateway has no client for.
var ErrNotOffered = errors.New("links: the issuer is not offered")

// openingLimitMicros is the smallest cap and daily limit the issuer accepts (1 cent). Onboarding sends it instead of
// the agent's rules, so the body for one agent can never differ between a first attempt whose reply was lost and its
// retry, whatever the owner changed in between; the real rules follow in SyncRules.
const openingLimitMicros = 10_000

// Service connects agents to issuers. Issuers maps an issuer name to its client.
type Service struct {
	pool    *pgxpool.Pool
	intents *pgxpool.Pool // only for Intend, so an intent never waits for a connection a request holds
	clock   clock.Clock
	issuers map[string]issuer.Issuer
	secrets wallet.Keystore // the keystore the connections package opens client secrets with
	cards   wallet.Keystore
}

// New returns a Service. At most one issuer is offered, and Offered relies on that. intents is a small pool of its own that Intend writes through, secrets opens the sealed client
// secrets, and cards seals the card numbers.
func New(pool, intents *pgxpool.Pool, clk clock.Clock, issuers map[string]issuer.Issuer, secrets, cards wallet.Keystore) *Service {
	return &Service{pool: pool, intents: intents, clock: clk, issuers: issuers, secrets: secrets, cards: cards}
}

// Offers reports whether the issuer called name can be used to connect agents.
func (s *Service) Offers(name string) bool {
	_, ok := s.issuers[name]
	return ok
}

// Offered returns the issuer this gateway offers. Configuration allows at most one, so a gateway with none returns false.
func (s *Service) Offered() (string, bool) {
	for name := range s.issuers {
		return name, true
	}
	return "", false
}

// CardAAD is what a card number is sealed against: the agent, so a number copied to another agent's row does not open.
func CardAAD(agent uuid.UUID) []byte { return []byte("card\n" + agent.String()) }

// OpenCard returns the agent's card number. Nothing in a reply, a log line or an activity row may carry it.
func (s *Service) OpenCard(link db.AgentIssuerLink) (string, error) {
	n, err := s.cards.Open(link.CardEnc, CardAAD(link.AgentID))
	return string(n), err
}

// Session is one issuer and one connection, ready for calls.
type Session struct {
	Issuer issuer.Issuer
	Conn   issuer.Connection
}

// Dial opens the connection's secret and finds its issuer's client.
func (s *Service) Dial(row db.IssuerConnection) (Session, error) {
	iss, ok := s.issuers[row.Issuer]
	if !ok {
		return Session{}, ErrNotOffered
	}
	conn, err := connections.Open(s.secrets, row)
	if err != nil {
		return Session{}, err
	}
	return Session{Issuer: iss, Conn: conn}, nil
}

// Intend commits the agent's pending link before any issuer call (ADR 0070), so a crash after the issuer acted leaves
// a record that the recovery job finishes. It runs in its own transaction on the intents pool, before the request
// locks the agent: its own agent lock would otherwise queue behind the request's, and the request pool could starve
// under a burst of connects (the agent lock is for no key update, so the insert's key check itself never waits). It
// writes nothing for an agent that is not the owner's, is closed, or has no active connection, and leaves the refusal
// to the request; an agent that has a link keeps it.
func (s *Service) Intend(ctx context.Context, owner, agentID uuid.UUID, openingMicros int64) error {
	name, ok := s.Offered()
	if !ok {
		return nil
	}
	tx, err := s.intents.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	agent, err := q.LockAgentForOwner(ctx, db.LockAgentForOwnerParams{ID: agentID, OwnerID: owner})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.Status == agents.StatusClosed) {
		return nil
	}
	if err != nil {
		return err
	}
	// For share, as onboarding always held it: removing the connection waits, then sees the intent (ADR 0034).
	row, err := q.GetActiveIssuerConnectionForShare(ctx, db.GetActiveIssuerConnectionForShareParams{OwnerID: owner, Issuer: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.clock.Now()
	_, err = q.InsertAgentIssuerLink(ctx, db.InsertAgentIssuerLinkParams{AgentID: agentID, ConnectionID: row.ID, OpeningMicros: openingMicros, RequestedAt: &now})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return tx.Commit(ctx)
}

// Onboard finishes the agent's pending link: the issuer's agent, its card and the rules. It runs in the caller's
// transaction, which must hold the agent's row lock and the connection row for share. The body sent to the issuer
// depends only on what cannot change (agent ID, name, expiry and the opening allocation the intent stored), so a repeat
// after a lost reply or a crash meets the agent it made and gets its card from ReplaceCard. A link that is no longer
// pending is ErrAlreadyLinked, and an opening allocation other than the intent's is an issuer conflict: the issuer
// would refuse the changed body for the same agent forever.
func (s *Service) Onboard(ctx context.Context, q *db.Queries, agent db.Agent, rules db.Rule, row db.IssuerConnection, openingMicros int64) (db.AgentIssuerLink, issuer.AllocationStatus, error) {
	sess, err := s.Dial(row)
	if err != nil {
		return db.AgentIssuerLink{}, "", err
	}
	intent, err := q.LockAgentIssuerLinkForOnboarding(ctx, agent.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.AgentIssuerLink{}, "", errors.New("links: no link intent to finish")
	}
	if err != nil {
		return db.AgentIssuerLink{}, "", err
	}
	if intent.Status != StatusPending {
		return db.AgentIssuerLink{}, "", ErrAlreadyLinked
	}
	if intent.OpeningMicros != openingMicros {
		return db.AgentIssuerLink{}, "", fmt.Errorf("links: the intent holds another opening allocation: %w", issuer.ErrConflict)
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	created, err := sess.Issuer.Onboard(callCtx, sess.Conn, issuer.AgentSpec{
		ID: agent.ID.String(), Name: agent.Name, OpeningAllocationMicros: openingMicros,
		Rules: issuer.Rules{PerPurchaseCapMicros: openingLimitMicros, DailyLimitMicros: openingLimitMicros, ExpiresAt: agent.ExpiresAt},
	})
	if err != nil {
		return db.AgentIssuerLink{}, "", err
	}
	card := created.Card
	if card == nil { // the reply was lost: the number is shown only once, so ask for a new card
		replaceCtx, cancelReplace := context.WithTimeout(ctx, callTimeout)
		defer cancelReplace()
		c, err := sess.Issuer.ReplaceCard(replaceCtx, sess.Conn, created.ID)
		if err != nil {
			return db.AgentIssuerLink{}, "", err
		}
		card = &c
	}
	sealed, err := s.cards.Seal([]byte(card.Number), CardAAD(agent.ID))
	if err != nil {
		return db.AgentIssuerLink{}, "", fmt.Errorf("links: seal the card: %w", err)
	}
	now := s.clock.Now()
	link, err := q.FinishOnboarding(ctx, db.FinishOnboardingParams{
		AgentID: agent.ID, IssuerAgentID: created.ID, CardEnc: sealed, CardLast4: card.Last4, CardExpiry: card.Expiry, OnboardedAt: &now,
	})
	if err != nil {
		return db.AgentIssuerLink{}, "", err
	}
	if err := syncLink(ctx, q, sess, link, agent, rules); err != nil {
		// Not fatal: the link is saved unsynced, card payments wait, and the loop sends the rules.
		slog.WarnContext(ctx, "links: the rules did not reach the issuer after onboarding", "agent", agent.ID, "error", err)
	} else if link, err = q.GetAgentIssuerLink(ctx, agent.ID); err != nil {
		return db.AgentIssuerLink{}, "", err
	}
	return link, created.Allocation, nil
}

// ReplaceCard asks the issuer for a new card and keeps its number sealed. It sends no key of the owner's: the issuer
// answers a repeated key with the same card and no number, which would leave the gateway holding a card it cannot use
// (ADR 0035). The caller's idempotency key makes the request run once here.
func (s *Service) ReplaceCard(ctx context.Context, q *db.Queries, link db.AgentIssuerLink, row db.IssuerConnection) (db.AgentIssuerLink, error) {
	sess, err := s.Dial(row)
	if err != nil {
		return db.AgentIssuerLink{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	card, err := sess.Issuer.ReplaceCard(callCtx, sess.Conn, link.IssuerAgentID)
	if err != nil {
		return db.AgentIssuerLink{}, err
	}
	sealed, err := s.cards.Seal([]byte(card.Number), CardAAD(link.AgentID))
	if err != nil {
		return db.AgentIssuerLink{}, fmt.Errorf("links: seal the card: %w", err)
	}
	return q.SetLinkCard(ctx, db.SetLinkCardParams{AgentID: link.AgentID, CardEnc: sealed, CardLast4: card.Last4, CardExpiry: card.Expiry})
}

// Move allocates money to the agent, or returns it to the owner's main balance when allocate is false. key is the
// request's Idempotency-Key, which the issuer uses to make a repeat move nothing.
func (s *Service) Move(ctx context.Context, row db.IssuerConnection, link db.AgentIssuerLink, micros int64, key string, allocate bool) error {
	sess, err := s.Dial(row)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if allocate {
		return sess.Issuer.Allocate(callCtx, sess.Conn, link.IssuerAgentID, micros, key)
	}
	return sess.Issuer.Return(callCtx, sess.Conn, link.IssuerAgentID, micros, key)
}

// ErrNotLinked is an agent that has no card link, or one whose onboarding never finished.
var ErrNotLinked = errors.New("links: the agent has no card link")

// CardView is an agent's card as its issuer reports it now. Status is the link's status, or the connection's when that
// is not active (broken); the amounts are set only for an active link on an active connection, whose issuer was asked.
// Last4 is the link row's card_last4, never the stored number (ADR 0057).
type CardView struct {
	Status          string
	Last4           string
	AvailableMicros int64
	HeldMicros      int64
}

// CardBalance reads the agent's card balance at its issuer. Whenever the link is readable the view carries its
// status, even when the issuer call then fails, so a caller can tell a card that is down from one that is not there.
func (s *Service) CardBalance(ctx context.Context, agentID uuid.UUID) (CardView, error) {
	q := db.New(s.pool)
	link, err := q.GetAgentLinkCardView(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && link.OnboardedAt == nil) {
		return CardView{}, ErrNotLinked
	}
	if err != nil {
		return CardView{}, err
	}
	view := CardView{Status: link.Status, Last4: link.CardLast4}
	if link.Status != StatusActive {
		return view, nil
	}
	row, err := q.GetIssuerConnectionByID(ctx, link.ConnectionID)
	if err != nil {
		return view, err
	}
	// pay_checkout refuses a card whose connection is not active, so the card is not shown as one that can pay, and a
	// rejected key pair is not sent to the issuer again.
	if row.Status != "active" {
		view.Status = row.Status
		return view, nil
	}
	sess, err := s.Dial(row)
	if errors.Is(err, ErrNotOffered) {
		return CardView{}, ErrNotLinked
	}
	if err != nil {
		return view, err
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	bal, err := sess.Issuer.Balance(callCtx, sess.Conn, link.IssuerAgentID)
	if err != nil {
		return view, err
	}
	view.AvailableMicros, view.HeldMicros = bal.AvailableMicros, bal.HeldMicros
	return view, nil
}

// Synced reports whether the issuer holds the rules version and the freeze state the gateway holds now.
func Synced(link db.AgentIssuerLink, agent db.Agent, rules db.Rule) bool {
	return link.RulesSyncedVersion == rules.Version && link.IssuerFrozen == (agent.Status == agents.StatusFrozen)
}

// syncLink sends what the issuer lacks: the rules when their version moved, then the freeze state when it differs. Each
// step is recorded when it succeeds, so a failure at the second leaves the first done.
func syncLink(ctx context.Context, q *db.Queries, sess Session, link db.AgentIssuerLink, agent db.Agent, rules db.Rule) error {
	if link.RulesSyncedVersion != rules.Version {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		err := sess.Issuer.SyncRules(callCtx, sess.Conn, link.IssuerAgentID, issuer.Rules{
			PerPurchaseCapMicros: rules.PerPurchaseMicro, DailyLimitMicros: rules.DailyMicro, ExpiresAt: agent.ExpiresAt,
		})
		cancel()
		if err != nil {
			return err
		}
		if err := q.SetLinkRulesSynced(ctx, db.SetLinkRulesSyncedParams{AgentID: link.AgentID, RulesSyncedVersion: rules.Version}); err != nil {
			return err
		}
	}
	frozen := agent.Status == agents.StatusFrozen
	if link.IssuerFrozen != frozen {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		if err := sess.Issuer.Freeze(callCtx, sess.Conn, link.IssuerAgentID, frozen); err != nil {
			return err
		}
		return q.SetLinkIssuerFrozen(ctx, db.SetLinkIssuerFrozenParams{AgentID: link.AgentID, IssuerFrozen: frozen})
	}
	return nil
}

// Reconcile brings one agent's link up to date: it sends the rules and the freeze state the issuer lacks, or, for a
// closing link, asks the issuer to close the agent and marks the link closed once Balance says it is. It does nothing
// when another pass holds the link, when the connection is not active, or when there is nothing to do. The link row
// stays locked during the issuer calls, so two passes cannot send an older state after a newer one. What succeeded is
// kept even when a later step failed; the error is the first failure.
func (s *Service) Reconcile(ctx context.Context, agentID uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	link, err := q.LockAgentIssuerLinkForSync(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.OnboardedAt == nil || link.Status == StatusClosed {
		return nil
	}
	row, err := q.GetIssuerConnectionByID(ctx, link.ConnectionID)
	if err != nil {
		return err
	}
	if row.Status != "active" {
		return nil
	}
	sess, err := s.Dial(row)
	if errors.Is(err, ErrNotOffered) {
		return nil
	}
	if err != nil {
		return err
	}
	var workErr error
	if link.Status == StatusClosing {
		workErr = offboard(ctx, q, sess, link)
	} else {
		var agent db.Agent
		var rules db.Rule
		if agent, workErr = q.GetAgent(ctx, agentID); workErr == nil {
			if rules, workErr = q.GetRules(ctx, agentID); workErr == nil {
				workErr = syncLink(ctx, q, sess, link, agent, rules)
			}
		}
	}
	if err := tx.Commit(context.WithoutCancel(ctx)); err != nil {
		return errors.Join(workErr, err)
	}
	return workErr
}

// offboard asks the issuer to close the agent unless it is closing already, and marks the link closed once the
// issuer reports the agent closed.
func offboard(ctx context.Context, q *db.Queries, sess Session, link db.AgentIssuerLink) error {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	bal, err := sess.Issuer.Balance(callCtx, sess.Conn, link.IssuerAgentID)
	if err != nil {
		return err
	}
	switch bal.Status {
	case issuer.StatusClosed:
		return q.SetLinkClosed(ctx, link.AgentID)
	case issuer.StatusClosing:
		return nil
	}
	return sess.Issuer.Offboard(callCtx, sess.Conn, link.IssuerAgentID)
}

// Once reconciles every link that needs it, one after the other.
func (s *Service) Once(ctx context.Context) error {
	ids, err := db.New(s.pool).ListLinksToReconcile(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.Reconcile(ctx, id); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "links: reconcile failed, it is tried again", "agent", id, "error", err)
		}
	}
	return nil
}

// RecoverOnce finishes the pending links a crash or a lost reply left behind, through the same Onboard path and the
// same body as the request (ADR 0070). It skips an agent a request or another pass holds. An attempt is counted even
// when it fails; after maxOnboardAttempts failures the link stays pending and one error line names the agent.
func (s *Service) RecoverOnce(ctx context.Context) error {
	cutoff := s.clock.Now().Add(-intentMinAge)
	ids, err := db.New(s.pool).ListDueLinkIntents(ctx, db.ListDueLinkIntentsParams{RequestedAt: &cutoff, OnboardAttempts: maxOnboardAttempts})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		attempts, err := s.recoverIntent(ctx, id)
		switch {
		case err == nil || ctx.Err() != nil:
		case attempts >= maxOnboardAttempts:
			slog.ErrorContext(ctx, "links: gave up finishing a link intent; the owner's repeat of the connect finishes it", "agent", id, "error", err)
		default:
			slog.WarnContext(ctx, "links: finishing a link intent failed, it is tried again", "agent", id, "error", err)
		}
	}
	return nil
}

// recoverIntent makes one attempt at the agent's pending link and returns the attempts counted so far. The count is
// committed even when Onboard failed, as Reconcile keeps partial work.
func (s *Service) recoverIntent(ctx context.Context, agentID uuid.UUID) (int32, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	agent, err := q.LockAgentForRecovery(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	intent, err := q.CountLinkIntentAttempt(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	row, err := q.GetIssuerConnectionByID(ctx, intent.ConnectionID)
	if err != nil {
		return intent.OnboardAttempts, err
	}
	// Returning before the commit rolls the count back: with the issuer off nothing failed, so nothing is counted.
	if row.Status != "active" || !s.Offers(row.Issuer) {
		return intent.OnboardAttempts, nil
	}
	rules, err := q.GetRules(ctx, agentID)
	if err != nil {
		return intent.OnboardAttempts, err
	}
	_, _, workErr := s.Onboard(ctx, q, agent, rules, row, intent.OpeningMicros)
	// A closed agent's card is closed once the gateway knows it: the reconcile loop then returns the money.
	if workErr == nil && agent.Status == agents.StatusClosed {
		if _, workErr = q.StartOffboarding(ctx, agentID); errors.Is(workErr, pgx.ErrNoRows) {
			workErr = nil
		}
	}
	if err := tx.Commit(context.WithoutCancel(ctx)); err != nil {
		return intent.OnboardAttempts, errors.Join(workErr, err)
	}
	return intent.OnboardAttempts, workErr
}

// RunRecovery finishes pending links at start and then every interval until ctx ends.
func (s *Service) RunRecovery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.RecoverOnce(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "links: could not list the link intents to finish", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Run reconciles at start and then every interval until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.Once(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "links: could not list the links to reconcile", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
