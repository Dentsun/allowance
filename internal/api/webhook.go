package api

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
)

// GetWebhook returns the owner's webhook, without its secret.
func (s *server) GetWebhook(w http.ResponseWriter, r *http.Request) {
	if s.webhooks == nil {
		writeError(w, http.StatusServiceUnavailable, reasonWebhooksOff)
		return
	}
	owner, _ := ownerFrom(r.Context())
	row, err := s.q(r).GetOwnerWebhook(r.Context(), owner)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	case err != nil:
		writeInternal(w, r, "get webhook", err)
	default:
		writeJSON(w, http.StatusOK, Webhook{Url: row.Url, CreatedAt: row.CreatedAt.UTC()})
	}
}

// PutWebhook sets the owner's webhook with a new secret, which this reply shows and nothing else ever does. The URL and
// the secret are the owner's, so neither is logged.
func (s *server) PutWebhook(w http.ResponseWriter, r *http.Request, _ PutWebhookParams) {
	if s.webhooks == nil {
		writeError(w, http.StatusServiceUnavailable, reasonWebhooksOff)
		return
	}
	var in WebhookInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if events.ValidateURL(in.Url, s.webhooksHTTP) != nil {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	secret, err := events.NewSecret()
	if err != nil {
		writeInternal(w, r, "put webhook: make secret", err)
		return
	}
	owner, _ := ownerFrom(r.Context())
	sealed, err := s.webhooks.Seal([]byte(secret), events.SecretAAD(owner))
	if err != nil {
		writeInternal(w, r, "put webhook: seal secret", err)
		return
	}
	row, err := s.q(r).UpsertOwnerWebhook(r.Context(), db.UpsertOwnerWebhookParams{OwnerID: owner, Url: in.Url, Secret: sealed, CreatedAt: s.clock.Now()})
	if err != nil {
		writeInternal(w, r, "put webhook", err)
		return
	}
	writeJSON(w, http.StatusOK, WebhookWithSecret{Url: row.Url, Secret: secret, CreatedAt: row.CreatedAt.UTC()})
}

// DeleteWebhook removes the owner's webhook and gives up the events still waiting to be sent, in one transaction.
func (s *server) DeleteWebhook(w http.ResponseWriter, r *http.Request, _ DeleteWebhookParams) {
	if s.webhooks == nil {
		writeError(w, http.StatusServiceUnavailable, reasonWebhooksOff)
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	if err := q.DeleteOwnerWebhook(r.Context(), owner); err != nil {
		writeInternal(w, r, "delete webhook", err)
		return
	}
	if err := q.GiveUpOwnerEvents(r.Context(), db.GiveUpOwnerEventsParams{OwnerID: owner, Now: s.clock.Now()}); err != nil {
		writeInternal(w, r, "delete webhook: give up pending events", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
