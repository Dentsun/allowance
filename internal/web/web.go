// Package web serves the sign-up, log-in, agents and connections pages. The pages are a thin client of the owner REST
// API, called in process: validation, owner scoping and idempotency live there once, and the page only turns a
// form into a request and a reply into HTML. The session token the API issues is kept in an HTTP-only cookie.
package web

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/a-h/templ"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/owners"
)

const cookieName = "allowance_session"

//go:embed static
var static embed.FS

// Deps are what the pages need. API serves /v1 and every other route the pages do not own.
type Deps struct {
	API    http.Handler
	Tokens *owners.Tokens
	// Hosted marks the public demo (ADR 0053): Secure cookies, the demo sentences and the MCP client snippet.
	Hosted bool
	// BaseURL is where an MCP client reaches the gateway, without a trailing slash (config.Config.BaseURL): the run
	// panel's MCP URL is built on it.
	BaseURL string
	// ShopURL is the shop the run panel names for the owner's own MCP client; empty shows no shop line (ADR 0075).
	ShopURL string
	// Issuer is the name of the card issuer the gateway offers, and IssuerLabel what the pages call it (ADR 0086). With
	// no issuer the pages are wallet-only: no card, connection or profile element, and no route for them.
	Issuer, IssuerLabel string
	// RealMoney names the payment methods ("wallet", "card") that may spend real money (config.Config.RealMoneyMethods,
	// ADR 0087): every page shows a banner naming them, and the test-money wording goes for each method that is on.
	RealMoney []string
	// ProviderCustody says the gateway offers provider-held wallets (ADR 0102): the create form then offers one.
	ProviderCustody bool
}

type server struct {
	api             http.Handler
	tokens          *owners.Tokens
	hosted          bool
	baseURL         string
	shopURL         string
	issuer          string
	issuerLabel     string
	realMoney       []string
	providerCustody bool
}

// New returns the page routes in front of d.API: what the pages do not serve goes to it unchanged.
func New(d Deps) http.Handler {
	s := &server{api: d.API, tokens: d.Tokens, hosted: d.Hosted, baseURL: d.BaseURL, shopURL: d.ShopURL, issuer: d.Issuer, realMoney: d.RealMoney,
		providerCustody: d.ProviderCustody}
	if d.Issuer != "" { // the label alone offers nothing, so the routes and the pages agree
		s.issuerLabel = cmp.Or(d.IssuerLabel, capitalize(d.Issuer))
	}
	mux := http.NewServeMux()
	mux.Handle("/", d.API)
	// Every page route goes through the browser cross-origin check; it exempts GET and answers 403 to a POST
	// from another site.
	guard := http.NewCrossOriginProtection()
	page := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, guard.Handler(s.secure(h))) }
	page("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/agents", http.StatusSeeOther) })
	page("GET /signup", s.signupForm)
	page("POST /signup", capForm(s.signup))
	page("GET /login", s.loginForm)
	page("POST /login", capForm(s.login))
	page("POST /logout", capForm(s.logout))
	page("GET /agents", s.agents)
	page("GET /wallets", s.wallets)
	page("POST /agents", capForm(s.createAgent))
	page("GET /agents/{id}", s.agentDetail)
	page("GET /agents/{id}/activity/stream", s.activityStream)
	page("POST /agents/{id}/freeze", capForm(s.freeze))
	page("POST /agents/{id}/rotate", capForm(s.rotate))
	page("POST /agents/{id}/rules", capForm(s.rules))
	page("POST /agents/{id}/tasks", capForm(s.giveTask))
	page("POST /agents/{id}/close", capForm(s.closeAgent))
	page("POST /agents/{id}/tasks/{task}/stop", capForm(s.stopTask))
	page("POST /agents/{id}/purchases/{purchase}/confirm", capForm(s.confirmPurchase))
	page("POST /agents/{id}/purchases/{purchase}/reject", capForm(s.rejectPurchase))
	page("GET /agents/{id}/purchases/{purchase}/payment", s.purchasePayment)
	// The card, connection and profile routes exist only when an issuer is offered; without one they are the page layout's 404, or the log-in page for a visitor with no session.
	cardPage := func(pattern string, h http.HandlerFunc) {
		if s.issuer == "" {
			h = s.unavailable
		}
		page(pattern, h)
	}
	cardPage("POST /agents/{id}/card/allocate", capForm(s.allocateCard))
	cardPage("POST /agents/{id}/card/return", capForm(s.returnCard))
	cardPage("POST /agents/{id}/card/connect", capForm(s.connectCard))
	// The Connections page holds the issuer link and the webhook form: it exists when an issuer is offered or, with none, when
	// the gateway is not hosted (a hosted gateway has webhooks off, ADR 0091).
	connectionsRoute := s.connections
	if s.issuer == "" && s.hosted {
		connectionsRoute = s.unavailable
	}
	page("GET /connections", connectionsRoute)
	webhookPage := func(pattern string, h http.HandlerFunc) {
		if s.hosted {
			h = s.unavailable
		}
		page(pattern, h)
	}
	webhookPage("POST /connections/webhook", capForm(s.setWebhook))
	webhookPage("POST /connections/webhook/delete", capForm(s.removeWebhook))
	cardPage("POST /connections", capForm(s.link))
	cardPage("POST /connections/delete", capForm(s.unlink))
	cardPage("GET /profile", s.profile)
	cardPage("POST /profile", capForm(s.saveProfile))
	assets, _ := fs.Sub(static, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(assets)))
	return mux
}

