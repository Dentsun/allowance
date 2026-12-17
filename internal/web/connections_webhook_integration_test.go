//go:build integration

package web_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var webhookSecretPattern = regexp.MustCompile(`whsec_[0-9A-Za-z]{43}`)

const hookURL = "https://hooks.example/allowance"

func hookForm(idem, address string) url.Values { return url.Values{"url": {address}, "idem": {idem}} }

// Setting a webhook from the Connections page shows its secret once, on the page that answers the form; the page that
// lists the connections shows the address and when it was set, and never the secret.
func TestConnections_Webhook_SetShowsTheSecretOnce(t *testing.T) {
	r := newRig(t, 4)
	cookie := signUp(t, r.site, "hook-set@example.com")

	before := get(r.site, "/connections", cookie).Body.String()
	if !strings.Contains(before, "No webhook is set.") || !strings.Contains(before, `action="/connections/webhook"`) {
		t.Fatalf("a new owner's page should offer the form: %s", before)
	}
	rec := post(r.site, "/connections/webhook", hookForm("set-1", hookURL), cookie)
	secret := webhookSecretPattern.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || secret == "" || !strings.Contains(rec.Body.String(), hookURL) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("set = %d, want a page with the address and the secret, never cached: %s", rec.Code, rec.Body)
	}
	listed := get(r.site, "/connections", cookie).Body.String()
	if strings.Contains(listed, secret) || strings.Contains(listed, "whsec_") || !strings.Contains(listed, hookURL) || strings.Contains(listed, "No webhook is set.") || !strings.Contains(listed, "Remove") {
		t.Errorf("the page after the set should list the address, a Remove button and no secret: %s", listed)
	}
	if n := r.count("owner_webhooks where url = '" + hookURL + "'"); n != 1 {
		t.Errorf("%d webhooks stored, want 1", n)
	}

	// Setting again replaces the address with a new secret.
	again := post(r.site, "/connections/webhook", hookForm("set-2", "https://hooks.example/second"), cookie)
	if next := webhookSecretPattern.FindString(again.Body.String()); next == "" || next == secret {
		t.Errorf("a second set should show a new secret, got %q", next)
	}
	if n := r.count("owner_webhooks"); n != 1 {
		t.Errorf("%d webhooks stored after a replace, want 1", n)
	}
}

func TestConnections_Webhook_Remove(t *testing.T) {
	r := newRig(t, 4)
	cookie := signUp(t, r.site, "hook-remove@example.com")
	post(r.site, "/connections/webhook", hookForm("set", hookURL), cookie)

	rec := post(r.site, "/connections/webhook/delete", url.Values{"idem": {"remove-1"}}, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Webhook removed.") || strings.Contains(rec.Body.String(), hookURL) || !strings.Contains(rec.Body.String(), "No webhook is set.") {
		t.Fatalf("remove = %d: %s", rec.Code, rec.Body)
	}
	if n := r.count("owner_webhooks"); n != 0 {
		t.Errorf("%d webhooks stored after the remove, want 0", n)
	}
	// Removing what is not there changes nothing and is not an error.
	if rec := post(r.site, "/connections/webhook/delete", url.Values{"idem": {"remove-2"}}, cookie); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `class="error"`) {
		t.Errorf("a second remove = %d: %s", rec.Code, rec.Body)
	}
}

// A refusal from the API (here a plain-http address, which only a local gateway allows) reads as a sentence, keeps
// what the owner typed and stores nothing.
func TestConnections_Webhook_BadURLReadsAsASentence(t *testing.T) {
	r := newRig(t, 4)
	cookie := signUp(t, r.site, "hook-bad@example.com")
	for _, bad := range []string{"http://hooks.example/plain", "not a url", "ftp://hooks.example/x", "https://user:pw@hooks.example/x"} {
		rec := post(r.site, "/connections/webhook", hookForm("bad-"+bad, bad), cookie)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "That address was not accepted.") || strings.Contains(body, "invalid_request") || strings.Contains(body, "whsec_") {
			t.Errorf("%q = %d: want a sentence and no secret: %s", bad, rec.Code, body)
		}
		if !strings.Contains(body, `value="`+bad+`"`) {
			t.Errorf("%q: the form should keep what was typed", bad)
		}
	}
	if n := r.count("owner_webhooks"); n != 0 {
		t.Errorf("%d webhooks stored, want 0", n)
	}
}

