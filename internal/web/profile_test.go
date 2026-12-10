package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/api"
)

func profileForm(idem string) url.Values {
	return url.Values{
		"idem": {idem}, "name": {" Ada Lovelace "}, "email": {"ADA@example.com"}, "phone": {""}, "line_one": {"1 Test Street"},
		"line_two": {""}, "city": {"Springfield"}, "region": {"OR"}, "postal_code": {"97477"}, "country": {"us"},
	}
}

func (f *fakeAPI) keyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys)
}

func TestProfilePage_NeedsASession(t *testing.T) {
	g := newRig(t)
	before := g.api.keyCount()
	for method, form := range map[string]url.Values{http.MethodGet: nil, http.MethodPost: profileForm("k")} {
		rec := g.do(method, "/profile", form, nil)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s = %d %q, want 303 to /login", method, rec.Code, rec.Header().Get("Location"))
		}
	}
	if g.api.keyCount() != before {
		t.Error("a signed-out submit reached the API")
	}
}

func TestProfilePage_ShowsSavedValuesAndMissingFields(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.api.profile = api.ProfileInput{Name: "Ada <b>Lovelace</b>", Phone: "+15551234567", City: "Springfield", Country: "US"}
	rec := g.do(http.MethodGet, "/profile", nil, c)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	for _, want := range []string{
		`value="Ada &lt;b&gt;Lovelace&lt;/b&gt;"`, `value="Springfield"`, `value="+15551234567"`, `value="US"`,
		"Full name", "Email", "Phone (optional)", "Address line 1", "Address line 2 (optional)", "City", "Region", "Postal code", "Country",
		"Save profile", `action="/profile"`, `name="idem"`,
		"Goods purchases are declined until these are filled in: Email, Address line 1, Region, Postal code.",
		`<a href="/profile" aria-current="page">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the profile page lacks %s", want)
		}
	}
}

func TestProfilePage_SaveSendsTheFormKeyAndShowsSaved(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	rec := g.do(http.MethodPost, "/profile", profileForm("form-key-1"), c)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Profile saved.") {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	g.api.mu.Lock()
	key, got := g.api.keys[len(g.api.keys)-1], g.api.profile
	g.api.mu.Unlock()
	if key != "form-key-1" {
		t.Errorf("Idempotency-Key %q, want the form's", key)
	}
	if got.Name != "Ada Lovelace" || got.Email != "ada@example.com" || got.Country != "US" || got.Phone != "" {
		t.Errorf("the API got %+v", got)
	}
	if strings.Contains(body, "Goods purchases are declined") || !strings.Contains(body, `value="ada@example.com"`) {
		t.Errorf("the saved page should show the complete profile: %s", body)
	}
	if strings.Contains(body, `value="form-key-1"`) {
		t.Error("the page after a save reuses the submitted key")
	}
}

func TestProfilePage_BadCountryShowsTheSentenceAndCallsNoAPI(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	before := g.api.keyCount()
	form := profileForm("k")
	form.Set("country", "USA")
	rec := g.do(http.MethodPost, "/profile", form, c)
	body := rec.Body.String()
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, "Country must be a two-letter code, for example US.") {
		t.Fatalf("%d: %s", rec.Code, body)
	}
	if !strings.Contains(body, `value="Springfield"`) || !strings.Contains(body, `value="USA"`) {
		t.Error("the typed values were not kept")
	}
	if g.api.keyCount() != before {
		t.Error("an invalid form reached the API")
	}
}

func TestProfilePage_ReusedKeyShowsSameFormTwice(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	rec := g.do(http.MethodPost, "/profile", profileForm("reused-key"), c)
	if body := rec.Body.String(); !strings.Contains(body, sameFormTwice) || strings.Contains(body, "Profile saved.") {
		t.Fatalf("%d: %s", rec.Code, body)
	}
}

// A profile that could not be read shows empty fields; saving them would replace the stored profile, so the page
// offers no save.
func TestProfilePage_ReadFailsOffersNoSave(t *testing.T) {
	g := newRig(t)
	c := g.login(t)
	g.api.profileBad = true
	body := g.do(http.MethodGet, "/profile", nil, c).Body.String()
	if strings.Contains(body, "Save profile") || !strings.Contains(body, "saving is off") || !strings.Contains(body, serverTrouble) {
		t.Fatalf("the page after a failed read: %s", body)
	}
}
