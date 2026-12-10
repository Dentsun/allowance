//go:build integration

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
)

var allRequired = []string{"name", "email", "line_one", "city", "region", "postal_code", "country"}

func profileJSON(p api.ProfileInput) string {
	b, _ := json.Marshal(p)
	return string(b)
}

func adaInput() api.ProfileInput {
	return api.ProfileInput{
		Name: "Ada Lovelace", Email: "ada@example.com", Phone: "+15551234567", LineOne: "1 Test Street", LineTwo: "Apt 2",
		City: "Springfield", Region: "OR", PostalCode: "97477", Country: "US",
	}
}

func (e *env) getProfile(token string) (int, api.Profile) {
	e.t.Helper()
	rec := e.call(http.MethodGet, "/v1/profile", token, "", "")
	var p api.Profile
	if rec.Code == http.StatusOK {
		decode(e.t, rec, &p)
	}
	return rec.Code, p
}

func (e *env) putProfile(token, key string, in api.ProfileInput) *httptest.ResponseRecorder {
	return e.call(http.MethodPut, "/v1/profile", token, key, profileJSON(in))
}

func TestProfile_GetWithNoneIsEmptyAndIncomplete(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("none@example.com")
	code, p := e.getProfile(token)
	if code != 200 || p.Complete || !slices.Equal(p.Missing, allRequired) || p.Name != "" || p.Country != "" {
		t.Fatalf("%d %+v", code, p)
	}
	if n := e.count("select count(*) from owner_profiles"); n != 0 {
		t.Fatalf("a read wrote %d rows", n)
	}
}

