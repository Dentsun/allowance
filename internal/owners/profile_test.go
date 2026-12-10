package owners_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/owners"
)

func fullProfile() owners.Profile {
	return owners.Profile{
		Name: "Ada Lovelace", Email: "ada@example.com", Phone: "+15551234567", LineOne: "1 Test Street", LineTwo: "Apt 2",
		City: "Springfield", Region: "OR", PostalCode: "97477", Country: "US",
	}
}

func TestProfile_Clean_Table(t *testing.T) {
	t.Run("trims, upper-cases the country and lowercases the email", func(t *testing.T) {
		in := owners.Profile{Name: "  Ada  ", Email: " Ada@Example.COM ", Country: " us ", City: "\tSpringfield\n"}
		got, err := in.Clean()
		if err != nil {
			t.Fatal(err)
		}
		want := owners.Profile{Name: "Ada", Email: "ada@example.com", Country: "US", City: "Springfield"}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
	t.Run("accepts empty fields", func(t *testing.T) {
		got, err := owners.Profile{}.Clean()
		if err != nil || got != (owners.Profile{}) {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
	t.Run("keeps a full profile", func(t *testing.T) {
		got, err := fullProfile().Clean()
		if err != nil || got != fullProfile() {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	long := strings.Repeat("é", 101)
	bad := []struct {
		name  string
		edit  func(*owners.Profile)
		field string
	}{
		{"three-letter country", func(p *owners.Profile) { p.Country = "USA" }, "country"},
		{"country with a digit", func(p *owners.Profile) { p.Country = "U1" }, "country"},
		{"101-rune name", func(p *owners.Profile) { p.Name = long }, "name"},
		{"101-rune line one", func(p *owners.Profile) { p.LineOne = long }, "line_one"},
		{"101-rune line two", func(p *owners.Profile) { p.LineTwo = long }, "line_two"},
		{"101-rune city", func(p *owners.Profile) { p.City = long }, "city"},
		{"101-rune region", func(p *owners.Profile) { p.Region = long }, "region"},
		{"21-character postal code", func(p *owners.Profile) { p.PostalCode = strings.Repeat("9", 21) }, "postal_code"},
		{"33-character phone", func(p *owners.Profile) { p.Phone = strings.Repeat("5", 33) }, "phone"},
		{"bad email", func(p *owners.Profile) { p.Email = "not-an-email" }, "email"},
		{"control character", func(p *owners.Profile) { p.LineOne = "1 Test\x07Street" }, "line_one"},
		{"invalid UTF-8", func(p *owners.Profile) { p.City = "Spring\xfffield" }, "city"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			p := fullProfile()
			tc.edit(&p)
			_, err := p.Clean()
			var pe *owners.ProfileError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a *ProfileError", err)
			}
			if pe.Field != tc.field || pe.Message == "" {
				t.Fatalf("field %q message %q, want field %q and a sentence", pe.Field, pe.Message, tc.field)
			}
		})
	}
	t.Run("100 runes is the limit", func(t *testing.T) {
		p := fullProfile()
		p.LineOne = strings.Repeat("é", 100)
		if _, err := p.Clean(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestProfile_Missing_OrderAndOptionalFields(t *testing.T) {
	want := []string{"name", "email", "line_one", "city", "region", "postal_code", "country"}
	if got := (owners.Profile{}).Missing(); !slices.Equal(got, want) {
		t.Fatalf("empty profile misses %v, want %v", got, want)
	}
	p := fullProfile()
	p.Phone, p.LineTwo = "", ""
	if got := p.Missing(); len(got) != 0 {
		t.Fatalf("complete profile misses %v", got)
	}
	p.City, p.Country = "", ""
	if got := p.Missing(); !slices.Equal(got, []string{"city", "country"}) {
		t.Fatalf("misses %v, want [city country]", got)
	}
}
