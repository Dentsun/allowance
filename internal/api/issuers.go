package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/connections"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/issuer"
)

const (
	// verifyTimeout bounds the issuer check inside a link request: the request holds its idempotency transaction,
	// but no row lock, while it waits.
	verifyTimeout   = 10 * time.Second
	maxClientIDLen  = 255
	maxClientSecret = 512
)

// IssuerTarget is an issuer this gateway offers. BaseURL comes from the operator's configuration, never from a
// request, so an owner cannot send a client secret to an address of their choosing.
type IssuerTarget struct {
	Verifier issuer.Verifier
	BaseURL  string
}

func connectionBody(c db.IssuerConnection) IssuerConnection {
	return IssuerConnection{
		Issuer: c.Issuer, BaseUrl: c.BaseUrl, ClientId: c.ClientID, AccountId: c.IssuerAccountID,
		Status: IssuerConnectionStatus(c.Status), CheckedAt: utc(c.CheckedAt), CreatedAt: c.CreatedAt.UTC(),
	}
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// ListIssuerConnections returns the owner's connections that are not removed.
func (s *server) ListIssuerConnections(w http.ResponseWriter, r *http.Request) {
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListIssuerConnections(r.Context(), owner)
	if err != nil {
		writeInternal(w, r, "list issuer connections", err)
		return
	}
	out := make([]IssuerConnection, 0, len(rows))
	for _, row := range rows {
		out = append(out, connectionBody(row))
	}
	writeJSON(w, http.StatusOK, out)
}

// GetIssuerConnection returns one connection of the owner's.
func (s *server) GetIssuerConnection(w http.ResponseWriter, r *http.Request, name Issuer) {
	owner, _ := ownerFrom(r.Context())
	row, err := s.q(r).GetIssuerConnection(r.Context(), db.GetIssuerConnectionParams{OwnerID: owner, Issuer: name})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case err != nil:
		writeInternal(w, r, "get issuer connection", err)
	default:
		writeJSON(w, http.StatusOK, connectionBody(row))
	}
}

// PutIssuerConnection links the owner's issuer account. The pair is checked with the issuer before anything is
// written, so a failed check saves nothing, and the sealed secret is the only place the secret is kept.
func (s *server) PutIssuerConnection(w http.ResponseWriter, r *http.Request, name Issuer, _ PutIssuerConnectionParams) {
	target, ok := s.issuers[name]
	if !ok {
		writeError(w, http.StatusNotFound, reasonNotFound)
		return
	}
	var in IssuerConnectionPut
	if !decodeJSON(w, r, &in) {
		return
	}
	if !visibleASCII(in.ClientId, maxClientIDLen) || !visibleASCII(in.ClientSecret, maxClientSecret) {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	ctx, cancel := context.WithTimeout(r.Context(), verifyTimeout)
	defer cancel()
	account, err := target.Verifier.Verify(ctx, issuer.Connection{BaseURL: target.BaseURL, ClientID: in.ClientId, Secret: in.ClientSecret})
	if err != nil {
		writeVerifyError(w, r, err)
		return
	}
	sealed, err := s.issuerSecrets.Seal([]byte(in.ClientSecret), connections.SecretAAD(owner, name))
	if err != nil {
		writeInternal(w, r, "link issuer: seal the secret", err)
		return
	}
	now := s.clock.Now()
	// The lock comes first so the upsert's count of connected agents includes one that an onboarding just committed.
	err = s.q(r).LockIssuerConnection(r.Context(), db.LockIssuerConnectionParams{OwnerID: owner, Issuer: name})
	if err != nil {
		writeInternal(w, r, "link issuer: lock", err)
		return
	}
	row, err := s.q(r).UpsertIssuerConnection(r.Context(), db.UpsertIssuerConnectionParams{
		OwnerID: owner, Issuer: name, BaseUrl: target.BaseURL, ClientID: in.ClientId, SecretEnc: sealed,
		IssuerAccountID: account.ID, CheckedAt: &now,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusConflict, reasonConnectionInUse)
	case err != nil:
		writeInternal(w, r, "link issuer: save", err)
	default:
		writeJSON(w, http.StatusOK, connectionBody(row))
	}
}

// writeVerifyError answers a failed check. Only fixed reasons go out: nothing the issuer said is repeated.
func writeVerifyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, issuer.ErrBroken):
		writeError(w, http.StatusUnprocessableEntity, reasonConnectionRejected)
	case errors.Is(err, issuer.ErrMissingScope):
		writeError(w, http.StatusUnprocessableEntity, reasonMissingScope)
	case errors.Is(err, issuer.ErrNoSingleAccount):
		writeError(w, http.StatusUnprocessableEntity, reasonAccountNotSingle)
	default:
		slog.WarnContext(r.Context(), "issuer call: the issuer did not answer", "error", err)
		writeError(w, http.StatusBadGateway, reasonIssuerUnavailable)
	}
}

// DeleteIssuerConnection removes the owner's connection unless agents are still connected through it.
func (s *server) DeleteIssuerConnection(w http.ResponseWriter, r *http.Request, name Issuer, _ DeleteIssuerConnectionParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	// The lock comes first so the count of connected agents includes one that an onboarding just committed.
	if err := q.LockIssuerConnection(r.Context(), db.LockIssuerConnectionParams{OwnerID: owner, Issuer: name}); err != nil {
		writeInternal(w, r, "remove issuer connection: lock", err)
		return
	}
	row, err := q.RemoveIssuerConnection(r.Context(), db.RemoveIssuerConnectionParams{OwnerID: owner, Issuer: name})
	if errors.Is(err, pgx.ErrNoRows) {
		// Nothing was removed: either there is no live connection, or agents still use it.
		if _, err = q.GetIssuerConnection(r.Context(), db.GetIssuerConnectionParams{OwnerID: owner, Issuer: name}); err == nil {
			writeError(w, http.StatusConflict, reasonConnectionInUse)
			return
		}
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case err != nil:
		writeInternal(w, r, "remove issuer connection", err)
	default:
		writeJSON(w, http.StatusOK, connectionBody(row))
	}
}