func TestProfile_PutCreatesThenUpdates(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("ada@example.com")
	in := adaInput()
	in.Email, in.Country = " ADA@Example.com ", "us"
	rec := e.putProfile(token, "k1", in)
	var p api.Profile
	decode(t, rec, &p)
	if rec.Code != 200 || !p.Complete || len(p.Missing) != 0 || p.Email != "ada@example.com" || p.Country != "US" || p.Name != "Ada Lovelace" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	in = adaInput()
	in.City, in.LineTwo = "Portland", ""
	rec = e.putProfile(token, "k2", in)
	decode(t, rec, &p)
	if rec.Code != 200 || p.City != "Portland" || p.LineTwo != "" || !p.Complete {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	if code, got := e.getProfile(token); code != 200 || !reflect.DeepEqual(got, p) {
		t.Fatalf("read back %d %+v, want %+v", code, got, p)
	}
	if n := e.count("select count(*) from owner_profiles"); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
}

func TestProfile_PutPartialIsStoredAndNamesMissing(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("part@example.com")
	rec := e.call(http.MethodPut, "/v1/profile", token, "k1", `{"name":"Ada","city":"Springfield"}`)
	var p api.Profile
	decode(t, rec, &p)
	want := []string{"email", "line_one", "region", "postal_code", "country"}
	if rec.Code != 200 || p.Complete || !slices.Equal(p.Missing, want) || p.Name != "Ada" || p.City != "Springfield" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if code, got := e.getProfile(token); code != 200 || got.City != "Springfield" || !slices.Equal(got.Missing, want) {
		t.Fatalf("read back %d %+v", code, got)
	}
}

func TestProfile_PutInvalidIs400AndStoresNothing(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("bad@example.com")
	valid := profileJSON(adaInput())
	table := map[string]string{
		"three-letter country": strings.Replace(valid, `"country":"US"`, `"country":"USA"`, 1),
		"bad email":            strings.Replace(valid, `"email":"ada@example.com"`, `"email":"nope"`, 1),
		"long postal code":     strings.Replace(valid, `"postal_code":"97477"`, `"postal_code":"`+strings.Repeat("9", 21)+`"`, 1),
		"long line one":        strings.Replace(valid, `"line_one":"1 Test Street"`, `"line_one":"`+strings.Repeat("a", 101)+`"`, 1),
		"control character":    strings.Replace(valid, `"city":"Springfield"`, `"city":"Spring\u0007field"`, 1),
		"unknown field":        strings.Replace(valid, `{`, `{"address":"x",`, 1),
		"number":               strings.Replace(valid, `"city":"Springfield"`, `"city":5`, 1),
		"not JSON":             `{`,
	}
	for name, body := range table {
		rec := e.call(http.MethodPut, "/v1/profile", token, uuid.NewString(), body)
		var got api.Error
		decode(t, rec, &got)
		if rec.Code != 400 || got.Reason != "invalid_request" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from owner_profiles"); n != 0 {
		t.Errorf("%d rows stored", n)
	}
}

func TestProfile_Put_Duplicate(t *testing.T) {
	e := newEnv(t)
	_, token := e.signUp("dup@example.com")
	first := e.putProfile(token, "K", adaInput())
	other := adaInput()
	other.City = "Portland"
	if rec := e.putProfile(token, "K2", other); rec.Code != 200 {
		t.Fatalf("second key: %d %s", rec.Code, rec.Body)
	}
	replay := e.putProfile(token, "K", adaInput())
	if first.Code != 200 || replay.Code != 200 || first.Body.String() != replay.Body.String() {
		t.Fatalf("first %d %s, replay %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	if _, got := e.getProfile(token); got.City != "Portland" {
		t.Fatalf("a replay applied again: city %q", got.City)
	}
	rec := e.putProfile(token, "K", other)
	var body api.Error
	decode(t, rec, &body)
	if rec.Code != 409 || body.Reason != "idempotency_conflict" {
		t.Fatalf("same key, another body: %d %s", rec.Code, rec.Body)
	}
}

func TestProfile_Put_Concurrent(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("conc@example.com")
	body := profileJSON(adaInput())
	before := e.count("select count(*) from idempotency")
	replies := burst(t, 20, func(_ int, ctx context.Context) *httptest.ResponseRecorder {
		return e.callCtx(ctx, http.MethodPut, "/v1/profile", token, "same", body)
	})
	for i, rec := range replies {
		if rec.Code != 200 || rec.Body.String() != replies[0].Body.String() {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if after := e.count("select count(*) from idempotency"); after-before != 1 {
		t.Errorf("%d new idempotency rows, want 1", after-before)
	}
	if n := e.count("select count(*) from owner_profiles"); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestProfile_Put_ConcurrentDifferentKeys_OneRowNo500(t *testing.T) {
	e := newLimitedEnv(t)
	_, token := e.signUp("race@example.com")
	replies := burst(t, 20, func(i int, ctx context.Context) *httptest.ResponseRecorder {
		in := adaInput()
		in.City = "City " + strconv.Itoa(i)
		return e.callCtx(ctx, http.MethodPut, "/v1/profile", token, "key-"+strconv.Itoa(i), profileJSON(in))
	})
	for i, rec := range replies {
		if rec.Code != 200 {
			t.Errorf("reply %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if n := e.count("select count(*) from owner_profiles"); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestProfile_AnotherOwnerSeesOnlyTheirOwn(t *testing.T) {
	e := newEnv(t)
	_, a := e.signUp("ann@example.com")
	_, b := e.signUp("ben@example.com")
	if rec := e.putProfile(a, "shared-key", adaInput()); rec.Code != 200 {
		t.Fatalf("a: %d %s", rec.Code, rec.Body)
	}
	if code, got := e.getProfile(b); code != 200 || got.Name != "" || got.Complete {
		t.Fatalf("b reads %d %+v, want an empty profile", code, got)
	}
	bin := adaInput()
	bin.Name, bin.Email = "Ben", "ben@example.com"
	if rec := e.putProfile(b, "shared-key", bin); rec.Code != 200 {
		t.Fatalf("b: %d %s", rec.Code, rec.Body)
	}
	if _, got := e.getProfile(a); got.Name != "Ada Lovelace" || got.Email != "ada@example.com" {
		t.Fatalf("a's profile changed: %+v", got)
	}
	if n := e.count("select count(*) from owner_profiles"); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
}

func TestProfile_NeedsAToken(t *testing.T) {
	e := newEnv(t)
	if rec := e.call(http.MethodGet, "/v1/profile", "", "", ""); rec.Code != 401 {
		t.Errorf("get: %d", rec.Code)
	}
	if rec := e.call(http.MethodPut, "/v1/profile", "", "k", profileJSON(adaInput())); rec.Code != 401 {
		t.Errorf("put: %d", rec.Code)
	}
	if n := e.count("select count(*) from owner_profiles"); n != 0 {
		t.Errorf("%d rows stored", n)
	}
}