// A hosted gateway has webhooks off: the section is not on the page and the routes are not there, with or without an
// issuer.
func TestConnections_Webhook_AbsentWhenHosted(t *testing.T) {
	for name, withIssuer := range map[string]bool{"with an issuer": true, "wallet-only": false} {
		t.Run(name, func(t *testing.T) {
			r := newRigGateway(t, 4, nil, true, withIssuer)
			cookie := signUp(t, r.site, "hook-hosted@example.com")
			page := get(r.site, "/connections", cookie)
			if withIssuer && (page.Code != http.StatusOK || strings.Contains(strings.ToLower(page.Body.String()), "webhook")) {
				t.Errorf("the hosted Connections page = %d, want no webhook section: %s", page.Code, page.Body)
			}
			if !withIssuer && page.Code != http.StatusNotFound {
				t.Errorf("a hosted wallet-only gateway has nothing to show on Connections: %d", page.Code)
			}
			if nav := get(r.site, "/agents", cookie).Body.String(); strings.Contains(nav, "webhook") || (!withIssuer && strings.Contains(nav, `href="/connections"`)) {
				t.Errorf("the nav offers a webhook page: %s", nav)
			}
			for _, path := range []string{"/connections/webhook", "/connections/webhook/delete"} {
				if rec := post(r.site, path, hookForm("hosted-"+path, hookURL), cookie); rec.Code != http.StatusNotFound {
					t.Errorf("POST %s = %d, want 404", path, rec.Code)
				}
			}
			if n := r.count("owner_webhooks"); n != 0 {
				t.Errorf("%d webhooks stored, want 0", n)
			}
		})
	}
}

// A wallet-only gateway that is not hosted has the Connections page for the webhook alone: no issuer element on it.
func TestConnections_Webhook_WalletOnlyGatewayHasThePage(t *testing.T) {
	r := newRigGateway(t, 4, nil, false, false)
	cookie := signUp(t, r.site, "hook-wallet@example.com")
	page := get(r.site, "/connections", cookie)
	body := page.Body.String()
	if page.Code != http.StatusOK || !strings.Contains(body, `action="/connections/webhook"`) || !strings.Contains(body, `href="/connections"`) {
		t.Fatalf("connections = %d: %s", page.Code, body)
	}
	for _, word := range []string{"card", "drizzle", "issuer", "client id", "profile"} {
		if strings.Contains(strings.ToLower(body), word) {
			t.Errorf("the wallet-only page mentions %q", word)
		}
	}
	for _, path := range []string{"/connections", "/connections/delete", "/profile"} {
		if rec := post(r.site, path, url.Values{"client_id": {"c"}, "client_secret": {"s"}, "idem": {"k"}}, cookie); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404 with no issuer offered", path, rec.Code)
		}
	}
	rec := post(r.site, "/connections/webhook", hookForm("wallet-set", hookURL), cookie)
	if !strings.Contains(rec.Body.String(), "whsec_") {
		t.Errorf("a wallet-only gateway can set a webhook: %s", rec.Body)
	}
}

// The set and the remove forms go through the idempotency transaction: the same form twice, and twenty at once on a
// two-connection pool, make one webhook and show every submit the first one's secret.
func TestConnections_Webhook_DuplicateAndConcurrent(t *testing.T) {
	t.Run("set shows one secret and stores one webhook", func(t *testing.T) {
		r := newRig(t, 2)
		cookie := signUp(t, r.site, "hook-dup@example.com")
		twice, burst := submitTwiceAndTwentyAtOnce(r.site, "/connections/webhook", hookForm("set-form", hookURL), cookie)
		secret := webhookSecretPattern.FindString(twice[0].Body.String())
		for i, rec := range append(twice, burst...) {
			if got := webhookSecretPattern.FindString(rec.Body.String()); rec.Code != http.StatusOK || got == "" || got != secret {
				t.Fatalf("submit %d = %d showed %q, want every one to show the first secret %q", i+1, rec.Code, got, secret)
			}
		}
		if n := r.count("owner_webhooks"); n != 1 {
			t.Errorf("%d webhooks, want 1", n)
		}
		if n := r.count("idempotency"); n < 1 {
			t.Errorf("no stored reply: the set did not go through the idempotency transaction")
		}
	})
	t.Run("remove applies once", func(t *testing.T) {
		r := newRig(t, 2)
		cookie := signUp(t, r.site, "hook-dup-remove@example.com")
		post(r.site, "/connections/webhook", hookForm("set-first", hookURL), cookie)
		twice, burst := submitTwiceAndTwentyAtOnce(r.site, "/connections/webhook/delete", url.Values{"idem": {"remove-form"}}, cookie)
		for i, rec := range append(twice, burst...) {
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Webhook removed.") {
				t.Fatalf("submit %d = %d, want Webhook removed: %s", i+1, rec.Code, rec.Body)
			}
		}
		if n := r.count("owner_webhooks"); n != 0 {
			t.Errorf("%d webhooks, want 0", n)
		}
	})
}

func TestConnections_Webhook_NeedsASession(t *testing.T) {
	r := newRig(t, 4)
	for _, path := range []string{"/connections/webhook", "/connections/webhook/delete"} {
		if rec := post(r.site, path, hookForm("k", hookURL), nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("POST %s signed out = %d to %q, want a redirect to /login", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	if n := r.count("owner_webhooks"); n != 0 {
		t.Errorf("%d webhooks stored for a visitor with no session", n)
	}
}
