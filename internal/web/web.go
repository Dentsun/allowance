// Package web serves the sign-up, log-in, agents and connections pages. The pages are a thin client of the owner REST
// API, called in process: validation, owner scoping and idempotency live there once, and the page only turns a
// form into a request and a reply into HTML. The session token the API issues is kept in an HTTP-only cookie.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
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
}

type server struct {
	api    http.Handler
	tokens *owners.Tokens
}

// New returns the page routes in front of d.API: what the pages do not serve goes to it unchanged.
func New(d Deps) http.Handler {
	s := &server{api: d.API, tokens: d.Tokens}
	mux := http.NewServeMux()
	mux.Handle("/", d.API)
	// Every page route goes through the browser cross-origin check; it exempts GET and answers 403 to a POST
	// from another site.
	guard := http.NewCrossOriginProtection()
	page := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, guard.Handler(secure(h))) }
	page("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/agents", http.StatusSeeOther) })
	page("GET /signup", s.signupForm)
	page("POST /signup", s.signup)
	page("GET /login", s.loginForm)
	page("POST /login", s.login)
	page("POST /logout", s.logout)
	page("GET /agents", s.agents)
	page("POST /agents", s.createAgent)
	page("GET /agents/{id}", s.agent)
	page("POST /agents/{id}/freeze", s.freezeAgent)
	page("POST /agents/{id}/key", s.rotateKey)
	page("POST /agents/{id}/close", s.closeAgent)
	page("GET /connections", s.connections)
	page("POST /connections", s.link)
	page("POST /connections/delete", s.unlink)
	assets, _ := fs.Sub(static, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(assets)))
	return mux
}

// secure sets the headers every page gets. The key of a new agent is on one of them, so nothing is cached.
func secure(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
// built). The Authorization header is the session token as a bearer, exactly as an API client would send it. The
// caller's address and host carry over so the API sees where the page request really came from.
func (s *server) call(r *http.Request, method, path, token, idemKey string, body any) (int, []byte) {
	var b strings.Builder
	if body != nil {
		_ = json.NewEncoder(&b).Encode(body) // the bodies here are plain structs and maps
	}
	req, err := http.NewRequestWithContext(r.Context(), method, path, strings.NewReader(b.String())) //nolint:gosec // G704: served by the in-process API handler, never sent over the network; agent IDs are parsed as UUIDs first
	if err != nil {
		return http.StatusInternalServerError, nil
	}
	req.RemoteAddr, req.Host = r.RemoteAddr, r.Host
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	s.api.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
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
	writeSessionCookie(w, r, token, int(owners.TokenLifetime.Seconds()))
}

func (s *server) clearSession(w http.ResponseWriter, r *http.Request) {
	writeSessionCookie(w, r, "", -1)
}

// writeSessionCookie sets the session cookie. Secure follows the request because the local stack is plain http; behind
// TLS the cookie is Secure.
func writeSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124 wants Secure always, which would keep the cookie off the plain-http local stack
		Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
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
	return fresh, true
}

func (s *server) signupForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, signupPage(formPage{Idem: newKey()}))
}

func (s *server) loginForm(w http.ResponseWriter, r *http.Request) {
	render(w, r, loginPage(formPage{}))
}

func (s *server) signup(w http.ResponseWriter, r *http.Request) {
	email, password := strings.TrimSpace(r.PostFormValue("email")), r.PostFormValue("password")
	creds := api.Credentials{Email: email, Password: password}
	status, body := s.call(r, http.MethodPost, "/v1/owners", "", formKey(r), creds)
	if status != http.StatusCreated {
		msg := "The account was not created. Use an email address and a password of at least 8 characters."
		switch {
		case status == http.StatusConflict && reasonOf(body) == "email_taken":
			msg = "That email is already registered. Log in instead."
		case status >= 500:
			msg = serverTrouble
		}
		render(w, r, signupPage(formPage{Idem: newKey(), Email: email, Error: msg}))
		return
	}
	// The owner exists now, so if the log-in that follows fails the log-in form is the place to retry.
	s.startSession(w, r, creds, func(string) { http.Redirect(w, r, "/login", http.StatusSeeOther) })
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	email := strings.TrimSpace(r.PostFormValue("email"))
	creds := api.Credentials{Email: email, Password: r.PostFormValue("password")}
	s.startSession(w, r, creds, func(msg string) { render(w, r, loginPage(formPage{Email: email, Error: msg})) })
}

