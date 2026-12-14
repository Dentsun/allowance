package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// maxHookBody bounds a webhook body the seller reads; the gateway's events are far smaller.
const maxHookBody = 64 << 10

// hook is a webhook receiver for the end-to-end suite. It logs each delivery as one line so the test can read it
// from the seller's log and check the signature itself, and answers 200 so the gateway counts it sent. It logs the
// signature header, which is a MAC and not the secret, and nothing else a receiver was not given.
func (s *seller) hook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHookBody))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	slog.Info("webhook delivery",
		"hook", r.PathValue("name"),
		"signature", r.Header.Get("Allowance-Signature"),
		"event_id", r.Header.Get("Allowance-Event-Id"),
		"event_type", r.Header.Get("Allowance-Event-Type"),
		"body", string(body))
	w.WriteHeader(http.StatusOK)
}
