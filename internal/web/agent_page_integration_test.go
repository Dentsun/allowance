//go:build integration

package web_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/db"
)

var agentLink = regexp.MustCompile(`/agents/([0-9a-f-]{36})"`)

func get(h http.Handler, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// newAgent signs an owner up, creates an agent through the page and returns the owner's cookie, the agent's ID and the
// key the create reply showed.
func newAgent(t *testing.T, h http.Handler, email string) (*http.Cookie, string, string) {
	t.Helper()
	cookie := signUp(t, h, email)
	created := post(h, "/agents", url.Values{"name": {"page agent"}, "per_purchase": {"1.50"}, "daily": {"10.00"}, "sellers": {"seller.example"}, "idem": {"create-" + email}}, cookie)
	key := agentKeyPattern.FindString(created.Body.String())
	m := agentLink.FindStringSubmatch(get(h, "/agents", cookie).Body.String())
	if key == "" || m == nil {
		t.Fatalf("create = %d: no key or no link to the agent: %s", created.Code, created.Body)
	}
	return cookie, m[1], key
}

func TestAgentPage_OtherOwner404(t *testing.T) {
	h, count := newSite(t, 4)
	_, id, _ := newAgent(t, h, "owner@example.com")
	other := signUp(t, h, "other@example.com")

	if rec := get(h, "/agents/"+id, other); rec.Code != http.StatusNotFound {
		t.Errorf("another owner's agent page = %d, want 404", rec.Code)
	}
	if rec := get(h, "/agents/"+id+"/activity/stream", other); rec.Code != http.StatusNotFound {
		t.Errorf("another owner's stream = %d, want 404", rec.Code)
	}
	for _, path := range []string{"/freeze", "/rotate", "/rules", "/close", "/tasks", "/tasks/0190a000-0000-7000-8000-0000000000a1/stop"} {
		form := url.Values{"frozen": {"true"}, "prompt": {"steal"}, "per_purchase": {"99"}, "daily": {"99"}, "idem": {"other" + path}}
		if rec := post(h, "/agents/"+id+path, form, other); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s as another owner = %d, want 404", path, rec.Code)
		}
	}
	if n := count("tasks"); n != 0 {
		t.Errorf("%d tasks, want none from another owner", n)
	}
	if n := count("agents where status <> 'active'"); n != 0 {
		t.Errorf("%d agents changed by another owner", n)
	}
}

// linkCard connects the agent to the fake issuer with an opening allocation and returns the card's full number.
func linkCard(t *testing.T, r *rig, cookie *http.Cookie, agent string) string {
	t.Helper()
	api := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+cookie.Value)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		r.api.ServeHTTP(rec, req)
		return rec
	}
	conn := r.issuer.Connect(100_000_000)
	pair := `{"client_id":"` + conn.ClientID + `","client_secret":"` + conn.Secret + `"}`
	if rec := api(http.MethodPut, "/v1/issuer-connections/drizzle", "link-"+agent, pair); rec.Code != http.StatusOK {
		t.Fatalf("link issuer = %d %s", rec.Code, rec.Body)
	}
	if rec := api(http.MethodPost, "/v1/agents/"+agent+"/issuer", "connect-"+agent, `{"opening_allocation":"5.00"}`); rec.Code != http.StatusCreated {
		t.Fatalf("connect agent = %d %s", rec.Code, rec.Body)
	}
	id, err := uuid.Parse(agent)
	if err != nil {
		t.Fatal(err)
	}
	link, err := db.New(r.pool).GetAgentIssuerLink(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	pan, err := r.links.OpenCard(link)
	if err != nil || len(pan) < 13 {
		t.Fatalf("open card: %q %v", pan, err)
	}
	return pan
}

var walletAddress = regexp.MustCompile(`0x[0-9a-fA-F]{40}`)