const serverTrouble = "Something went wrong on our side. Try again in a moment."

// startSession logs in with creds, sets the cookie and goes to the agents page; otherwise it calls fail with a message.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, creds api.Credentials, fail func(msg string)) {
	status, body := s.call(r, http.MethodPost, "/v1/sessions", "", "", creds)
	var session api.Session
	switch {
	case status == http.StatusOK && json.Unmarshal(body, &session) == nil:
		s.setSession(w, r, session.Token)
		http.Redirect(w, r, "/agents", http.StatusSeeOther)
	case status >= 500:
		fail(serverTrouble)
	default:
		fail("The email or password is wrong.")
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

var errSession = errors.New("web: the session is no longer valid")

// list reads the owner's agents. A 401 means the token stopped working between the cookie check and the call.
func (s *server) list(r *http.Request, token string) ([]api.Agent, error) {
	status, body := s.call(r, http.MethodGet, "/v1/agents", token, "", nil)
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
	p.Agents, p.Idem = agents, newKey()
	render(w, r, agentsView(p))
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
	}
	in := api.AgentCreate{Name: form.Name, Rules: api.RulesInput{PerPurchase: form.PerPurchase, Daily: form.Daily}}
	if sellers := splitHosts(form.Sellers); len(sellers) > 0 {
		in.Rules.AllowedSellers = &sellers
	}
	if form.AnySeller {
		in.Rules.AnySeller = &form.AnySeller
	}
	status, body := s.call(r, http.MethodPost, "/v1/agents", token, formKey(r), in)
	var created api.AgentWithKey
	switch {
	case status == http.StatusCreated && json.Unmarshal(body, &created) == nil:
		render(w, r, keyView(keyPage{Title: "Agent created", Intro: created.Name + " now has a wallet and a key. Save the key before you leave this page.", Agent: created}))
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case status >= 500:
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. " + serverTrouble})
	default:
		s.showAgents(w, r, token, agentsPage{Form: form, Error: "The agent was not created. Check that the name is 1 to 100 characters, the amounts look like 1.50 and each seller is a host name such as seller.example."})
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
	list, err := s.readConnections(r, token)
	if errors.Is(err, errSession) {
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		p.Error = serverTrouble
	}
	p.Connections, p.Idem = list, newKey()
	render(w, r, connectionsView(p))
}

func (s *server) link(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	clientID := strings.TrimSpace(r.PostFormValue("client_id"))
	in := api.IssuerConnectionPut{ClientId: clientID, ClientSecret: strings.TrimSpace(r.PostFormValue("client_secret"))}
	status, body := s.call(r, http.MethodPut, "/v1/issuer-connections/drizzle", token, formKey(r), in)
	switch status {
	case http.StatusOK:
		s.showConnections(w, r, token, connectionsPage{Notice: "Drizzle is linked."})
	case http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	default:
		s.showConnections(w, r, token, connectionsPage{ClientID: clientID, Error: linkError(status, reasonOf(body))})
	}
}

func linkError(status int, reason string) string {
	switch reason {
	case "connection_rejected":
		return "Drizzle did not accept this client ID and secret. Check both and paste them again."
	case "missing_scope":
		return "That API client does not have the agents scope. Create one with that scope in Drizzle."
	case "account_not_single":
		return "The API client's customer must have exactly one account at Drizzle."
	case "connection_in_use":
		return "Agents are still connected to the linked Drizzle account, so it cannot be changed to another."
	case "issuer_unavailable":
		return "Drizzle could not be reached. Try again in a moment."
	case "not_found":
		return "Drizzle is not set up on this gateway."
	case "idempotency_conflict":
		return "This form was already submitted. Reload the page and try again."
	}
	if status >= 500 {
		return serverTrouble
	}
	return "Enter the client ID and the secret exactly as Drizzle showed them."
}

func (s *server) unlink(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	status, body := s.call(r, http.MethodDelete, "/v1/issuer-connections/drizzle", token, formKey(r), nil)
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

// agentPath is the API path of the agent named in the page URL. The ID is parsed first so nothing else in the URL
// reaches the API path.
func agentPath(r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return "", false
	}
	return "/v1/agents/" + id.String(), true
}

func (s *server) agent(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.showAgent(w, r, token, agentPage{})
}

// showAgent renders one agent with p's message over a fresh read of the agent and its purchases.
func (s *server) showAgent(w http.ResponseWriter, r *http.Request, token string, p agentPage) {
	path, ok := agentPath(r)
	status, body := http.StatusNotFound, []byte(nil)
	if ok {
		status, body = s.call(r, http.MethodGet, path, token, "", nil)
	}
	switch {
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case status == http.StatusNotFound:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = agentMissingView("That agent was not found.").Render(r.Context(), w)
		return
	case status != http.StatusOK || json.Unmarshal(body, &p.Agent) != nil:
		render(w, r, agentMissingView(serverTrouble))
		return
	}
	status, body = s.call(r, http.MethodGet, path+"/purchases?limit=20", token, "", nil)
	if status != http.StatusOK || json.Unmarshal(body, &p.Purchases) != nil {
		p.Purchases, p.Error = nil, "The purchases could not be read. "+serverTrouble
	}
	p.Idem = newKey()
	render(w, r, agentView(p))
}

// agentAction sends one owner action on the agent in the URL with the form's Idempotency-Key. done renders a
// success; a failure re-renders the agent page with a message.
func (s *server) agentAction(w http.ResponseWriter, r *http.Request, method, suffix string, in any, done func(token string, body []byte)) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	path, ok := agentPath(r)
	if !ok {
		s.showAgent(w, r, token, agentPage{})
		return
	}
	status, body := s.call(r, method, path+suffix, token, formKey(r), in)
	switch {
	case status == http.StatusOK:
		done(token, body)
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case reasonOf(body) == "agent_closed":
		s.showAgent(w, r, token, agentPage{Error: "This agent is closed, so it cannot change."})
	case reasonOf(body) == "idempotency_conflict":
		s.showAgent(w, r, token, agentPage{Error: "This form was already submitted. Reload the page and try again."})
	default:
		s.showAgent(w, r, token, agentPage{Error: serverTrouble})
	}
}