// secure sets the headers every page gets. The key of a new agent is on one of them, so nothing is cached.
func (s *server) secure(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), viewerKey{}, &viewer{issuer: s.issuerLabel, webhooks: !s.hosted, realMoney: s.realMoney}))
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	}
}

func render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = c.Render(r.Context(), w) // a failed write means the browser left
}

// call runs one request through the API in process and returns its status and body (500 if the request cannot be
// built). The Authorization header is the session token as a bearer, exactly as an API client would send it.
func (s *server) call(r *http.Request, method, path, token, idemKey string, body any) (int, []byte) {
	rec := s.send(r, method, path, token, idemKey, body)
	return rec.Code, rec.Body.Bytes()
}

// send is call with the whole reply. The caller's address, host and X-Forwarded-For carry over so the API sees where
// the page request really came from; the API believes that header only from a trusted proxy.
func (s *server) send(r *http.Request, method, path, token, idemKey string, body any) *httptest.ResponseRecorder {
	var b strings.Builder
	if body != nil {
		_ = json.NewEncoder(&b).Encode(body) // the bodies here are plain structs and maps
	}
	req, err := http.NewRequestWithContext(r.Context(), method, path, strings.NewReader(b.String())) //nolint:gosec // G704: served by the in-process API handler, never sent over the network; agent IDs are parsed as UUIDs first
	if err != nil {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
		return rec
	}
	req.RemoteAddr, req.Host = r.RemoteAddr, r.Host
	if fwd := r.Header.Values("X-Forwarded-For"); len(fwd) > 0 {
		req.Header["X-Forwarded-For"] = fwd
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	s.api.ServeHTTP(rec, req)
	return rec
}

func newKey() string { return uuid.NewString() }

// formKey is the Idempotency-Key a form carried in its hidden field, or a new one if it carried none.
func formKey(r *http.Request) string {
	if k := r.PostFormValue("idem"); k != "" {
		return k
	}
	return newKey()
}

func (s *server) setSession(w http.ResponseWriter, r *http.Request, token string) {
	s.writeSessionCookie(w, r, token, int(owners.TokenLifetime.Seconds()))
}

func (s *server) clearSession(w http.ResponseWriter, r *http.Request) {
	s.writeSessionCookie(w, r, "", -1)
}

// writeSessionCookie sets the session cookie. A hosted gateway always marks it Secure, because a TLS-terminating proxy
// hides r.TLS; otherwise Secure follows the request, because the local stack is plain http.
func (s *server) writeSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124 wants Secure always, which would keep the cookie off the plain-http local stack; hosted is always Secure
		Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.hosted || r.TLS != nil,
	})
}

// session returns the token in the cookie when it is still valid, and sends a fresh cookie so an owner who keeps
// using the pages stays signed in, until owners.MaxSession after the log-in.
func (s *server) session(w http.ResponseWriter, r *http.Request) (string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	fresh, _, err := s.tokens.Renew(c.Value)
	if err != nil {
		return "", false
	}
	s.setSession(w, r, fresh)
	if v, ok := r.Context().Value(viewerKey{}).(*viewer); ok {
		v.email = func() string { return s.ownerEmail(r, fresh) }
	}
	return fresh, true
}

