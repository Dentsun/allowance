package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/owners"
)

// profileLabels are the form's labels for the API's field names.
var profileLabels = map[string]string{
	"name": "Full name", "email": "Email", "line_one": "Address line 1", "city": "City", "region": "Region",
	"postal_code": "Postal code", "country": "Country",
}

func missingLabels(missing []string) string {
	labels := make([]string, len(missing))
	for i, m := range missing {
		labels[i] = profileLabels[m]
	}
	return strings.Join(labels, ", ")
}

func (s *server) profile(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	p := profilePage{Idem: newKey()}
	status, body := s.call(r, http.MethodGet, "/v1/profile", token, "", nil)
	switch {
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case status != http.StatusOK || json.Unmarshal(body, &p.Profile) != nil:
		p.Unread, p.Error = true, serverTrouble
	}
	render(w, r, profileView(p))
}

// saveProfile checks the form with the API's own rules before it calls the API, so a refusal names the field.
func (s *server) saveProfile(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	typed := owners.Profile{
		Name: field("name"), Email: field("email"), Phone: field("phone"), LineOne: field("line_one"), LineTwo: field("line_two"),
		City: field("city"), Region: field("region"), PostalCode: field("postal_code"), Country: field("country"),
	}
	again := profilePage{Idem: newKey(), Profile: pageProfile(typed)}
	clean, err := typed.Clean()
	if err != nil {
		again.Error = "Check the fields and try again."
		var bad *owners.ProfileError
		if errors.As(err, &bad) {
			again.Error = bad.Message
		}
		w.WriteHeader(http.StatusBadRequest)
		render(w, r, profileView(again))
		return
	}
	in := api.ProfileInput{
		Name: clean.Name, Email: clean.Email, Phone: clean.Phone, LineOne: clean.LineOne, LineTwo: clean.LineTwo, City: clean.City,
		Region: clean.Region, PostalCode: clean.PostalCode, Country: clean.Country,
	}
	status, body := s.call(r, http.MethodPut, "/v1/profile", token, formKey(r), in)
	var saved api.Profile
	switch {
	case status == http.StatusOK && json.Unmarshal(body, &saved) == nil:
		render(w, r, profileView(profilePage{Idem: newKey(), Profile: saved, Notice: "Profile saved."}))
		return
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case reasonOf(body) == "idempotency_conflict":
		again.Error = sameFormTwice
	default:
		again.Error = serverTrouble
	}
	render(w, r, profileView(again))
}

// pageProfile is what the form shows for values the owner typed.
func pageProfile(p owners.Profile) api.Profile {
	missing := p.Missing()
	return api.Profile{
		Name: p.Name, Email: p.Email, Phone: p.Phone, LineOne: p.LineOne, LineTwo: p.LineTwo, City: p.City, Region: p.Region,
		PostalCode: p.PostalCode, Country: p.Country, Complete: len(missing) == 0, Missing: missing,
	}
}
