package web

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/api"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/reasons"
)

// maxFormBytes caps every page form. The largest field is a 4000-character task prompt, which is at
// most about 48 KB once percent-encoded; Go's default is 10 MB before the API's own 1 MiB limit.
const maxFormBytes = 64 << 10

const nilCursor = "00000000-0000-0000-0000-000000000000"

// clientGuideURL is the guide to connecting an MCP client, linked from the agent page's run panel.
const clientGuideURL = "https://github.com/Dentsun/allowance/blob/dev/docs/clients.md"

// agentPage is everything the agent detail page shows, plus the outcome of the action that led to it. Rotated is set
// once, in the reply to the rotate that made the key.
type agentPage struct {
	Agent        api.Agent
	Balances     *api.Balances // nil when the wallet could not be read
	Tasks        []api.Task
	Activity     []activityRow
	After        string         // the newest row shown, where the live stream starts
	Purchases    []api.Purchase // the newest ones, as the table shows them
	Waiting      []api.Purchase // every one awaiting the owner (up to 100), read by status
	Now          time.Time      // when the page was read, for the time left on a waiting purchase
	Unread       bool           // a section other than the balances could not be read
	TasksUnread  bool           // the task list could not be read, so "no task" would be a guess
	Rotated      *api.AgentWithKey
	Notice       string
	Error        string
	TaskPrompt   string // what the owner typed, kept when the task is refused
	TaskBrain    string
	RulesForm    rulesForm
	RulesTouched bool
	MCPURL       string     // where the owner's own MCP client connects to this gateway
	ShopMCPURL   string     // the shop's MCP endpoint for that client; empty when no shop is configured
	GuideLinked  bool       // the run panel links the client guide (hosted only: the pages link no other origin)
	TaskQueued   bool       // a task waits for a client to claim it with start_task, so the run panel offers its prompt
	CardRetry    *cardRetry // a card move whose outcome is unknown, offered again with its key

	IssuerLinked     bool // the owner has an active connection to the offered issuer; read only for an agent with no card
	ConnectionUnread bool // that read failed, so the page cannot tell a linked owner from an unlinked one

	Profile *api.Profile // the owner's checkout profile, nil when the read failed
}

// cardRetry is a card move the issuer may have applied although the page saw no success. Its form keeps the key, so
// a retry the issuer already applied moves nothing twice.
type cardRetry struct{ Route, Key, Amount string }

// formFor is the key and amount the card form for route carries: the retried move's, or a new key and no amount.
func (c *cardRetry) formFor(route string) (key, amount string) {
	if c != nil && c.Route == route {
		return c.Key, c.Amount
	}
	return newKey(), ""
}

// rulesForm is the rules the owner typed, kept when the API refuses them.
type rulesForm struct {
	PerPurchase, Daily, Sellers string
	AnySeller                   bool
	Confirm, ConfirmAbove       string // the confirm mode and the amount typed beside it
}

func aboveText(a *string) string {
	if a == nil {
		return ""
	}
	return *a
}

// custodyText says who holds the agent's wallet (ADR 0099).
func custodyText(kind api.WalletCustody) string {
	switch kind {
	case api.WalletCustodyOwner:
		return "You hold this wallet: the gateway has no key for it, so every purchase waits for your wallet's signature, and the gateway cannot withdraw from it: you move its money yourself."
	case api.WalletCustodyProvider:
		return "A key custody provider holds this wallet and signs its payments."
	}
	return "The gateway holds this wallet and signs its payments."
}

// custodyWord is custodyText in a few words, for a list.
func custodyWord(kind api.WalletCustody) string {
	switch kind {
	case api.WalletCustodyOwner:
		return "Your own wallet"
	case api.WalletCustodyProvider:
		return "Held by a custody provider"
	}
	return "Held by the gateway"
}

// ownerSigns is true when the owner's wallet signs this purchase at the confirm: a wallet payment of an owner-held
// agent (ADR 0100). A card purchase of the same agent confirms with no signature.
func ownerSigns(a api.Agent, p api.Purchase) bool {
	return a.WalletCustody == api.WalletCustodyOwner && p.Source == api.Wallet
}

// purchasesShown is how many purchases the table lists and reads.
const purchasesShown = 20

