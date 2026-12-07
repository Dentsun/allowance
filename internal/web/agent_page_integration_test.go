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
	for _, path := range []string{"/freeze", "/rotate", "/rules", "/tasks", "/tasks/0190a000-0000-7000-8000-0000000000a1/stop"} {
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

func TestAgentPage_NoKeyOrCardInHTML(t *testing.T) {
	h, _ := newSite(t, 4)
	cookie, id, created := newAgent(t, h, "secrets@example.com")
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
	if run := regexp.MustCompile(`\d{13,19}`).FindString(page); run != "" {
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
