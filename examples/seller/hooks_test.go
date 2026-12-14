package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHooks_LogEachDeliveryWithItsHeadersAndBody(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	body := `{"id":"evt_1","type":"purchase.approved","data":{"purchase":{"id":"p1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/hooks/b26", strings.NewReader(body))
	req.Header.Set("Allowance-Signature", "t=1700000000,v1=abc")
	req.Header.Set("Allowance-Event-Id", "evt_1")
	req.Header.Set("Allowance-Event-Type", "purchase.approved")
	req.Header.Set("Authorization", "Bearer must-not-be-logged")
	rec := httptest.NewRecorder()
	newSeller(testConfig(), &fakeSettler{}).handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: a receiver answers 2xx or the gateway retries", rec.Code)
	}

	var line map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &line); err != nil {
		t.Fatalf("log %q: %v", logs.String(), err)
	}
	want := map[string]string{"msg": "webhook delivery", "hook": "b26", "signature": "t=1700000000,v1=abc", "event_id": "evt_1", "event_type": "purchase.approved", "body": body}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("log %s = %q, want %q", k, line[k], v)
		}
	}
	if strings.Contains(logs.String(), "must-not-be-logged") {
		t.Error("the log holds a header a receiver was not meant to keep")
	}
}

func TestHooks_OnlyPostAndBoundedBody(t *testing.T) {
	h := newSeller(testConfig(), &fakeSettler{}).handler()
	if rec := get(t, h, "/hooks/b26", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status %d, want 405", rec.Code)
	}
	big := httptest.NewRequest(http.MethodPost, "/hooks/b26", strings.NewReader(strings.Repeat("x", maxHookBody+1)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body status %d, want 413", rec.Code)
	}
}

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestHooks_AReadFailureIsABadRequestNotATooLargeBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/hooks/b26", brokenBody{})
	rec := httptest.NewRecorder()
	newSeller(testConfig(), &fakeSettler{}).handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status %d, want 400", rec.Code)
	}
}
