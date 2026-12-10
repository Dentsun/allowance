package owners

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Dentsun/allowance/internal/db"
)

// Field limits, the same as the shop's, so a profile the gateway calls complete is never refused there (ADR 0074).
const (
	maxProfileText = 100
	maxPostalCode  = 20
	maxPhone       = 32
)

var countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

// Profile is an owner's checkout profile, which the gateway sends to a shop before a card payment. Empty means not
// given; Phone and LineTwo are optional.
type Profile struct {
	Name, Email, Phone, LineOne, LineTwo, City, Region, PostalCode, Country string
}

// ProfileError names the first field Clean refused. Message is a sentence an owner can read.
type ProfileError struct {
	Field, Message string
}

func (e *ProfileError) Error() string { return "owners: invalid profile field " + e.Field }

// ProfileOf reads a stored profile.
func ProfileOf(row db.OwnerProfile) Profile {
	return Profile{
		Name: row.Name, Email: row.Email, Phone: row.Phone, LineOne: row.LineOne, LineTwo: row.LineTwo,
		City: row.City, Region: row.Region, PostalCode: row.PostalCode, Country: row.Country,
	}
}

// Clean trims every field, lowercases the email and upper-cases the country, or returns a *ProfileError for the first
// field that is not plain text, is too long, or is not an email or a two-letter country. Empty fields are kept.
func (p Profile) Clean() (Profile, error) {
	fields := []struct {
		value       *string
		name, label string
		max         int
	}{
		{&p.Name, "name", "Full name", maxProfileText},
		{&p.Email, "email", "Email", 254},
		{&p.Phone, "phone", "Phone", maxPhone},
		{&p.LineOne, "line_one", "Address line 1", maxProfileText},
		{&p.LineTwo, "line_two", "Address line 2", maxProfileText},
		{&p.City, "city", "City", maxProfileText},
		{&p.Region, "region", "Region", maxProfileText},
		{&p.PostalCode, "postal_code", "Postal code", maxPostalCode},
		{&p.Country, "country", "Country", 2},
	}
	for _, f := range fields {
		*f.value = strings.TrimSpace(*f.value)
		v := *f.value
		switch {
		case !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl):
			return Profile{}, &ProfileError{f.name, f.label + " must be plain text."}
		case f.name != "country" && utf8.RuneCountInString(v) > f.max:
			return Profile{}, &ProfileError{f.name, fmt.Sprintf("%s must be at most %d characters.", f.label, f.max)}
		}
	}
	if p.Email != "" {
		email, err := NormalizeEmail(p.Email)
		if err != nil {
			return Profile{}, &ProfileError{"email", "Email must be an address like name@example.com."}
		}
		p.Email = email
	}
	if p.Country != "" {
		if p.Country = strings.ToUpper(p.Country); !countryPattern.MatchString(p.Country) {
			return Profile{}, &ProfileError{"country", "Country must be a two-letter code, for example US."}
		}
	}
	return p, nil
}

// Missing returns the required fields that are empty, in a fixed order.
func (p Profile) Missing() []string {
	var missing []string
	for _, f := range []struct{ name, value string }{
		{"name", p.Name}, {"email", p.Email}, {"line_one", p.LineOne}, {"city", p.City}, {"region", p.Region},
		{"postal_code", p.PostalCode}, {"country", p.Country},
	} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	return missing
}
