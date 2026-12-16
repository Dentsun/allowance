//go:build integration

package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/purchasetest"
)

// B25 on the pages: the owner answers a waiting purchase through the same API routes the REST clients use.

// confirmingAgent signs an owner up, creates an agent through the pages and sets it to confirm every purchase through
// the rules form, so the form's own setting is what makes a purchase wait. It returns the owner's cookie and the agent.
func confirmingAgent(t *testing.T, r *rig, email string) (*http.Cookie, string) {
	t.Helper()
	cookie, id, _ := newAgent(t, r.site, email)
	rec := post(r.site, "/agents/"+id+"/rules", url.Values{"per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.test"}, "confirm": {"always"}, "idem": {"confirm-always-" + email}}, cookie)
	if !strings.Contains(rec.Body.String(), "Rules saved.") {
		t.Fatalf("rules = %d: %s", rec.Code, rec.Body)
	}
	return cookie, id
}

func (r *rig) waiting(t *testing.T, agent string) uuid.UUID {
	t.Helper()
	return purchasetest.Waiting(t, r.pool, clock.System{}, fixedBalance(12_500_000), uuid.MustParse(agent))
}

func (r *rig) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s *string
	if err := r.pool.QueryRow(context.Background(), query, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return "<null>"
	}
	return *s
}

func TestAgentPage_B25_WaitingPurchaseShowsOnThePage(t *testing.T) {
	r := newRig(t, 4)
	cookie, id := confirmingAgent(t, r, "panel@example.com")
	pid := r.waiting(t, id)
	body := get(r.site, "/agents/"+id, cookie).Body.String()
	for _, want := range []string{"Waiting for your confirmation", "seller.test", "/agents/" + id + "/purchases/" + pid.String() + "/confirm", "/agents/" + id + "/purchases/" + pid.String() + "/reject", "minutes left"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(body, "sealed-state-marker") {
		t.Error("the sealed resume state is on the page")
	}
}

func TestAgentPage_B25_ConfirmAndReject_DuplicateAndConcurrent(t *testing.T) {
	t.Run("confirm starts one payment", func(t *testing.T) {
		r := newRig(t, 2)
		cookie, id := confirmingAgent(t, r, "confirm-dup@example.com")
		pid := r.waiting(t, id)
		twice, burst := submitTwiceAndTwentyAtOnce(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"confirm-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Confirmed.") {
				t.Fatalf("submit %d = %d, want the page saying Confirmed.: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := r.started.Load(); n != 1 {
			t.Errorf("%d payments started, want 1", n)
		}
		if got := r.text(t, "select status || ' ' || (confirmed_at is not null)::text from purchases where id = $1", pid); got != "reserved true" {
			t.Errorf("purchase = %s, want reserved and confirmed", got)
		}
		again := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"a-new-form"}}, cookie)
		if !strings.Contains(again.Body.String(), "no longer waiting") || r.started.Load() != 1 {
			t.Errorf("a second confirm with a new key: %d payments, %s", r.started.Load(), again.Body)
		}
	})

	t.Run("twenty forms with their own keys make one winner", func(t *testing.T) {
		r := newRig(t, 2)
		cookie, id := confirmingAgent(t, r, "confirm-race@example.com")
		pid := r.waiting(t, id)
		recs := make([]*httptest.ResponseRecorder, 20)
		done := make(chan int)
		for i := range recs {
			go func() {
				recs[i] = post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"race-" + uuid.NewString()}}, cookie)
				done <- i
			}()
		}
		for range recs {
			<-done
		}
		won := 0
		for _, rec := range recs {
			switch {
			case strings.Contains(rec.Body.String(), "Confirmed."):
				won++
			case !strings.Contains(rec.Body.String(), "no longer waiting"):
				t.Errorf("%d: neither a win nor the refusal sentence: %s", rec.Code, rec.Body)
			}
		}
		if won != 1 || r.started.Load() != 1 {
			t.Errorf("%d winners and %d payments, want 1 and 1", won, r.started.Load())
		}
	})

	t.Run("reject declines once and releases the reservation", func(t *testing.T) {
		r := newRig(t, 2)
		cookie, id := confirmingAgent(t, r, "reject-dup@example.com")
		pid := r.waiting(t, id)
		twice, burst := submitTwiceAndTwentyAtOnce(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/reject", url.Values{"idem": {"reject-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rejected.") {
				t.Fatalf("submit %d = %d, want the page saying Rejected.: %s", i+1, rec.Code, rec.Body)
			}
		}
		if got := r.text(t, "select status || ' ' || reason from purchases where id = $1", pid); got != "declined confirmation_rejected" {
			t.Errorf("purchase = %s", got)
		}
		if got := r.text(t, "select status from reservations where purchase_id = $1", pid); got != "released" {
			t.Errorf("reservation = %s, want released", got)
		}
		if n := r.count("events where type = 'purchase.declined'"); n != 1 {
			t.Errorf("%d declined events, want 1", n)
		}
		if r.started.Load() != 0 {
			t.Error("a reject started a payment")
		}
	})

	t.Run("another owner's form is a 404 and changes nothing", func(t *testing.T) {
		r := newRig(t, 4)
		_, id := confirmingAgent(t, r, "owner-b25@example.com")
		pid := r.waiting(t, id)
		other := signUp(t, r.site, "other-b25@example.com")
		for _, verb := range []string{"confirm", "reject"} {
			if rec := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/"+verb, url.Values{"idem": {"x-" + verb}}, other); rec.Code != http.StatusNotFound {
				t.Errorf("%s as another owner = %d, want 404", verb, rec.Code)
			}
		}
		if got := r.text(t, "select status from purchases where id = $1", pid); got != "awaiting_confirmation" || r.started.Load() != 0 {
			t.Errorf("purchase %s, %d payments started", got, r.started.Load())
		}
	})
}