func TestAgentPage_NoKeyOrCardInHTML(t *testing.T) {
	r := newRig(t, 4)
	h := r.site
	cookie, id, created := newAgent(t, h, "secrets@example.com")
	pan := linkCard(t, r, cookie, id)
	rotated := post(h, "/agents/"+id+"/rotate", url.Values{"idem": {"rotate-1"}}, cookie)
	newKey := agentKeyPattern.FindString(rotated.Body.String())
	if newKey == "" || newKey == created {
		t.Fatalf("rotate = %d: the reply should show a new key once", rotated.Code)
	}
	post(h, "/agents/"+id+"/tasks", url.Values{"prompt": {"buy something"}, "idem": {"task-1"}}, cookie)

	page := get(h, "/agents/"+id, cookie).Body.String()
	if !strings.Contains(page, "buy something") || !strings.Contains(page, "12.50 USDC") {
		t.Fatalf("the page did not render the task and the balance: %s", page)
	}
	if k := agentKeyPattern.FindString(page); k != "" {
		t.Errorf("an agent key is on the detail page: %s", k)
	}
	if !strings.Contains(page, `<span class="t-figure-lg">$5.00</span>`) {
		t.Fatalf("the page did not render the linked card: %s", page)
	}
	if !strings.Contains(page, "•••• "+pan[len(pan)-4:]) {
		t.Errorf("the page does not show the card's last four")
	}
	spaced := pan[:4] + " " + pan[4:8] + " " + pan[8:12] + " " + pan[12:]
	for _, shape := range []string{pan, spaced, strings.ReplaceAll(spaced, " ", "-")} {
		if strings.Contains(page, shape) {
			t.Errorf("the card number %q is on the detail page", shape)
		}
	}
	// The wallet address holds long digit runs by chance, so it is taken out before looking for any card-shaped run.
	if run := regexp.MustCompile(`\b\d{13,19}\b`).FindString(walletAddress.ReplaceAllString(page, "")); run != "" {
		t.Errorf("a card-number-shaped digit run is on the detail page: %s", run)
	}
}

func TestAgentPage_GiveTask_Duplicate(t *testing.T) {
	h, count := newSite(t, 4)
	cookie, id, _ := newAgent(t, h, "dup@example.com")
	form := url.Values{"prompt": {"do it once"}, "brain": {"script"}, "idem": {"same-task-form"}}

	first, second := post(h, "/agents/"+id+"/tasks", form, cookie), post(h, "/agents/"+id+"/tasks", form, cookie)
	for i, rec := range []*httptest.ResponseRecorder{first, second} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Task queued") {
			t.Errorf("submit %d = %d, want the page with the task queued: %s", i+1, rec.Code, rec.Body)
		}
	}
	if n := count("tasks"); n != 1 {
		t.Errorf("%d tasks after a repeated form, want 1", n)
	}
}

func TestAgentPage_GiveTask_Concurrent(t *testing.T) {
	h, count := newSite(t, 2)
	cookie, id, _ := newAgent(t, h, "burst-task@example.com")
	form := url.Values{"prompt": {"twenty at once"}, "idem": {"burst-task-form"}}
	recs := make([]*httptest.ResponseRecorder, 20)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Add(1)
		go func() { defer wg.Done(); recs[i] = post(h, "/agents/"+id+"/tasks", form, cookie) }()
	}
	wg.Wait()
	for i, rec := range recs {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Task queued") {
			t.Errorf("submit %d = %d, want the page with the task queued: %s", i+1, rec.Code, rec.Body)
		}
	}
	if n := count("tasks"); n != 1 {
		t.Errorf("%d tasks, want 1", n)
	}
}

func TestAgentPage_TaskOpen_SecondTaskRefused(t *testing.T) {
	h, count := newSite(t, 4)
	cookie, id, _ := newAgent(t, h, "busy@example.com")
	post(h, "/agents/"+id+"/tasks", url.Values{"prompt": {"first"}, "idem": {"t1"}}, cookie)
	rec := post(h, "/agents/"+id+"/tasks", url.Values{"prompt": {"second"}, "idem": {"t2"}}, cookie)
	if !strings.Contains(rec.Body.String(), "already has an open task") || count("tasks") != 1 {
		t.Errorf("a second task for a busy agent: %d tasks: %s", count("tasks"), rec.Body)
	}
}

// The page's stream route carries the real API's events to a browser that can only send a cookie.
func TestAgentPage_Stream_ShowsATaskAsItIsQueued(t *testing.T) {
	h, _ := newSite(t, 4)
	cookie, id, _ := newAgent(t, h, "stream@example.com")
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/agents/"+id+"/activity/stream?after=00000000-0000-0000-0000-000000000000", nil)
	req.AddCookie(cookie)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	post(h, "/agents/"+id+"/tasks", url.Values{"prompt": {"watch me"}, "idem": {"stream-task"}}, cookie)
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), `"kind":"task"`) {
			return
		}
	}
	t.Fatalf("no task event came through the page's stream: %v", sc.Err())
}

var stopLink = regexp.MustCompile(`/tasks/([0-9a-f-]{36})/stop`)