// viewer is the signed-in owner of one page request (ADR 0072). session fills it in and the layout reads the email
// through it when the rail renders, so no page type carries the email and a page that shows no rail never reads it.
// The other fields are the gateway's settings, set for every page.
type viewer struct {
	email func() string
	// issuer is the offered card issuer's label, "" when none is offered: the templates read it to draw card features.
	issuer string
	// webhooks is true when the gateway is not hosted, so the Connections page has the webhook section and a wallet-only
	// gateway links to it.
	webhooks bool
	// realMoney is Deps.RealMoney: the templates read it to show the banner and drop the test-money wording.
	realMoney []string
}

type viewerKey struct{}

// realMoneyOn is true when method ("wallet" or "card") may spend real money.
func realMoneyOn(ctx context.Context, method string) bool {
	v, ok := ctx.Value(viewerKey{}).(*viewer)
	return ok && slices.Contains(v.realMoney, method)
}

// realMoneyBanner is the sentence every page opens with when a method may spend real money, or "" when none may.
func realMoneyBanner(ctx context.Context) string {
	var on []string
	for _, m := range []string{"wallet", "card"} {
		if realMoneyOn(ctx, m) {
			on = append(on, m)
		}
	}
	if len(on) == 0 {
		return ""
	}
	return "Real money is on for " + strings.Join(on, " and ") + " payments."
}

// moneyHint is the note under the agent form about what is test money, or "" when nothing is: the wallet's Testnet
// labels go with wallet, the word about simulated cards with card.
func moneyHint(ctx context.Context) string {
	wallet, card := realMoneyOn(ctx, "wallet"), realMoneyOn(ctx, "card")
	switch {
	case !wallet && card:
		return "The wallet holds testnet USDC."
	case !wallet:
		return "Testnet only. No real " + whenCards(ctx, "cards or ") + "money."
	case !card && cardsOn(ctx):
		return "Card money is simulated. No real cards."
	}
	return ""
}

// issuerLabel is the offered card issuer's label, or "" when the gateway offers none.
func issuerLabel(ctx context.Context) string {
	if v, ok := ctx.Value(viewerKey{}).(*viewer); ok {
		return v.issuer
	}
	return ""
}

// webhooksOn is true when the pages offer the webhook form: every gateway but a hosted one.
func webhooksOn(ctx context.Context) bool {
	v, ok := ctx.Value(viewerKey{}).(*viewer)
	return ok && v.webhooks
}

// cardsOn is true when an issuer is offered, so the pages show cards, connections and the checkout profile.
func cardsOn(ctx context.Context) bool { return issuerLabel(ctx) != "" }

// barStart is where the wallet part of a spend bar starts: after the card part, or at the left edge when no card is shown.
func barStart(ctx context.Context, cardPct string) string {
	if cardsOn(ctx) {
		return cardPct
	}
	return "0"
}

// whenCards is text that is part of a sentence only when cards are shown, so the wallet-only wording is the same sentence
// without it.
func whenCards(ctx context.Context, text string) string {
	if cardsOn(ctx) {
		return text
	}
	return ""
}

// viewerEmail is the signed-in owner's email for the rail, or "" when there is no session or the read failed.
func viewerEmail(ctx context.Context) string {
	if v, ok := ctx.Value(viewerKey{}).(*viewer); ok && v.email != nil {
		return v.email()
	}
	return ""
}

// ownerEmail reads the owner's email, or returns "" on any failure: the rail goes without it and the page still renders.
func (s *server) ownerEmail(r *http.Request, token string) string {
	status, body := s.call(r, http.MethodGet, "/v1/owners/me", token, "", nil)
	var me api.Owner
	if status != http.StatusOK || json.Unmarshal(body, &me) != nil {
		return ""
	}
	return me.Email
}

func (s *server) signupForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, signupPage(formPage{Idem: newKey(), Hosted: s.hosted}))
}

func (s *server) loginForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, loginPage(formPage{}))
}

