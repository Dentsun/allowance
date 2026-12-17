package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/netguard"
	"github.com/Dentsun/allowance/internal/wallet"
)

const (
	maxConcurrent = 8 // sends at once
	maxPerOwner   = 2 // sends at once for one owner, so a slow receiver cannot take every slot
	idleWake      = time.Second
)

// Deliverer sends the events of the events table to their owners' webhooks (ADR 0091). Any number of gateways may run
// one on a database: a row is claimed in a single statement and no transaction is held while it is sent.
type Deliverer struct {
	pool    *pgxpool.Pool
	clock   clock.Clock
	secrets wallet.Keystore
	client  *http.Client
	// allowHTTP is true in a local environment. A URL is checked again at send time, so an http one saved there is
	// not sent anywhere else.
	allowHTTP bool
}

// NewDeliverer returns a Deliverer that opens webhook secrets with secrets and sends with client (see NewClient).
// allowHTTP says an http URL may be sent to, as in a local environment.
func NewDeliverer(pool *pgxpool.Pool, clk clock.Clock, secrets wallet.Keystore, client *http.Client, allowHTTP bool) *Deliverer {
	return &Deliverer{pool: pool, clock: clk, secrets: secrets, client: client, allowHTTP: allowHTTP}
}

// Run sends every due event each time it ticks, until ctx ends.
func (d *Deliverer) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if _, err := d.Once(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "webhook delivery pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Once sends every event that is due now, and every one that becomes due as the pass delivers the one before it. It
// returns how many sends were made, failed ones included. At most 2 sends at once per owner is a limit of this call, so
// it holds for each gateway process and not across gateways. A worker that finds nothing to claim first gives up the
// events past 24 hours, which may free a later event of their purchase (ADR 0097). It then waits while any send is under
// way, because that send may free an owner or make a later event of a purchase due, and wakes every idleWake as well to
// pick up events written in the meantime.
func (d *Deliverer) Once(ctx context.Context) (sent int, err error) {
	q := db.New(d.pool)
	var (
		mu       sync.Mutex // also keeps two workers from claiming for an owner at its limit
		idle     = sync.NewCond(&mu)
		inflight = map[uuid.UUID]int{}
		active   int
		count    atomic.Int32
		firstErr error
		wg       sync.WaitGroup
	)
	for range maxConcurrent {
		wg.Go(func() {
			mu.Lock()
			defer mu.Unlock()
			for firstErr == nil {
				var busy []uuid.UUID
				for owner, n := range inflight {
					if n >= maxPerOwner {
						busy = append(busy, owner)
					}
				}
				row, err := q.ClaimEvent(ctx, db.ClaimEventParams{Now: d.clock.Now(), Busy: busy})
				switch {
				case err == nil:
					inflight[row.OwnerID]++
					active++
					count.Add(1)
					mu.Unlock()
					d.send(ctx, q, row)
					mu.Lock()
					inflight[row.OwnerID]--
					active--
					idle.Broadcast()
				case !errors.Is(err, pgx.ErrNoRows):
					firstErr = err
					idle.Broadcast()
				default:
					gaveUp, err := q.GiveUpStaleEvents(ctx, d.clock.Now())
					switch {
					case err != nil:
						firstErr = err
						idle.Broadcast()
					case gaveUp > 0: // claim again: a given-up event no longer holds back its purchase
					case active == 0:
						return
					default:
						idle.Wait()
					}
				}
			}
		})
	}
	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(idleWake)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				mu.Lock()
				idle.Broadcast()
				mu.Unlock()
			}
		}
	}()
	wg.Wait()
	close(stop)
	return int(count.Load()), firstErr
}

// envelope is the body of a webhook.
type envelope struct {
	ID        uuid.UUID `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Data      struct {
		Purchase json.RawMessage `json:"purchase"`
	} `json:"data"`
}

// send makes the attempt a claim stands for and records its result. Nothing but the event's ID, its attempt number, the
// reply's status and a fixed reason is logged: a transport error holds the URL and the address dialed, and the secret
// and the URL are the owner's.
func (d *Deliverer) send(ctx context.Context, q *db.Queries, row db.ClaimEventRow) {
	ok, status, why := d.post(ctx, row)
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second) // a shutdown mid-send must not lose the result
	defer cancel()
	var err error
	if ok {
		err = q.MarkEventDelivered(record, db.MarkEventDeliveredParams{ID: row.ID, Attempts: row.Attempts, Now: d.clock.Now()})
	} else {
		slog.WarnContext(ctx, "webhook delivery failed", "event", row.ID, "attempt", row.Attempts, "status", status, "why", why)
		err = q.GiveUpLateEvent(record, db.GiveUpLateEventParams{ID: row.ID, Attempts: row.Attempts, Now: d.clock.Now()})
	}
	if err != nil {
		slog.ErrorContext(ctx, "webhook delivery: result not recorded", "event", row.ID, "attempt", row.Attempts, "error", err)
	}
}

// post sends the event once. why is a fixed word, never the error's text.
func (d *Deliverer) post(ctx context.Context, row db.ClaimEventRow) (ok bool, status int, why string) {
	if ValidateURL(row.Url, d.allowHTTP) != nil {
		return false, 0, "url_unusable"
	}
	secret, err := d.secrets.Open(row.Secret, SecretAAD(row.OwnerID))
	if err != nil {
		return false, 0, "secret_unreadable"
	}
	env := envelope{ID: row.ID, Type: row.Type, CreatedAt: row.CreatedAt.UTC()}
	env.Data.Purchase = row.Payload
	body, err := json.Marshal(env)
	if err != nil {
		return false, 0, "body_unreadable"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, row.Url, bytes.NewReader(body))
	if err != nil {
		return false, 0, "url_unusable"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Allowance-Event-Id", row.ID.String())
	req.Header.Set("Allowance-Event-Type", row.Type)
	req.Header.Set("Allowance-Signature", Sign(secret, d.clock.Now(), body))
	resp, err := d.client.Do(req) //nolint:gosec // the owner's own webhook, checked when set and again at connect time by the client
	if err != nil {
		var timeout net.Error
		switch {
		case errors.Is(err, netguard.ErrRefused):
			return false, 0, "refused_address"
		case errors.As(err, &timeout) && timeout.Timeout():
			return false, 0, "timeout"
		}
		return false, 0, "transport_error"
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false, resp.StatusCode, "status"
	}
	return true, resp.StatusCode, ""
}
