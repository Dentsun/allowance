package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/links"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/ratelimit"
	"github.com/Dentsun/allowance/internal/tasks"
	"github.com/Dentsun/allowance/internal/wallet"
)

const uniqueViolation = "23505"

// server implements ServerInterface. A handler that runs under the idempotency transaction must use q(r)
// for every query and never the pool: a second connection per request deadlocks under load.
type server struct {
	pool    *pgxpool.Pool
	tokens  *owners.Tokens
	wallets wallet.Keystore
	clock   clock.Clock
	// issuers are the issuers on offer by name; issuerSecrets seals the client secret of a connection.
	issuers       map[string]IssuerTarget
	issuerSecrets wallet.Keystore
	links         *links.Service
	tasks         *tasks.Service
	balances      *budget.Reader
	// activityPoll is how often an activity stream polls; done closes on shutdown.
	activityPoll time.Duration
	done         <-chan struct{}
	withdrawals  *purchases.Service
	faucet       *Faucet
	// webhooks seals webhook secrets; nil means webhooks are off. webhooksHTTP allows an http webhook URL.
	webhooks     wallet.Keystore
	webhooksHTTP bool
	// loginEmailLimit limits log-ins per normalized email; nil means no limit.
	loginEmailLimit *ratelimit.Limiter
	resumePayment   func(uuid.UUID) bool
	realMoney       bool
	// custody makes provider-held agents' accounts; nil means provider custody is not offered.
	custody ProviderCustody
}

func (s *server) q(r *http.Request) *db.Queries {
	if tx, ok := r.Context().Value(txKey).(pgx.Tx); ok {
		return db.New(tx)
	}
	return db.New(s.pool)
}

// decodeJSON reads one JSON value strictly. On failure it has already answered and returns false.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		if _, next := dec.Token(); !errors.Is(next, io.EOF) {
			err = errors.New("trailing data")
			if next != nil {
				err = next
			}
		}
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, reasonRequestTooLarge)
	} else {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
	}
	return false
}

func ownerBody(o db.Owner) Owner {
	return Owner{Id: o.ID, Email: o.Email, DeliveryAddress: o.DeliveryAddress, CreatedAt: o.CreatedAt.UTC()}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation
}

// isConstraint reports whether err is a unique violation of the named constraint.
func isConstraint(err error, name string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == name
}

// CreateOwner signs an owner up.
func (s *server) CreateOwner(w http.ResponseWriter, r *http.Request, _ CreateOwnerParams) {
	var in Credentials
	if !decodeJSON(w, r, &in) {
		return
	}
	email, err := owners.NormalizeEmail(in.Email)
	if err != nil || owners.ValidatePassword(in.Password) != nil {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	// shortcut: runs inside the idempotency transaction; the per-address sign-up limit (ADR 0056) bounds one client, but a burst from many addresses larger than the pool still holds every connection until the hashes drain; upgrade with a fail-fast 503 if that is seen.
	hash, err := owners.HashPassword(r.Context(), in.Password)
	if err != nil {
		writeInternal(w, r, "create owner: hash password", err)
		return
	}
	row, err := s.q(r).CreateOwner(r.Context(), db.CreateOwnerParams{Email: email, PasswordHash: hash})
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, reasonEmailTaken)
		return
	}
	if err != nil {
		writeInternal(w, r, "create owner: insert", err)
		return
	}
	writeJSON(w, http.StatusCreated, ownerBody(row))
}

// CreateSession logs an owner in. It is not under the idempotency transaction, so it uses the pool.
func (s *server) CreateSession(w http.ResponseWriter, r *http.Request, _ CreateSessionParams) {
	var in Credentials
	if !decodeJSON(w, r, &in) {
		return
	}
	email, emailErr := owners.NormalizeEmail(in.Email)
	if emailErr != nil || owners.ValidatePassword(in.Password) != nil {
		writeError(w, http.StatusUnauthorized, reasonInvalidCredentials)
		return
	}
	// Before the owner read and any hash, so a refusal reads alike for a known and an unknown email (ADR 0063).
	if ok, retry := s.loginEmailLimit.Allow(email); !ok {
		ratelimit.SetRetryAfter(w.Header(), retry)
		writeError(w, http.StatusTooManyRequests, reasonTooManyLogins)
		return
	}
	row, err := s.q(r).GetOwnerByEmail(r.Context(), email)
	if errors.Is(err, pgx.ErrNoRows) {
		// Same cost as a real check, so the answer time does not tell whether the email exists.
		if err := owners.VerifyAgainstDummy(r.Context(), in.Password); err != nil && r.Context().Err() == nil {
			writeInternal(w, r, "create session: dummy verification", err)
			return
		}
		writeError(w, http.StatusUnauthorized, reasonInvalidCredentials)
		return
	}
	if err != nil {
		writeInternal(w, r, "create session: find owner", err)
		return
	}
	ok, err := owners.VerifyPassword(r.Context(), in.Password, row.PasswordHash)
	if err != nil {
		writeInternal(w, r, "create session: verify password", err)
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, reasonInvalidCredentials)
		return
	}
	token, expires, err := s.tokens.Issue(row.ID)
	if err != nil {
		writeInternal(w, r, "create session: issue token", err)
		return
	}
	writeJSON(w, http.StatusOK, Session{Token: token, ExpiresAt: expires.UTC()})
}

// GetOwner returns the signed-in owner.
func (s *server) GetOwner(w http.ResponseWriter, r *http.Request) {
	id, _ := ownerFrom(r.Context())
	row, err := s.q(r).GetOwnerByID(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeUnauthorized(w) // a valid token for an owner that no longer exists
		return
	}
	if err != nil {
		writeInternal(w, r, "get owner", err)
		return
	}
	writeJSON(w, http.StatusOK, ownerBody(row))
}

// UpdateOwner sets or clears the signed-in owner's delivery address.
func (s *server) UpdateOwner(w http.ResponseWriter, r *http.Request, _ UpdateOwnerParams) {
	var in struct {
		DeliveryAddress *string `json:"delivery_address"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	address, ok := validDeliveryAddress(w, in.DeliveryAddress)
	if !ok {
		return
	}
	id, _ := ownerFrom(r.Context())
	row, err := s.q(r).SetDeliveryAddress(r.Context(), db.SetDeliveryAddressParams{ID: id, DeliveryAddress: address})
	if errors.Is(err, pgx.ErrNoRows) {
		writeUnauthorized(w)
		return
	}
	if err != nil {
		writeInternal(w, r, "update owner", err)
		return
	}
	writeJSON(w, http.StatusOK, ownerBody(row))
}

// validDeliveryAddress returns the normalized address. When it is invalid it has already answered.
func validDeliveryAddress(w http.ResponseWriter, in *string) (string, bool) {
	if in != nil {
		if address, err := owners.NormalizeDeliveryAddress(*in); err == nil {
			return address, true
		}
	}
	writeError(w, http.StatusBadRequest, reasonInvalidRequest)
	return "", false
}
