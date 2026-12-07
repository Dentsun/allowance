package budget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/links"
)

// CardUnavailable is the card status when the card's link or issuer could not be read within the bound.
const CardUnavailable = "unavailable"

// CardReader reads an agent's card at its issuer; *links.Service is the real one.
type CardReader interface {
	CardBalance(ctx context.Context, agentID uuid.UUID) (links.CardView, error)
}

// WalletBalance is the wallet's balance and what open reservations and withdrawals have already promised, in micros.
type WalletBalance struct {
	Balance  int64
	Reserved int64
}

// Available is what the wallet can still pay: never below zero, as funds can leave by other means.
func (w WalletBalance) Available() int64 { return max(w.Balance-w.Reserved, 0) }

// CardBalance is the card as get_budget shows it. Connected means an active link. Status is the link's status (active,
// closing, closed) or CardUnavailable; it is empty when the agent has no card. Available and Held are read only when
// Status is active.
type CardBalance struct {
	Connected bool
	Status    string
	Available int64
	Held      int64
	Last4     string // from the agent's link row, whatever the status; empty with no card
}

// Balances is one agent's two balances, the wallet and the card.
type Balances struct {
	Wallet WalletBalance
	Card   CardBalance
}

// Reader reads an agent's wallet and card balances for the agent's own view (get_budget) and the owner's page. It is the
// one place that bounds those reads.
type Reader struct {
	pool     *pgxpool.Pool
	balances BalanceReader
	cards    CardReader

	// Timeout caps each chain and issuer read.
	Timeout time.Duration
}

// NewReader returns a Reader with a 5 second bound. cards may be nil, which reads as no card.
func NewReader(pool *pgxpool.Pool, balances BalanceReader, cards CardReader) *Reader {
	return &Reader{pool: pool, balances: balances, cards: cards, Timeout: defaultBalanceTimeout}
}

// Read returns both balances. A wallet that cannot be read is an error wrapping ErrBalanceUnavailable. A card that
// cannot be read is not an error: its status says so, and the wallet part still answers. The two reads run together,
// so a hung chain and a hung issuer cost one bound, not two.
func (r *Reader) Read(ctx context.Context, agent db.Agent) (Balances, error) {
	var card CardBalance
	var reading sync.WaitGroup
	reading.Go(func() { card = r.card(ctx, agent.ID) })
	wallet, err := r.wallet(ctx, agent)
	reading.Wait()
	if err != nil {
		return Balances{}, err
	}
	return Balances{Wallet: wallet, Card: card}, nil
}

// readManyAtOnce is how many agents ReadMany reads together, so a long list never opens a connection or a chain call
// per agent.
const readManyAtOnce = 8

// AgentBalances is one agent's result in ReadMany: Err is set when its wallet could not be read within the bound.
type AgentBalances struct {
	Balances
	Err error
}

// ReadMany reads each agent's balances, at most readManyAtOnce together, under one overall bound of Timeout for the
// whole batch. An agent that fails or is not reached in time has its own Err; the others still answer. The results
// are in the order of agents.
func (r *Reader) ReadMany(ctx context.Context, agents []db.Agent) []AgentBalances {
	bound := r.Timeout
	if bound <= 0 {
		bound = defaultBalanceTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	out := make([]AgentBalances, len(agents))
	slots := make(chan struct{}, readManyAtOnce)
	var reading sync.WaitGroup
	for i, agent := range agents {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			out[i].Err = fmt.Errorf("%w: %w", ErrBalanceUnavailable, ctx.Err())
			continue
		}
		reading.Go(func() {
			defer func() { <-slots }()
			out[i].Balances, out[i].Err = r.Read(ctx, agent)
		})
	}
	reading.Wait()
	return out
}

// wallet reads the open reservations before the balance, as checkFunds does: a payment settling between the two reads
// can then only make the figure lower, never show money that is already promised.
func (r *Reader) wallet(ctx context.Context, agent db.Agent) (WalletBalance, error) {
	reserved, err := db.New(r.pool).WalletReservedTotal(ctx, agent.ID)
	if err != nil {
		return WalletBalance{}, fmt.Errorf("budget: read reservations: %w", err)
	}
	balance, err := readBalance(ctx, r.balances, agent.WalletAddress, r.Timeout)
	if err != nil {
		return WalletBalance{}, err
	}
	return WalletBalance{Balance: balance, Reserved: reserved}, nil
}

func (r *Reader) card(ctx context.Context, agentID uuid.UUID) CardBalance {
	if r.cards == nil {
		return CardBalance{}
	}
	cardCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	view, err := r.cards.CardBalance(cardCtx, agentID)
	switch {
	case errors.Is(err, links.ErrNotLinked):
		return CardBalance{}
	case err != nil:
		slog.WarnContext(ctx, "budget: card balance unavailable", "agent_id", agentID, "status", view.Status, "error", err)
		return CardBalance{Connected: view.Status == links.StatusActive, Status: CardUnavailable, Last4: view.Last4}
	}
	return CardBalance{Connected: view.Status == links.StatusActive, Status: view.Status, Available: view.AvailableMicros, Held: view.HeldMicros, Last4: view.Last4}
}

// readBalance reads one wallet's balance within timeout. A caller that left gets its own context error back: the
// chain did not fail. Any other failure wraps ErrBalanceUnavailable.
func readBalance(ctx context.Context, balances BalanceReader, address string, timeout time.Duration) (int64, error) {
	if timeout <= 0 {
		timeout = defaultBalanceTimeout
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	balance, err := balances.Balance(bctx, address)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("%w: %w", ErrBalanceUnavailable, err)
	}
	return balance, nil
}
