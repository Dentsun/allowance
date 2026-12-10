package api

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/owners"
)

func profileBody(p owners.Profile) Profile {
	missing := p.Missing()
	if missing == nil {
		missing = []string{}
	}
	return Profile{
		Name: p.Name, Email: p.Email, Phone: p.Phone, LineOne: p.LineOne, LineTwo: p.LineTwo, City: p.City, Region: p.Region,
		PostalCode: p.PostalCode, Country: p.Country, Complete: len(missing) == 0, Missing: missing,
	}
}

// GetProfile returns the signed-in owner's checkout profile, empty when none is saved.
func (s *server) GetProfile(w http.ResponseWriter, r *http.Request) {
	id, _ := ownerFrom(r.Context())
	row, err := s.q(r).GetOwnerProfile(r.Context(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeInternal(w, r, "get profile", err)
		return
	}
	writeJSON(w, http.StatusOK, profileBody(owners.ProfileOf(row)))
}

// PutProfile replaces the signed-in owner's checkout profile. The body is personal data, so it is never logged.
func (s *server) PutProfile(w http.ResponseWriter, r *http.Request, _ PutProfileParams) {
	var in ProfileInput
	if !decodeJSON(w, r, &in) {
		return
	}
	p, err := owners.Profile{
		Name: in.Name, Email: in.Email, Phone: in.Phone, LineOne: in.LineOne, LineTwo: in.LineTwo, City: in.City,
		Region: in.Region, PostalCode: in.PostalCode, Country: in.Country,
	}.Clean()
	if err != nil {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	id, _ := ownerFrom(r.Context())
	row, err := s.q(r).UpsertOwnerProfile(r.Context(), db.UpsertOwnerProfileParams{
		OwnerID: id, Name: p.Name, Email: p.Email, Phone: p.Phone, LineOne: p.LineOne, LineTwo: p.LineTwo, City: p.City,
		Region: p.Region, PostalCode: p.PostalCode, Country: p.Country,
	})
	if err != nil {
		writeInternal(w, r, "put profile", err)
		return
	}
	writeJSON(w, http.StatusOK, profileBody(owners.ProfileOf(row)))
}