func TestAgentPage_B25_RefusalsReadAsSentences_RealAPI(t *testing.T) {
	r := newRig(t, 4)
	cookie, id := confirmingAgent(t, r, "refuse@example.com")

	pid := r.waiting(t, id)
	post(r.site, "/agents/"+id+"/freeze", url.Values{"frozen": {"true"}, "idem": {"freeze-it"}}, cookie)
	frozen := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"c-frozen"}}, cookie).Body.String()
	if !strings.Contains(frozen, "frozen, closed or expired") || r.started.Load() != 0 {
		t.Errorf("a frozen agent: %d payments, %s", r.started.Load(), frozen)
	}
	post(r.site, "/agents/"+id+"/freeze", url.Values{"frozen": {"false"}, "idem": {"unfreeze-it"}}, cookie)

	if _, err := r.pool.Exec(context.Background(), "update purchases set confirm_by = now() - interval '1 minute' where id = $1", pid); err != nil {
		t.Fatal(err)
	}
	late := post(r.site, "/agents/"+id+"/purchases/"+pid.String()+"/confirm", url.Values{"idem": {"c-late"}}, cookie).Body.String()
	if !strings.Contains(late, "no longer waiting") || strings.Contains(late, "purchase_not_waiting") || r.started.Load() != 0 {
		t.Errorf("a wait past its deadline: %d payments, %s", r.started.Load(), late)
	}
}

func TestAgentPage_B25_RulesFormSetsConfirm_Stored(t *testing.T) {
	r := newRig(t, 4)
	cookie, id, _ := newAgent(t, r.site, "rules-confirm@example.com")
	save := func(key string, confirm url.Values) string {
		form := url.Values{"per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.example"}, "idem": {key}}
		for k, v := range confirm {
			form[k] = v
		}
		return post(r.site, "/agents/"+id+"/rules", form, cookie).Body.String()
	}
	stored := func() string {
		return r.text(t, "select coalesce(confirm_above_micro::text, 'null') || ' v' || version::text from rules where agent_id = $1 order by version desc limit 1", id)
	}
	if got := stored(); got != "null v1" {
		t.Fatalf("a new agent stores %s", got)
	}
	// The confirm setting is its own statement: changing it leaves the rules version where the issuer saw it.
	for _, tc := range []struct {
		confirm url.Values
		want    string
	}{
		{url.Values{"confirm": {"always"}}, "0 v1"},
		{url.Values{"confirm": {"above"}, "confirm_above": {"5.00"}}, "5000000 v1"},
		{url.Values{"confirm": {"never"}}, "null v1"},
	} {
		if body := save("save-"+strings.Fields(tc.want)[0], tc.confirm); !strings.Contains(body, "Rules saved.") {
			t.Fatalf("%v: %s", tc.confirm, body)
		}
		if got := stored(); got != tc.want {
			t.Errorf("%v stored %s, want %s", tc.confirm, got, tc.want)
		}
	}
	body := save("save-bad", url.Values{"confirm": {"above"}, "confirm_above": {""}})
	if !strings.Contains(body, "The rules were not saved.") || strings.Contains(body, "Rules saved.") || stored() != "null v1" {
		t.Errorf("above with no amount: stored %s: %s", stored(), body)
	}
}