func (s *server) freezeAgent(w http.ResponseWriter, r *http.Request) {
	frozen := r.PostFormValue("frozen") == "true"
	notice := "Unfrozen. The agent can spend again."
	if frozen {
		notice = "Frozen. The agent cannot spend until you unfreeze it."
	}
	s.agentAction(w, r, http.MethodPatch, "", api.AgentUpdate{Frozen: &frozen}, func(token string, _ []byte) {
		s.showAgent(w, r, token, agentPage{Notice: notice})
	})
}

func (s *server) rotateKey(w http.ResponseWriter, r *http.Request) {
	s.agentAction(w, r, http.MethodPost, "/key", nil, func(token string, body []byte) {
		var rotated api.AgentWithKey
		if json.Unmarshal(body, &rotated) != nil {
			s.showAgent(w, r, token, agentPage{Error: serverTrouble})
			return
		}
		render(w, r, keyView(keyPage{Title: "Key rotated", Intro: "The old key of " + rotated.Name + " stopped working. Save the new one before you leave this page.", Agent: rotated}))
	})
}

func (s *server) closeAgent(w http.ResponseWriter, r *http.Request) {
	s.agentAction(w, r, http.MethodDelete, "", nil, func(token string, _ []byte) {
		s.showAgent(w, r, token, agentPage{Notice: "Closed. Its key no longer works."})
	})
}

// splitHosts splits on commas and white space; the API normalises and validates each host.
func splitHosts(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func reasonOf(body []byte) string {
	var e api.Error
	_ = json.Unmarshal(body, &e)
	return e.Reason
}
