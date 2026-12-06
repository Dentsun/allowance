package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/wallet"
)

// idempotencyExempt lists the mutating routes that take no key: login changes nothing, and a stored
// reply would hold a token.
var idempotencyExempt = map[string]bool{http.MethodPost + " /v1/sessions": true}

// DeriveFingerprintKey derives the key that fingerprints requests from the JWT key.
func DeriveFingerprintKey(jwtKey []byte) []byte {
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte("allowance idempotency fingerprint v1"))
	return mac.Sum(nil)
}

// fingerprint is keyed because a sign-up body holds the password: a plain hash of it stored beside the
// argon2id one would be a fast offline guess target.
func fingerprint(key []byte, r *http.Request, body []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(r.Method + "\n" + r.URL.Path + "\n" + r.URL.RawQuery + "\n"))
	mac.Write(body)
	return mac.Sum(nil)
}

// replyAAD binds a sealed reply to its row, so a reply copied under another key or owner does not open.
func replyAAD(owner uuid.UUID, key string) []byte { return []byte(owner.String() + "\n" + key) }

func validIdempotencyKey(k string) bool { return visibleASCII(k, 255) }

// visibleASCII reports whether s is 1 to limit characters, all in 0x21 to 0x7E.
func visibleASCII(k string, limit int) bool {
	if len(k) < 1 || len(k) > limit {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

// captured buffers a reply so it is written to the client only after the transaction commits.
type captured struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *captured) Header() http.Header { return c.header }

func (c *captured) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captured) Write(p []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(p)
}

func (c *captured) flush(w http.ResponseWriter) {
	for k, v := range c.header {
		w.Header()[k] = v
	}
	w.WriteHeader(c.status)
	_, _ = w.Write(c.body.Bytes())
}

// idempotency makes every mutating call safe to repeat. It claims the key by inserting a row inside the
// transaction that the handler then uses for its own writes (from the request context), so the key, the
// change and the stored reply commit together. A concurrent duplicate waits on the insert until the first
// request commits or rolls back. Only 2xx replies are stored: a failed request can be tried again. Stored
// replies are sealed, because a reply can carry an agent key that is shown once.
func idempotency(pool *pgxpool.Pool, fpKey []byte, replies wallet.Keystore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			route := r.Method + " " + routePattern(r)
			if r.Method == http.MethodGet || r.Method == http.MethodHead || idempotencyExempt[route] {
				next.ServeHTTP(w, r)
				return
			}
			key := r.Header.Get("Idempotency-Key")
			if !validIdempotencyKey(key) {
				writeError(w, http.StatusBadRequest, reasonInvalidRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					writeError(w, http.StatusRequestEntityTooLarge, reasonRequestTooLarge)
				} else {
					writeError(w, http.StatusBadRequest, reasonInvalidRequest)
				}
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			owner, _ := ownerFrom(r.Context()) // uuid.Nil for sign-up, which has no owner yet
			fp := fingerprint(fpKey, r, body)

			ctx := r.Context()
			tx, err := pool.Begin(ctx)
			if err != nil {
				writeInternal(w, r, "idempotency: begin transaction", err)
				return
			}
			rolledBack := context.WithoutCancel(ctx)
			defer func() { _ = tx.Rollback(rolledBack) }() // also covers a handler panic
			q := db.New(tx)
			arg := db.ClaimIdempotencyKeyParams{OwnerID: owner, Key: key, Route: route, RequestHash: fp}
			claimed, err := q.ClaimIdempotencyKey(ctx, arg)
			if err != nil {
				writeInternal(w, r, "idempotency: claim key", err)
				return
			}
			if claimed == 0 {
				replay(w, r, tx, replies, owner, key, fp)
				return
			}

			c := &captured{header: http.Header{}}
			hooks := &commitHooks{}
			next.ServeHTTP(c, r.WithContext(context.WithValue(context.WithValue(ctx, txKey, tx), hooksKey{}, hooks)))
			c.WriteHeader(http.StatusOK)
			if c.status < 200 || c.status > 299 {
				_ = tx.Rollback(rolledBack)
				c.flush(w)
				return
			}
			sealed, err := replies.Seal(c.body.Bytes(), replyAAD(owner, key))
			if err == nil {
				err = q.StoreIdempotentReply(ctx, db.StoreIdempotentReplyParams{
					OwnerID: owner, Key: key, StatusCode: int32(c.status), Response: sealed, //nolint:gosec // an HTTP status
				})
			}
			if err == nil {
				err = tx.Commit(ctx)
			}
			if err != nil {
				writeInternal(w, r, "idempotency: store reply and commit", err)
				return
			}
			hooks.run(rolledBack)
			c.flush(w)
		})
	}
}

// commitHooks are what a handler wants done once its change is committed and visible to everyone.
type commitHooks struct{ fns []func(context.Context) }

type hooksKey struct{}

// afterCommit runs fn once the request's transaction has committed, before the reply is sent, and never when the
// request fails or rolls back. It panics outside the idempotency transaction: running fn there could put its effect
// before the change it follows (ADR 0035).
func afterCommit(ctx context.Context, fn func(context.Context)) {
	h, ok := ctx.Value(hooksKey{}).(*commitHooks)
	if !ok {
		panic("api: afterCommit called outside the idempotency transaction")
	}
	h.fns = append(h.fns, fn)
}

func (h *commitHooks) run(ctx context.Context) {
	for _, fn := range h.fns {
		fn(ctx)
	}
}

// replay answers a request whose key was already used: the stored reply for the same request, 409 otherwise.
func replay(w http.ResponseWriter, r *http.Request, tx pgx.Tx, replies wallet.Keystore, owner uuid.UUID, key string, fp []byte) {
	row, err := db.New(tx).GetIdempotencyRow(r.Context(), db.GetIdempotencyRowParams{OwnerID: owner, Key: key})
	_ = tx.Rollback(context.WithoutCancel(r.Context()))
	if err != nil {
		writeInternal(w, r, "idempotency: read stored reply", err)
		return
	}
	if !hmac.Equal(row.RequestHash, fp) {
		writeError(w, http.StatusConflict, reasonIdempotencyConflict)
		return
	}
	body, err := replies.Open(row.Response, replyAAD(owner, key))
	if err != nil {
		writeInternal(w, r, "idempotency: open stored reply", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(row.StatusCode))
	_, _ = w.Write(body) //nolint:gosec // the JSON reply this gateway stored, not request input
}