func TestCreateAgent_B25_ConfirmFromTheForm(t *testing.T) {
	r := newRig(t, 4)
	cookie := signUp(t, r.site, "create-confirm@example.com")
	create := func(name string, confirm url.Values) *httptest.ResponseRecorder {
		form := url.Values{"name": {name}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.example"}, "idem": {"create-" + name}}
		for k, v := range confirm {
			form[k] = v
		}
		return post(r.site, "/agents", form, cookie)
	}
	stored := func(name string) string {
		return r.text(t, "select r.confirm_above_micro::text from rules r join agents a on a.id = r.agent_id where a.name = $1", name)
	}
	for _, tc := range []struct {
		name    string
		confirm url.Values
		want    string
	}{
		{"always-agent", url.Values{"confirm": {"always"}}, "0"},
		{"above-agent", url.Values{"confirm": {"above"}, "confirm_above": {"3.00"}}, "3000000"},
		{"never-agent", url.Values{"confirm": {"never"}}, "<null>"},
		{"default-agent", nil, "<null>"}, // no real money on this gateway
	} {
		if rec := create(tc.name, tc.confirm); !agentKeyPattern.MatchString(rec.Body.String()) {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		if got := stored(tc.name); got != tc.want {
			t.Errorf("%s stores %s, want %s", tc.name, got, tc.want)
		}
	}
	bad := create("bad-agent", url.Values{"confirm": {"above"}})
	if !strings.Contains(bad.Body.String(), "The agent was not created.") || r.count("agents where name = 'bad-agent'") != 0 {
		t.Errorf("above with no amount: %s", bad.Body)
	}
	if !strings.Contains(bad.Body.String(), `<option value="above" selected>`) {
		t.Error("a refused form should keep the confirm setting the owner chose")
	}
}

// With real money on, a create form posted without a confirm field gets the API's default, confirm always. The page's
// own preselected option is checked by TestAgentPage_B25_CreateFormDefaultsFollowRealMoney.
func TestCreateAgent_B25_FormDefaultsToAlwaysUnderRealMoney(t *testing.T) {
	r := newRigWith(t, 4, []string{"wallet"})
	cookie := signUp(t, r.site, "real-money@example.com")
	form := url.Values{"name": {"real-agent"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.example"}, "idem": {"create-real"}}
	if rec := post(r.site, "/agents", form, cookie); !agentKeyPattern.MatchString(rec.Body.String()) {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body)
	}
	if got := r.text(t, "select r.confirm_above_micro::text from rules r join agents a on a.id = r.agent_id where a.name = $1", "real-agent"); got != "0" {
		t.Errorf("the agent made from the form stores %s, want 0 (always)", got)
	}
}

func TestAgentPage_B25_ConfirmFormRefusesAnotherAgentsPurchase(t *testing.T) {
	r := newRig(t, 4)
	cookie, id := confirmingAgent(t, r, "mismatch@example.com")
	post(r.site, "/agents", url.Values{"name": {"second agent"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "idem": {"create-second"}}, cookie)
	other := ""
	for _, m := range agentLink.FindAllStringSubmatch(get(r.site, "/agents", cookie).Body.String(), -1) {
		if m[1] != id {
			other = m[1]
		}
	}
	if other == "" {
		t.Fatal("no second agent on the list")
	}
	pid := r.waiting(t, id)
	for name, path := range map[string]string{
		"another agent of the same owner": "/agents/" + other + "/purchases/" + pid.String(),
		"an agent that does not exist":    "/agents/" + uuid.NewString() + "/purchases/" + pid.String(),
	} {
		for _, verb := range []string{"confirm", "reject"} {
			rec := post(r.site, path+"/"+verb, url.Values{"idem": {"mm-" + verb + "-" + uuid.NewString()}}, cookie)
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Confirmed.") || strings.Contains(rec.Body.String(), "Rejected.") {
				t.Errorf("%s, %s = %d: %s", name, verb, rec.Code, rec.Body)
			}
		}
	}
	if got := r.text(t, "select status from purchases where id = $1", pid); got != "awaiting_confirmation" || r.started.Load() != 0 {
		t.Errorf("purchase %s, %d payments started, want it still waiting", got, r.started.Load())
	}
}

// The panel reads the waiting purchases by status, so a rule decline newer than a waiting purchase (declines count
// toward any newest-N window) cannot push it off the page while it still holds its reservation.
func TestAgentPage_B25_WaitingPanelShowsAPurchaseOlderThanTheNewest100(t *testing.T) {
	r := newRig(t, 4)
	cookie, id := confirmingAgent(t, r, "older@example.com")
	pid := r.waiting(t, id)
	if _, err := r.pool.Exec(context.Background(),
		`insert into purchases (agent_id, seller_host, rail, source, dedupe_key, amount_micro, currency, status, reason)
		 select $1, 'seller.test', 'x402', 'wallet', 'newer-' || n, 1500000, 'USDC', 'declined', 'limit_exceeded' from generate_series(1, 120) n`, uuid.MustParse(id)); err != nil {
		t.Fatal(err)
	}
	body := get(r.site, "/agents/"+id, cookie).Body.String()
	for _, want := range []string{"Waiting for your confirmation", "/agents/" + id + "/purchases/" + pid.String() + "/confirm", "/agents/" + id + "/purchases/" + pid.String() + "/reject"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q, though the purchase is still waiting", want)
		}
	}
}
