package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// B26: the webhook sender refuses internal addresses at connect time, outside a local environment.
func TestDeliver_B26_RefusesPrivateAddressesOutsideLocal(t *testing.T) {
	refused := []string{
		"10.1.2.3:443", "172.16.0.1:443", "192.168.1.1:443", "127.0.0.1:443", "169.254.169.254:80", "100.64.0.1:443", "100.127.255.254:443",
		"0.0.0.0:80", "0.1.2.3:80", "224.0.0.1:80", "255.255.255.255:80", "[::1]:443", "[::]:443", "[fe80::1]:443", "[fc00::1]:443", "[ff02::1]:443",
		"[::ffff:127.0.0.1]:443", "[::ffff:10.0.0.1]:443", "[::ffff:169.254.169.254]:80", "[64:ff9b::a00:1]:443", "[2002:a00:1::]:443",
		"[fec0::1]:443", "[::102:304]:443", "[64:ff9b:1::1]:443", "[2001::1]:443", "198.18.0.1:80", "198.19.255.255:80", "240.0.0.1:80", "192.0.0.1:80",
		"not an address", "",
	}
	for _, addr := range refused {
		if err := guard("tcp", addr, nil); err == nil {
			t.Errorf("guard allowed %q", addr)
		}
	}
	for _, addr := range []string{"93.184.216.34:443", "8.8.8.8:80", "[2606:4700:4700::1111]:443", "[::ffff:8.8.8.8]:443"} {
		if err := guard("tcp", addr, nil); err != nil {
			t.Errorf("guard refused the public address %q: %v", addr, err)
		}
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	for _, url := range []string{srv.URL, "http://localhost:" + port, "http://[::ffff:127.0.0.1]:" + port} {
		resp, err := NewClient(false).Post(url, "application/json", strings.NewReader("{}"))
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("a non-local client reached %s", url)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the receiver saw %d requests from a client that must not reach it", hits.Load())
	}
	resp, err := NewClient(true).Post(srv.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("a local client could not reach the local receiver: %v", err)
	}
	_ = resp.Body.Close()
}

func TestDeliver_B26_ClientFollowsNoRedirectAndTimesOut(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	c := NewClient(true)
	resp, err := c.Post(redirector.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect || hits.Load() != 0 {
		t.Fatalf("status %d, %d hits on the redirect target; a redirect must be returned, not followed", resp.StatusCode, hits.Load())
	}
	if c.Timeout != 10*time.Second {
		t.Errorf("timeout = %v, want 10s", c.Timeout)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Error("the client's transport must be a plain http.Transport with no proxy")
	}
}

var signatureShape = regexp.MustCompile(`^t=(\d+),v1=([0-9a-f]{64})$`)

func TestSign_B26_IsHMACOfTimestampDotBody(t *testing.T) {
	secret, body := []byte("whsec_test"), []byte(`{"id":"e"}`)
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	got := Sign(secret, at, body)
	m := signatureShape.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("signature %q has the wrong shape", got)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strconv.FormatInt(at.Unix(), 10) + "." + string(body)))
	if m[1] != strconv.FormatInt(at.Unix(), 10) || m[2] != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature = %q", got)
	}
	if Sign(secret, at.Add(time.Second), body) == got || Sign(secret, at, []byte(`{"id":"f"}`)) == got {
		t.Error("the signature does not depend on the time and the body")
	}
}

func TestNewSecret_B26_Shape(t *testing.T) {
	shape := regexp.MustCompile(`^whsec_[0-9A-Za-z]{43}$`)
	a, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewSecret()
	if !shape.MatchString(a) || a == b {
		t.Fatalf("secrets %q and %q: want whsec_ and 43 base 62 characters, never the same twice", a, b)
	}
}

func TestValidateURL_B26(t *testing.T) {
	for _, tc := range []struct {
		url       string
		allowHTTP bool
		ok        bool
	}{
		{"https://example.com/hook", false, true},
		{"https://example.com:8443/a/b?c=d", false, true},
		{"https://203.0.113.5/hook", false, true},
		{"http://example.com/hook", false, false},
		{"http://host.docker.internal:9000/hook", true, true},
		{"https://host.docker.internal:9000/hook", true, true},
		{"ftp://example.com/hook", true, false},
		{"//example.com/hook", false, false},
		{"https:///hook", false, false},
		{"https://user@example.com/hook", false, false},
		{"https://user:pass@example.com/hook", false, false},
		{"https://example.com/hook#frag", false, false},
		{"https://example.com/hook#", false, false},
		{"", false, false},
		{"example.com/hook", false, false},
		{"https://exa mple.com/hook", false, false},
		{" https://example.com/hook", false, false},
		{"https://example.com/" + strings.Repeat("a", 2100), false, false},
		{"https://example.com/\x00", false, false},
	} {
		if err := ValidateURL(tc.url, tc.allowHTTP); (err == nil) != tc.ok {
			t.Errorf("ValidateURL(%.50q, http %v) = %v, want ok %v", tc.url, tc.allowHTTP, err, tc.ok)
		}
	}
}