func (s *server) signup(w http.ResponseWriter, r *http.Request) {
	email, password := strings.TrimSpace(r.PostFormValue("email")), r.PostFormValue("password")
	creds := api.Credentials{Email: email, Password: password}
	rec := s.send(r, http.MethodPost, "/v1/owners", "", formKey(r), creds)
	if status, body := rec.Code, rec.Body.Bytes(); status != http.StatusCreated {
		msg := "The account was not created. Use an email address and a password of at least 8 characters."
		switch {
		case status == http.StatusConflict && reasonOf(body) == "email_taken":
			msg = "That email is already registered. Log in instead."
		case status == http.StatusTooManyRequests:
			msg = "Too many sign-ups from this address. Try again later."
			w.Header().Set("Retry-After", rec.Header().Get("Retry-After"))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
		case status >= 500:
			msg = serverTrouble
		}
		render(w, r, signupPage(formPage{Idem: newKey(), Email: email, Error: msg, Hosted: s.hosted}))
		return
	}
	// The owner exists now, so if the log-in that follows fails the log-in form is the place to retry.
	s.startSession(w, r, creds, func(string, int, string) { http.Redirect(w, r, "/login", http.StatusSeeOther) })
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.PostFormValue("email"))
	creds := api.Credentials{Email: email, Password: r.PostFormValue("password")}
	s.startSession(w, r, creds, func(msg string, status int, retry string) {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", retry)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
		}
		render(w, r, loginPage(formPage{Email: email, Error: msg}))
	})
}

const serverTrouble = "Something went wrong on our side. Try again in a moment."

// startSession logs in with creds, sets the cookie and goes to the agents page; otherwise it calls fail with a message,
// the API's status and its Retry-After. It writes no status itself, because the sign-up's fail answers with a redirect.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, creds api.Credentials, fail func(msg string, status int, retry string)) {
	rec := s.send(r, http.MethodPost, "/v1/sessions", "", "", creds)
	status, retry := rec.Code, rec.Header().Get("Retry-After")
	var session api.Session
	switch {
	case status == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &session) == nil:
		s.setSession(w, r, session.Token)
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
	case status == http.StatusTooManyRequests:
		fail("Too many log-in attempts. Try again later.", status, retry)
	case status >= 500:
		fail(serverTrouble, status, retry)
	default:
		fail("The email or password is wrong.", status, retry)
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

var errSession = errors.New("web: the session is no longer valid")

// list reads the owner's agents with their balances, which the API reads in one batch under its own bound (ADR 0058).
// A 401 means the token stopped working between the cookie check and the call.
func (s *server) list(r *http.Request, token string) ([]api.Agent, error) {
	status, body := s.call(r, http.MethodGet, "/v1/agents?include=balances", token, "", nil)
	var agents []api.Agent
	switch {
	case status == http.StatusUnauthorized:
		return nil, errSession
	case status != http.StatusOK || json.Unmarshal(body, &agents) != nil:
		return nil, errors.New("web: the agent list could not be read")
	}
	return agents, nil
}

func (s *server) agents(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.showAgents(w, r, token, agentsPage{})
}

// showAgents renders the page with p's message and form over a fresh read of the list.
func (s *server) showAgents(w http.ResponseWriter, r *http.Request, token string, p agentsPage) {
	agents, err := s.list(r, token)
	if errors.Is(err, errSession) {
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		p.Error = serverTrouble
	}
	p.Agents, p.Idem, p.Provider = agents, newKey(), s.providerCustody
	render(w, r, agentsView(p))
}