// confirmPatch is the confirm setting the owner chose, for the API to validate: the amount goes only with above, since
// the API refuses it with any other mode, and no mode leaves the setting as it is.
func confirmPatch(mode, above string) (*api.ConfirmMode, *string) {
	if mode == "" {
		return nil, nil
	}
	m := api.ConfirmMode(mode)
	if m != api.Above {
		return &m, nil
	}
	return &m, &above
}

// activityRow is an activity row with its input and output kept as the server wrote them, so the page and the live
// log show the same text.
type activityRow struct {
	ID        uuid.UUID       `json:"id"`
	Kind      string          `json:"kind"`
	Tool      string          `json:"tool"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	CreatedAt time.Time       `json:"created_at"`
}

func (a activityRow) Label() string {
	if a.Tool == "" {
		return cmp.Or(a.Kind, "task")
	}
	return a.Tool
}

func (a activityRow) In() string  { return compactJSON(a.Input) }
func (a activityRow) Out() string { return compactJSON(a.Output) }

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return ""
	}
	return b.String()
}

// capForm limits a form's size and parses it, so a field cut off by the limit is a 413 and never an empty value.
func capForm(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		if err := r.ParseForm(); err != nil {
			var tooBig *http.MaxBytesError
			status := http.StatusBadRequest
			if errors.As(err, &tooBig) {
				status = http.StatusRequestEntityTooLarge
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(status)
			_, _ = w.Write([]byte("This form is too large or not valid.\n"))
			return
		}
		next(w, r)
	}
}

// pathAgentID reads the agent in the path. Anything but a UUID is not an agent, so nothing else reaches an API path.
func pathAgentID(r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	return id, err == nil
}

func agentPath(id uuid.UUID, suffix string) string { return "/v1/agents/" + id.String() + suffix }

func (s *server) agentDetail(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	id, ok := pathAgentID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	s.showAgent(w, r, token, id, agentPage{})
}

func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	render(w, r, notFoundView("There is no such agent on this account."))
}

// unavailable answers the card routes of a gateway with no issuer: a signed-out visitor goes to the log-in page like
// on any owner page, and an owner gets the not-found page.
func (s *server) unavailable(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.session(w, r); !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	w.WriteHeader(http.StatusNotFound)
	render(w, r, notFoundView("This page is not available on this gateway."))
}

// showAgent reads the agent, then its balances, tasks, activity and purchases together (the balances can take a few
// seconds when the chain is slow, and should not hold the rest), and renders p over them.
func (s *server) showAgent(w http.ResponseWriter, r *http.Request, token string, id uuid.UUID, p agentPage) {
	status, body := s.call(r, http.MethodGet, agentPath(id, ""), token, "", nil)
	switch {
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case status == http.StatusNotFound:
		s.notFound(w, r)
		return
	case status != http.StatusOK || json.Unmarshal(body, &p.Agent) != nil:
		w.WriteHeader(http.StatusInternalServerError)
		render(w, r, agentTrouble())
		return
	}
	read := func(suffix string, into any) bool {
		st, b := s.call(r, http.MethodGet, agentPath(id, suffix), token, "", nil)
		return st == http.StatusOK && json.Unmarshal(b, into) == nil
	}
	var balances api.Balances
	var haveBalances, haveTasks, haveActivity, havePurchases, haveWaiting bool
	var wg sync.WaitGroup
	wg.Go(func() { haveBalances = read("/balances", &balances) })
	wg.Go(func() { haveTasks = read("/tasks?limit=5", &p.Tasks) })
	wg.Go(func() { haveActivity = read("/activity?limit=50", &p.Activity) })
	wg.Go(func() { havePurchases = read("/purchases?limit="+strconv.Itoa(purchasesShown), &p.Purchases) })
	wg.Go(func() {
		haveWaiting = read("/purchases?limit=100&status="+string(api.AwaitingConfirmation), &p.Waiting)
	})
	if s.issuer != "" { // the checkout profile is for card checkouts only
		wg.Go(func() {
			var profile api.Profile
			if st, b := s.call(r, http.MethodGet, "/v1/profile", token, "", nil); st == http.StatusOK && json.Unmarshal(b, &profile) == nil {
				p.Profile = &profile
			}
		})
	}
	wg.Wait()
	if haveBalances {
		if s.issuer == "" {
			balances.Card = api.CardBalance{} // a card link left from before the issuer was turned off is not shown
		}
		p.Balances = &balances
		if s.issuer != "" && noCard(balances.Card) && p.Agent.Status == api.AgentStatusActive {
			conns, err := s.readConnections(r, token)
			p.ConnectionUnread = err != nil
			p.IssuerLinked = err == nil && slices.ContainsFunc(conns, func(c api.IssuerConnection) bool {
				return c.Issuer == s.issuer && c.Status == api.IssuerConnectionStatusActive
			})
		}
	}
	p.Now = time.Now()
	p.TasksUnread = !haveTasks
	p.Unread = !haveTasks || !haveActivity || !havePurchases || !haveWaiting
	p.After = nilCursor
	if len(p.Activity) > 0 {
		p.After = p.Activity[0].ID.String()
	}
	if !p.RulesTouched {
		p.RulesForm = rulesFormOf(p.Agent)
	}
	p.MCPURL = s.baseURL + "/mcp"
	if s.shopURL != "" {
		p.ShopMCPURL = s.shopURL + "/mcp"
	}
	p.GuideLinked = s.hosted
	p.TaskQueued = haveTasks && slices.ContainsFunc(p.Tasks, func(t api.Task) bool { return t.Status == api.TaskStatusQueued })
	render(w, r, agentView(p))
}

func rulesFormOf(a api.Agent) rulesForm {
	return rulesForm{PerPurchase: a.Rules.PerPurchase, Daily: a.Rules.Daily, Sellers: strings.Join(a.Rules.AllowedSellers, ", "), AnySeller: a.Rules.AnySeller,
		Confirm: string(a.Rules.Confirm), ConfirmAbove: aboveText(a.Rules.ConfirmAbove)}
}

// act runs one owner action on the agent in the path and shows the agent page with its outcome. A success is a status
// in ok; a refusal shows the sentence for its reason (or fallback) and leaves what the owner typed in the form via keep.
func (s *server) act(w http.ResponseWriter, r *http.Request, ok []int, notice string, run func(token string, id uuid.UUID) (int, []byte), done func(*agentPage, []byte), keep func(*agentPage), refusals map[string]string) {
	token, signedIn := s.session(w, r)
	if !signedIn {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	id, valid := pathAgentID(r)
	if !valid {
		s.notFound(w, r)
		return
	}
	status, body := run(token, id)
	var p agentPage
	switch {
	case status == http.StatusUnauthorized:
		s.clearSession(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case status == http.StatusNotFound:
		s.notFound(w, r)
		return
	case contains(ok, status):
		p.Notice = notice
		if done != nil {
			done(&p, body)
		}
	default:
		reason := reasonOf(body)
		switch msg, listed := refusals[reason]; {
		case reason != "" && msg != "":
			p.Error = msg
		case reason != "" && listed && messageOf(body) != "":
			p.Error = messageOf(body) // a reason listed without a sentence shows the API's own
		case status >= 500:
			p.Error = serverTrouble
		default:
			p.Error = refusals[""]
		}
		if keep != nil {
			keep(&p)
		}
	}
	s.showAgent(w, r, token, id, p)
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

const sameFormTwice = "This form was already submitted. Reload the page and try again."

func (s *server) freeze(w http.ResponseWriter, r *http.Request) {
	value := r.PostFormValue("frozen")
	frozen := value == "true"
	notice := "Agent unfrozen."
	if frozen {
		notice = "Agent frozen."
	}
	s.act(w, r, []int{http.StatusOK}, notice, func(token string, id uuid.UUID) (int, []byte) {
		if value != "true" && value != "false" {
			return http.StatusBadRequest, nil // a malformed form is refused, never read as "unfreeze"
		}
		return s.call(r, http.MethodPatch, agentPath(id, ""), token, formKey(r), api.AgentUpdate{Frozen: &frozen})
	}, nil, nil, map[string]string{
		"":                     "The agent was not changed.",
		"agent_closed":         "This agent is closed.",
		"idempotency_conflict": sameFormTwice,
	})
}

func (s *server) rotate(w http.ResponseWriter, r *http.Request) {
	s.act(w, r, []int{http.StatusOK}, "", func(token string, id uuid.UUID) (int, []byte) {
		return s.call(r, http.MethodPost, agentPath(id, "/key"), token, formKey(r), nil)
	}, func(p *agentPage, body []byte) {
		var rotated api.AgentWithKey
		if json.Unmarshal(body, &rotated) == nil {
			p.Rotated = &rotated
		}
	}, nil, map[string]string{
		"":                     "The key was not changed.",
		"agent_closed":         "This agent is closed.",
		"idempotency_conflict": sameFormTwice,
	})
}

func (s *server) rules(w http.ResponseWriter, r *http.Request) {
	form := rulesForm{
		PerPurchase: strings.TrimSpace(r.PostFormValue("per_purchase")), Daily: strings.TrimSpace(r.PostFormValue("daily")),
		Sellers: r.PostFormValue("sellers"), AnySeller: r.PostFormValue("any_seller") != "",
		Confirm: r.PostFormValue("confirm"), ConfirmAbove: strings.TrimSpace(r.PostFormValue("confirm_above")),
	}
	sellers := splitHosts(form.Sellers)
	patch := api.RulesPatch{PerPurchase: &form.PerPurchase, Daily: &form.Daily, AllowedSellers: &sellers, AnySeller: &form.AnySeller}
	patch.Confirm, patch.ConfirmAbove = confirmPatch(form.Confirm, form.ConfirmAbove)
	s.act(w, r, []int{http.StatusOK}, "Rules saved.", func(token string, id uuid.UUID) (int, []byte) {
		return s.call(r, http.MethodPatch, agentPath(id, ""), token, formKey(r), api.AgentUpdate{Rules: &patch})
	}, nil, func(p *agentPage) { p.RulesForm, p.RulesTouched = form, true }, map[string]string{
		"":                       "The rules were not saved. Check that the amounts look like 1.50, each seller is a host name such as seller.example and an ask-above amount is above zero.",
		"agent_closed":           "This agent is closed.",
		"confirm_must_be_always": "This agent pays from your own wallet, so every purchase waits for you: Ask me first can only be Always.",
		"idempotency_conflict":   sameFormTwice,
	})
}

// answerPurchase is the owner's yes or no to a waiting purchase. It makes the API's own call, so a confirm starts the
// payment exactly as the REST route does (the API's ResumePayment hook, tracked for shutdown) and the refusals are the API's.
func (s *server) answerPurchase(w http.ResponseWriter, r *http.Request, verb, notice string, ok int) {
	purchase, err := uuid.Parse(r.PathValue("purchase"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	// The owner's signature, filled in by sign.js for an owner-held wallet (ADR 0101); none for every other purchase.
	var signed any
	validBefore, sig := r.PostFormValue("valid_before"), r.PostFormValue("signature")
	before, parseErr := strconv.ParseInt(validBefore, 10, 64)
	if verb == "confirm" && (validBefore != "" || sig != "") {
		signed = api.OwnerSignature{ValidBefore: before, Signature: sig}
	}
	s.act(w, r, []int{ok}, notice, func(token string, agent uuid.UUID) (int, []byte) {
		if signed != nil && (sig == "" || parseErr != nil) {
			return http.StatusUnprocessableEntity, nil // half a signature is refused here, never sent as a plain confirm
		}
		return s.ofAgent(r, token, agent, purchase, func() (int, []byte) {
			return s.call(r, http.MethodPost, "/v1/purchases/"+purchase.String()+"/"+verb, token, formKey(r), signed)
		})
	}, nil, nil, map[string]string{
		"":                       "The purchase was not " + verb + "ed.",
		"purchase_not_waiting":   "That purchase is no longer waiting for you: it was already confirmed or rejected, or its time ran out.",
		"agent_not_active":       "This agent is frozen, closed or expired, so it cannot pay. Unfreeze a frozen agent to confirm; a closed agent's purchase will be declined.",
		"signature_required":     "This agent pays from your own wallet, so the payment needs your wallet's signature. Print it with allowancectl purchase payment <id>, sign it, then send allowancectl purchase confirm <id> --valid-before N --signature 0x...; or reject it.",
		"signature_invalid":      "Your wallet's signature did not match this payment, or it was signed too long ago, so nothing was paid and the purchase is still waiting. Sign and confirm again.",
		"signature_not_expected": "This purchase pays from a wallet the gateway holds or from the card, so it needs no signature. Reload the page and confirm it.",
		"chain_unavailable":      "The chain could not be reached to check the signature, so nothing was paid and the purchase is still waiting. Try again in a moment.",
		"idempotency_conflict":   sameFormTwice,
	})
}

// ofAgent runs then for a purchase of the agent in the path. The API checks the owner, not the agent: the purchase is
// read first, so another agent's purchase, or a path that is no agent of this owner, is a 404 and then never runs.
func (s *server) ofAgent(r *http.Request, token string, agent, purchase uuid.UUID, then func() (int, []byte)) (int, []byte) {
	status, body := s.call(r, http.MethodGet, "/v1/purchases/"+purchase.String(), token, "", nil)
	var read api.Purchase
	if status != http.StatusOK {
		return status, body
	}
	if json.Unmarshal(body, &read) != nil || read.AgentId != agent {
		return http.StatusNotFound, []byte(`{"reason":"not_found","message":"There is no such purchase."}`)
	}
	return then()
}

// purchasePayment is the payment an owner-held wallet signs, as the API's typed data, for sign.js to hand to the browser
// wallet (ADR 0101). The page cannot call the API itself: the session cookie is not readable by scripts. The API's
// status and JSON pass through, so a refusal keeps its reason.
func (s *server) purchasePayment(w http.ResponseWriter, r *http.Request) {
	token, signedIn := s.session(w, r)
	if !signedIn {
		http.Error(w, "Log in again.", http.StatusUnauthorized)
		return
	}
	agent, valid := pathAgentID(r)
	purchase, err := uuid.Parse(r.PathValue("purchase"))
	if !valid || err != nil {
		http.Error(w, "Not found.", http.StatusNotFound)
		return
	}
	status, body := s.ofAgent(r, token, agent, purchase, func() (int, []byte) {
		return s.call(r, http.MethodGet, "/v1/purchases/"+purchase.String()+"/payment", token, "", nil)
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *server) confirmPurchase(w http.ResponseWriter, r *http.Request) {
	s.answerPurchase(w, r, "confirm", "Confirmed. The payment is starting; reload in a moment to see it settle.", http.StatusAccepted)
}

func (s *server) rejectPurchase(w http.ResponseWriter, r *http.Request) {
	s.answerPurchase(w, r, "reject", "Rejected. The purchase was declined and nothing was paid.", http.StatusOK)
}

func (s *server) closeAgent(w http.ResponseWriter, r *http.Request) {
	s.act(w, r, []int{http.StatusOK}, "Agent closed. Its key no longer works; the wallet and its USDC stay.", func(token string, id uuid.UUID) (int, []byte) {
		return s.call(r, http.MethodDelete, agentPath(id, ""), token, formKey(r), nil)
	}, nil, nil, map[string]string{
		"":                     "The agent was not closed.",
		"idempotency_conflict": sameFormTwice,
	})
}

var brains = map[string]api.TaskCreateBrain{"llm": api.TaskCreateBrainLlm, "script": api.TaskCreateBrainScript, "outside": api.TaskCreateBrainOutside}

func (s *server) giveTask(w http.ResponseWriter, r *http.Request) {
	prompt, brain := strings.TrimSpace(r.PostFormValue("prompt")), r.PostFormValue("brain")
	in := api.TaskCreate{Prompt: prompt}
	if b, known := brains[brain]; known {
		in.Brain = &b
	} else {
		brain = ""
	}
	s.act(w, r, []int{http.StatusCreated}, "Task queued. A runner or the agent itself picks it up.", func(token string, id uuid.UUID) (int, []byte) {
		return s.call(r, http.MethodPost, agentPath(id, "/tasks"), token, formKey(r), in)
	}, nil, func(p *agentPage) { p.TaskPrompt, p.TaskBrain = prompt, brain }, map[string]string{
		"":                     "The task was not queued. Say what the agent should do in 1 to 4000 characters.",
		"task_open":            "This agent already has an open task. Stop it or wait for it to end.",
		"agent_closed":         "This agent is closed.",
		"idempotency_conflict": sameFormTwice,
	})
}

func (s *server) stopTask(w http.ResponseWriter, r *http.Request) {
	task, err := uuid.Parse(r.PathValue("task"))
	if err != nil {
		s.notFound(w, r)
		return
	}
	s.act(w, r, []int{http.StatusOK}, "Task stopped.", func(token string, id uuid.UUID) (int, []byte) {
		return s.call(r, http.MethodPost, agentPath(id, "/tasks/"+task.String()+"/stop"), token, formKey(r), nil)
	}, nil, nil, map[string]string{
		"":                     "The task was not stopped.",
		"task_not_open":        "That task has already ended.",
		"idempotency_conflict": sameFormTwice,
	})
}

func (s *server) allocateCard(w http.ResponseWriter, r *http.Request) {
	s.moveCard(w, r, cardAction{route: "/card/allocate", suffix: "/issuer/allocations", notice: "Added to the card.", ok: http.StatusOK, body: amountBody, fallback: moveFallback})
}

func (s *server) returnCard(w http.ResponseWriter, r *http.Request) {
	s.moveCard(w, r, cardAction{route: "/card/return", suffix: "/issuer/returns", notice: "Returned to your " + s.issuerLabel + " main balance.", ok: http.StatusOK, body: amountBody, fallback: moveFallback})
}

// connectCard gives an agent its card, with the opening amount the owner typed moved onto it.
func (s *server) connectCard(w http.ResponseWriter, r *http.Request) {
	s.moveCard(w, r, cardAction{
		route: "/card/connect", suffix: "/issuer", notice: "Card connected.", ok: http.StatusCreated, keepAmount: true,
		body:     func(amount string) any { return api.AgentIssuerCreate{OpeningAllocation: amount} },
		fallback: "The card was not connected. Enter an opening amount in whole cents, such as 5.00, or 0.00 for none.",
		done: func(p *agentPage, reply []byte) {
			var linked api.AgentIssuer
			if json.Unmarshal(reply, &linked) == nil && linked.OpeningAllocation != nil && *linked.OpeningAllocation == api.Refused {
				p.Notice = "Card connected, but the opening amount was not added. Add money to the card below."
			}
		},
	})
}

const moveFallback = "The money was not moved. Enter an amount in whole cents above zero, such as 5.00."

func amountBody(amount string) any { return api.IssuerAmount{Amount: amount} }

// cardAction is one card-well form: where it posts on the page, which API call it makes and how that call is read.
// keepAmount leaves the typed amount in the form after any refusal; otherwise only an unknown outcome keeps it.
type cardAction struct {
	route, suffix, notice, fallback string
	ok                              int
	body                            func(amount string) any
	keepAmount                      bool
	done                            func(*agentPage, []byte)
}

// apiSentence in a refusals map shows the API's own message for that reason.
const apiSentence = ""

// moveCard runs one card-well form: it connects the agent's card with an opening amount, or moves money between the
// owner's issuer main balance and the card. The form's key goes to the API and from there to the issuer, so a double
// click or a retried post acts once. The API parses the amount.
// When the issuer may have moved the money anyway (a 5xx, or the issuer unreachable or in conflict), the API stored no
// reply for the key, so the form is shown again with the same key and amount: a retry then moves the money at most once.
func (s *server) moveCard(w http.ResponseWriter, r *http.Request, c cardAction) {
	amount := strings.TrimSpace(r.PostFormValue("amount"))
	key := formKey(r)
	var status int
	var body []byte
	s.act(w, r, []int{c.ok}, c.notice, func(token string, id uuid.UUID) (int, []byte) {
		status, body = s.call(r, http.MethodPost, agentPath(id, c.suffix), token, key, c.body(amount))
		return status, body
	}, c.done, func(p *agentPage) {
		if reason := reasonOf(body); status >= 500 || reason == "issuer_unavailable" || reason == "issuer_conflict" {
			p.CardRetry = &cardRetry{Route: c.route, Key: key, Amount: amount}
		} else if c.keepAmount {
			p.CardRetry = &cardRetry{Route: c.route, Key: newKey(), Amount: amount}
		}
	}, map[string]string{
		// invalid_request lands here: the API's own sentence for it is the bare "The request is not valid.".
		"":                     c.fallback,
		"already_connected":    apiSentence,
		"insufficient_funds":   apiSentence,
		"not_connected":        apiSentence,
		"no_connection":        apiSentence,
		"connection_rejected":  apiSentence,
		"missing_scope":        apiSentence,
		"account_not_single":   apiSentence,
		"issuer_conflict":      apiSentence,
		"issuer_unavailable":   apiSentence,
		"agent_closed":         "This agent is closed.",
		"idempotency_conflict": sameFormTwice,
	})
}

// activityStream serves the owner API's activity stream to EventSource, which cannot send a bearer header: the
// session cookie's token goes in as one and the API's own handler writes straight to the browser, so each event is
// flushed as it is sent. Only the cursor is forwarded, and no cookie. The token is not renewed here, so a tab left
// open does not keep a session alive past its 15 minutes.
func (s *server) activityStream(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		http.Error(w, "Log in again.", http.StatusUnauthorized)
		return
	}
	id, ok := pathAgentID(r)
	if !ok {
		http.Error(w, "Not found.", http.StatusNotFound)
		return
	}
	path := agentPath(id, "/activity/stream")
	if after := r.URL.Query().Get("after"); after != "" {
		path += "?after=" + url.QueryEscape(after)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, http.NoBody) //nolint:gosec // an in-process path built from a parsed UUID, never a network address
	if err != nil {
		http.Error(w, "Not found.", http.StatusNotFound)
		return
	}
	req.RemoteAddr, req.Host = r.RemoteAddr, r.Host
	req.Header.Set("Authorization", "Bearer "+c.Value)
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	s.api.ServeHTTP(w, req)
}

// declineText says in a sentence why a rule declined a payment, from the numbers it compared, in the purchase's currency.
func declineText(rule, subject, currency string, values map[string]int64) string {
	m := func(key string) string { return strings.TrimSpace(money.Format(values[key]) + " " + currency) }
	switch rule {
	case budget.RulePerPurchaseCap:
		return "over the per-purchase cap of " + m("cap_micro")
	case budget.RuleDailyLimit:
		return "over the daily limit of " + m("limit_micro") + " (" + m("used_micro") + " already spent today)"
	case budget.RuleAllowedSellers:
		return subject + " is not on the allowed sellers list"
	case budget.RuleBlockedCategory:
		return "the category " + subject + " is blocked"
	case budget.RuleFunds:
		return "not enough in the wallet (" + m("available_micro") + " available)"
	case budget.RuleFrozen:
		return "the agent was frozen"
	case budget.RuleExpired:
		return "the agent expired at " + subject
	case budget.RuleFundingSource:
		return "the card link is closing or closed, so there is no card to pay with"
	case purchases.RulePayee:
		return "the seller's payee address is not the one on file for this seller"
	case purchases.RuleMerchant:
		return "the shop's merchant ID is not the one on file for this seller"
	case purchases.RuleCardCode:
		if twoDigits.MatchString(subject) {
			return "the card issuer declined the payment (response code " + subject + ")"
		}
		return "the card issuer declined the payment"
	}
	return rule
}

var twoDigits = regexp.MustCompile(`^[0-9]{2}$`)

// valuesText lists the numbers a rule compared, such as "amount 45.00, cap 40.00".
func valuesText(values map[string]int64) string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, strings.ReplaceAll(strings.TrimSuffix(k, "_micro"), "_", " ")+" "+money.Format(values[k]))
	}
	return strings.Join(parts, ", ")
}

// whyText is the "why" of a purchase row: the rule's sentence and numbers for a decline, else the reason it failed.
func whyText(p api.Purchase) string {
	switch {
	case p.Reason == string(reasons.ConfirmationRejected):
		return "it was rejected, so nothing was paid"
	case p.Reason == string(reasons.ConfirmationExpired):
		return "it was not confirmed in time"
	case p.Reason == string(reasons.SellerTermsChanged):
		return "the seller changed its offer while it waited"
	case p.Rule != "":
		return declineText(p.Rule, p.Subject, p.Currency, p.Values)
	case p.Reason != "":
		return strings.ReplaceAll(p.Reason, "_", " ")
	}
	return ""
}