// submitTwiceAndTwentyAtOnce runs one form of the agent page the way a double click and a retry storm would: the same
// form (the same Idempotency-Key) twice, and then twenty at once on a two-connection pool, and returns every reply.
func submitTwiceAndTwentyAtOnce(h http.Handler, path string, form url.Values, cookie *http.Cookie) (twice, burst []*httptest.ResponseRecorder) {
	twice = []*httptest.ResponseRecorder{post(h, path, form, cookie), post(h, path, form, cookie)}
	burst = make([]*httptest.ResponseRecorder, 20)
	var wg sync.WaitGroup
	for i := range burst {
		wg.Add(1)
		go func() { defer wg.Done(); burst[i] = post(h, path, form, cookie) }()
	}
	wg.Wait()
	return twice, burst
}

func TestAgentPage_OtherForms_DuplicateAndConcurrent(t *testing.T) {
	t.Run("rotate shows one key and makes one", func(t *testing.T) {
		h, count := newSite(t, 2)
		cookie, id, created := newAgent(t, h, "rotate-dup@example.com")
		twice, burst := submitTwiceAndTwentyAtOnce(h, "/agents/"+id+"/rotate", url.Values{"idem": {"rotate-form"}}, cookie)
		key := agentKeyPattern.FindString(twice[0].Body.String())
		for i, rec := range append(twice, burst...) {
			if got := agentKeyPattern.FindString(rec.Body.String()); rec.Code != http.StatusOK || got != key || got == "" || got == created {
				t.Fatalf("submit %d = %d showed %q, want every one to show the one new key %q", i+1, rec.Code, got, key)
			}
		}
		if n := count("agents where key_prefix = '" + key[:8] + "'"); n != 1 {
			t.Errorf("%d agents hold the key prefix %s, want the shown key to be the stored one", n, key[:8])
		}
	})

	t.Run("rules save once", func(t *testing.T) {
		h, count := newSite(t, 2)
		cookie, id, _ := newAgent(t, h, "rules-dup@example.com")
		form := url.Values{"per_purchase": {"2.00"}, "daily": {"20.00"}, "sellers": {"a.example"}, "idem": {"rules-form"}}
		twice, burst := submitTwiceAndTwentyAtOnce(h, "/agents/"+id+"/rules", form, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rules saved.") {
				t.Fatalf("submit %d = %d, want Rules saved: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := count("rules where version = 2 and per_purchase_micro = 2000000"); n != 1 {
			t.Errorf("rules at version 2: %d, want the version to rise once", n)
		}
	})

	t.Run("freeze applies once", func(t *testing.T) {
		h, count := newSite(t, 2)
		cookie, id, _ := newAgent(t, h, "freeze-dup@example.com")
		twice, burst := submitTwiceAndTwentyAtOnce(h, "/agents/"+id+"/freeze", url.Values{"frozen": {"true"}, "idem": {"freeze-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Agent frozen.") {
				t.Fatalf("submit %d = %d, want Agent frozen: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := count("agents where status = 'frozen'"); n != 1 {
			t.Errorf("%d frozen agents, want 1", n)
		}
	})

	t.Run("close applies once", func(t *testing.T) {
		h, count := newSite(t, 2)
		cookie, id, _ := newAgent(t, h, "close-dup@example.com")
		twice, burst := submitTwiceAndTwentyAtOnce(h, "/agents/"+id+"/close", url.Values{"idem": {"close-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Agent closed.") {
				t.Fatalf("submit %d = %d, want Agent closed: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := count("agents where status = 'closed'"); n != 1 {
			t.Errorf("%d closed agents, want 1", n)
		}
	})

	t.Run("stop ends the task once", func(t *testing.T) {
		h, count := newSite(t, 2)
		cookie, id, _ := newAgent(t, h, "stop-dup@example.com")
		post(h, "/agents/"+id+"/tasks", url.Values{"prompt": {"stop me"}, "idem": {"stop-task"}}, cookie)
		m := stopLink.FindStringSubmatch(get(h, "/agents/"+id, cookie).Body.String())
		if m == nil {
			t.Fatal("the page has no stop button for the open task")
		}
		twice, burst := submitTwiceAndTwentyAtOnce(h, "/agents/"+id+"/tasks/"+m[1]+"/stop", url.Values{"idem": {"stop-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Task stopped.") {
				t.Fatalf("submit %d = %d, want Task stopped: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := count("tasks where status = 'stopped'"); n != 1 {
			t.Errorf("%d stopped tasks, want 1", n)
		}
		if n := count("activity where kind = 'task'"); n != 2 {
			t.Errorf("%d task events, want the creation and one stop", n)
		}
	})
}
