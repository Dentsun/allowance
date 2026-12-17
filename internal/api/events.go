package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/Dentsun/allowance/internal/db"
)

const (
	defaultEventLimit = 50
	maxEventLimit     = 100
	// eventSettle is how old an event must be before next_after moves past it: a number is handed out at insert, so a
	// lower one can still commit after a higher one is seen (ADR 0097). Statements time out after five seconds.
	eventSettle = 10 * time.Second
)

// ListEvents returns the owner's events numbered above after, lowest first. It reads only the owner's rows and makes no
// outbound call, so it works with webhooks off.
func (s *server) ListEvents(w http.ResponseWriter, r *http.Request, params ListEventsParams) {
	after, limit := int64(0), defaultEventLimit
	if params.After != nil {
		after = *params.After
	}
	if params.Limit != nil {
		limit = *params.Limit
	}
	if after < 0 || limit < 1 || limit > maxEventLimit {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	rows, err := s.q(r).ListOwnerEvents(r.Context(), db.ListOwnerEventsParams{OwnerID: owner, After: after, Lim: int32(limit)}) //nolint:gosec // limit is 1 to 100
	if err != nil {
		writeInternal(w, r, "list events", err)
		return
	}
	page := EventPage{Events: make([]Event, 0, len(rows)), NextAfter: after}
	settled := true
	now := s.clock.Now()
	for _, row := range rows {
		ev := Event{Seq: row.Seq, Id: row.ID, Type: row.Type, CreatedAt: row.CreatedAt.UTC()}
		ev.Data.Purchase = json.RawMessage(row.Payload)
		page.Events = append(page.Events, ev)
		settled = settled && now.Sub(row.CreatedAt) >= eventSettle
		if settled {
			page.NextAfter = row.Seq
		}
	}
	writeJSON(w, http.StatusOK, page)
}