// wallets is the read-only Wallets page over the same batched read as the agents list.
func (s *server) wallets(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	agents, err := s.list(r, token)
	if errors.Is(err, errSession) {
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	p := walletsPage{Agents: agents}
	if err != nil {
		p.Error = serverTrouble
	}
	render(w, r, walletsView(p))
}

func (s *server) createAgent(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	form := createForm{
		Name: strings.TrimSpace(r.PostFormValue("name")), PerPurchase: strings.TrimSpace(r.PostFormValue("per_purchase")),
		Daily: strings.TrimSpace(r.PostFormValue("daily")), Sellers: r.PostFormValue("sellers"), AnySeller: r.PostFormValue("any_seller") != "",
		Confirm: r.PostFormValue("confirm"), ConfirmAbove: strings.TrimSpace(r.PostFormValue("confirm_above")),
		Custody: r.PostFormValue("custody"), Address: strings.TrimSpace(r.PostFormValue("wallet_address")),
	}
	ownWallet := form.Custody == string(api.WalletCustodyOwner)
	if ownWallet && form.Address == "" {
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. To use your own wallet, enter your wallet's address."})
		return
	}
	in := api.AgentCreate{Name: form.Name, Rules: api.RulesInput{PerPurchase: form.PerPurchase, Daily: form.Daily}}
	if sellers := splitHosts(form.Sellers); len(sellers) > 0 {
		in.Rules.AllowedSellers = &sellers
	}
	if form.AnySeller {
		in.Rules.AnySeller = &form.AnySeller
	}
	providerWallet := form.Custody == string(api.WalletCustodyProvider)
	if ownWallet {
		// The API makes an owner-held agent ask about every purchase; the form's own default may be never.
		in.Wallet = &api.WalletInput{Custody: api.WalletCustodyOwner, Address: &form.Address}
	} else {
		in.Rules.Confirm, in.Rules.ConfirmAbove = confirmPatch(form.Confirm, form.ConfirmAbove)
	}
	if providerWallet {
		in.Wallet = &api.WalletInput{Custody: api.WalletCustodyProvider}
	}
	status, body := s.call(r, http.MethodPost, "/v1/agents", token, formKey(r), in)
	var created api.AgentWithKey
	switch {
	case status == http.StatusCreated && json.Unmarshal(body, &created) == nil:
		intro := created.Name + " now has a wallet and a key. Save the key before you leave this page."
		switch {
		case ownWallet:
			intro = created.Name + " now has a key and pays from your own wallet. Save the key before you leave this page."
		case providerWallet:
			intro = created.Name + " now has a wallet at the custody provider and a key. Save the key before you leave this page."
		}
		render(w, r, keyView(keyPage{Title: "Agent created", Intro: intro, Agent: created}))
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case reasonOf(body) == "custody_unavailable":
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. The custody provider did not answer. Try again."})
	case status >= 500:
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. " + serverTrouble})
	case reasonOf(body) == "wallet_address_taken":
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. Another agent already uses that wallet address."})
	default:
		msg := "The agent was not created. Check that the name is 1 to 100 characters, the amounts look like 1.50, each seller is a host name such as seller.example and an ask-above amount is above zero."
		if ownWallet {
			msg += " Your wallet's address is 0x and 40 hex digits."
		}
		s.showAgents(w, r, token, agentsPage{Form: form, Error: msg})
	}
}

// readConnections reads the owner's issuer connections; a 401 means the token stopped working.
func (s *server) readConnections(r *http.Request, token string) ([]api.IssuerConnection, error) {
	status, body := s.call(r, http.MethodGet, "/v1/issuer-connections", token, "", nil)
	var list []api.IssuerConnection
	switch {
	case status == http.StatusUnauthorized:
		return nil, errSession
	case status != http.StatusOK || json.Unmarshal(body, &list) != nil:
		return nil, errors.New("web: the connections could not be read")
	}
	return list, nil
}

func (s *server) connections(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.showConnections(w, r, token, connectionsPage{})
}

// showConnections renders the page with p's message and typed client ID over a fresh read of the list. The secret
// is not part of p, so no path puts it back in a page.
func (s *server) showConnections(w http.ResponseWriter, r *http.Request, token string, p connectionsPage) {
	var agents []api.Agent
	var list []api.IssuerConnection
	var agentsErr, err, hookErr error
	var wg sync.WaitGroup
	if s.issuer != "" { // a wallet-only gateway's page is the webhook alone
		wg.Go(func() { agents, agentsErr = s.list(r, token) }) // the balances can take a few seconds; the connection read should not wait behind them
		wg.Go(func() { list, err = s.readConnections(r, token) })
	}
	if !s.hosted {
		wg.Go(func() { p.Webhook, p.WebhookShown, hookErr = s.readWebhook(r, token) })
	}
	wg.Wait()
	if errors.Is(err, errSession) || errors.Is(agentsErr, errSession) || errors.Is(hookErr, errSession) {
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		p.Error = serverTrouble
	}
	p.Connections, p.Idem, p.Hosted = list, newKey(), s.hosted
	p.Agents, p.AgentsUnread = agents, agentsErr != nil
	p.WebhookIdem, p.RemoveIdem, p.WebhookUnread = newKey(), newKey(), hookErr != nil
	render(w, r, connectionsView(p))
}

// readWebhook reads the owner's webhook: nil when none is set. shown is false when the gateway has webhooks off, so the
// page has no section for them. A 401 means the token stopped working.
func (s *server) readWebhook(r *http.Request, token string) (hook *api.Webhook, shown bool, err error) {
	status, body := s.call(r, http.MethodGet, "/v1/webhook", token, "", nil)
	var h api.Webhook
	switch {
	case status == http.StatusUnauthorized:
		return nil, false, errSession
	case status == http.StatusNotFound:
		return nil, true, nil
	case status == http.StatusServiceUnavailable && reasonOf(body) == "webhooks_off":
		return nil, false, nil
	case status != http.StatusOK || json.Unmarshal(body, &h) != nil:
		return nil, true, errors.New("web: the webhook could not be read")
	}
	return &h, true, nil
}

// setWebhook sets the owner's webhook. The reply that makes the secret is the only place it is shown: the page that
// answers this form, as the key page does for an agent.
func (s *server) setWebhook(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	address := strings.TrimSpace(r.PostFormValue("url"))
	status, body := s.call(r, http.MethodPut, "/v1/webhook", token, formKey(r), api.WebhookInput{Url: address})
	var set api.WebhookWithSecret
	switch {
	case status == http.StatusOK && json.Unmarshal(body, &set) == nil:
		render(w, r, webhookSecretView(set))
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	default:
		s.showConnections(w, r, token, connectionsPage{WebhookURL: address, Error: webhookError(status, reasonOf(body))})
	}
}

func (s *server) removeWebhook(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	status, body := s.call(r, http.MethodDelete, "/v1/webhook", token, formKey(r), nil)
	switch status {
	case http.StatusNoContent:
		s.showConnections(w, r, token, connectionsPage{Notice: "Webhook removed."})
	case http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	default:
		s.showConnections(w, r, token, connectionsPage{Error: webhookError(status, reasonOf(body))})
	}
}

func webhookError(status int, reason string) string {
	switch {
	case reason == "idempotency_conflict":
		return "This form was already submitted. Reload the page and try again."
	case reason == "webhooks_off":
		return "Webhooks are not available on this gateway."
	case status >= 500:
		return serverTrouble
	}
	return "That address was not accepted. Enter a full address that starts with https:// and has a host name, with no user name or password."
}

func (s *server) link(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	clientID := strings.TrimSpace(r.PostFormValue("client_id"))
	in := api.IssuerConnectionPut{ClientId: clientID, ClientSecret: strings.TrimSpace(r.PostFormValue("client_secret"))}
	status, body := s.call(r, http.MethodPut, "/v1/issuer-connections/"+s.issuer, token, formKey(r), in)
	switch status {
	case http.StatusOK:
		s.showConnections(w, r, token, connectionsPage{Notice: s.issuerLabel + " is linked."})
	case http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	default:
		s.showConnections(w, r, token, connectionsPage{ClientID: clientID, Error: linkError(s.issuerLabel, status, reasonOf(body))})
	}
}

func linkError(label string, status int, reason string) string {
	switch reason {
	case "connection_rejected":
		return label + " did not accept this client ID and secret. Check both and paste them again."
	case "missing_scope":
		return "That API client does not have the sub-accounts scope. Create one with that scope in " + label + "."
	case "account_not_single":
		return "The API client's customer must have exactly one account at " + label + "."
	case "connection_in_use":
		return "Agents are still connected to the linked " + label + " account, so it cannot be changed to another."
	case "issuer_unavailable":
		return label + " could not be reached. Try again in a moment."
	case "not_found":
		return label + " is not set up on this gateway."
	case "idempotency_conflict":
		return "This form was already submitted. Reload the page and try again."
	}
	if status >= 500 {
		return serverTrouble
	}
	return "Enter the client ID and the secret exactly as " + label + " showed them."
}

func (s *server) unlink(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	status, body := s.call(r, http.MethodDelete, "/v1/issuer-connections/"+s.issuer, token, formKey(r), nil)
	switch {
	case status == http.StatusOK:
		s.showConnections(w, r, token, connectionsPage{Notice: "Disconnected."})
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case reasonOf(body) == "connection_in_use":
		s.showConnections(w, r, token, connectionsPage{Error: "Agents are still connected through this link. Disconnect them first."})
	case reasonOf(body) == "idempotency_conflict":
		s.showConnections(w, r, token, connectionsPage{Error: "This form was already submitted. Reload the page and try again."})
	case status >= 500:
		s.showConnections(w, r, token, connectionsPage{Error: serverTrouble})
	default:
		s.showConnections(w, r, token, connectionsPage{Error: "That connection was not found."})
	}
}

// splitHosts splits on commas and white space; the API normalises and validates each host.
func splitHosts(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func reasonOf(body []byte) string { return errorOf(body).Reason }

func messageOf(body []byte) string { return errorOf(body).Message }

func errorOf(body []byte) api.Error {
	var e api.Error
	_ = json.Unmarshal(body, &e)
	return e
}
