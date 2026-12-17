package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/money"
	"github.com/Dentsun/allowance/internal/owners"
	"github.com/Dentsun/allowance/internal/purchases"
	"github.com/Dentsun/allowance/internal/wallet"
)

const maxListItems = 100

// ruleValues is the stored form of an agent's rules.
type ruleValues struct {
	perPurchase, daily int64
	anySeller          bool
	blocked, sellers   []string
	// confirmAbove is the confirm setting in micros: nil never asks, 0 always asks, N asks above N. equal leaves it out:
	// the issuer never sees it, so changing it does not raise the rules version.
	confirmAbove *int64
}

func ruleValuesOf(r db.Rule, sellers []string) ruleValues {
	return ruleValues{r.PerPurchaseMicro, r.DailyMicro, r.AnySeller, r.BlockedCategories, sellers, r.ConfirmAboveMicro}
}

// normalizeAll normalizes every item, drops duplicates and sorts, so equal sets compare equal.
func normalizeAll(items []string, normalize func(string) (string, error)) ([]string, bool) {
	if len(items) > maxListItems {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		n, err := normalize(item)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out), true
}

func agentBody(a db.Agent, r ruleValues, version int64) Agent {
	var expires *time.Time
	if a.ExpiresAt != nil {
		utc := a.ExpiresAt.UTC()
		expires = &utc
	}
	confirm, confirmAbove := confirmOf(r.confirmAbove)
	return Agent{
		Id: a.ID, Name: a.Name, Status: AgentStatus(a.Status), WalletAddress: a.WalletAddress, WalletCustody: WalletCustody(a.WalletCustody), KeyPrefix: a.KeyPrefix,
		ExpiresAt: expires, CreatedAt: a.CreatedAt.UTC(),
		Rules: Rules{
			PerPurchase: money.Format(r.perPurchase), Daily: money.Format(r.daily), AnySeller: r.anySeller,
			BlockedCategories: orEmpty(r.blocked), AllowedSellers: orEmpty(r.sellers), Confirm: confirm, ConfirmAbove: confirmAbove, Version: version,
		},
	}
}

// agentWithKey adds the plaintext key, which only the create and rotate replies carry.
type agentWithKey struct {
	Agent
	Key string `json:"key"`
}

// loadAgent reads an agent's rules and sellers into the reply shape.
func loadAgent(r *http.Request, q *db.Queries, a db.Agent) (Agent, error) {
	rules, err := q.GetRules(r.Context(), a.ID)
	if err != nil {
		return Agent{}, err
	}
	sellers, err := q.ListAllowedSellers(r.Context(), a.ID)
	if err != nil {
		return Agent{}, err
	}
	return agentBody(a, ruleValuesOf(rules, sellers), rules.Version), nil
}

// CreateAgent creates an agent, its rules and its wallet in the request transaction, and returns the key once.
func (s *server) CreateAgent(w http.ResponseWriter, r *http.Request, _ CreateAgentParams) {
	var in AgentCreate
	if !decodeJSON(w, r, &in) {
		return
	}
	name, nameErr := agents.NormalizeName(in.Name)
	perPurchase, ppErr := money.Parse(in.Rules.PerPurchase)
	daily, dailyErr := money.Parse(in.Rules.Daily)
	sellers, sellersOK := normalizeAll(deref(in.Rules.AllowedSellers), agents.NormalizeHost)
	blocked, blockedOK := normalizeAll(deref(in.Rules.BlockedCategories), agents.NormalizeCategory)
	pastExpiry := in.ExpiresAt != nil && !in.ExpiresAt.After(s.clock.Now())
	confirm, confirmGiven, confirmOK := parseConfirm(in.Rules.Confirm, in.Rules.ConfirmAbove)
	custody, address, walletOK := walletOf(in.Wallet)
	if nameErr != nil || ppErr != nil || dailyErr != nil || !sellersOK || !blockedOK || pastExpiry || !confirmOK || !walletOK {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	switch {
	case custody == agents.CustodyProvider && s.custody == nil:
		writeError(w, http.StatusConflict, reasonCustodyNotOffered)
		return
	case custody == agents.CustodyOwner && confirmGiven && !isAlways(confirm):
		writeError(w, http.StatusUnprocessableEntity, reasonConfirmAlways)
		return
	case custody == agents.CustodyOwner, !confirmGiven && s.realMoney:
		confirm = new(int64) // an owner-held wallet, or real money on: a new agent asks its owner about every purchase
	}
	rules := ruleValues{perPurchase, daily, in.Rules.AnySeller != nil && *in.Rules.AnySeller, blocked, sellers, confirm}

	key, err := agents.NewKey()
	if err != nil {
		writeInternal(w, r, "create agent: generate key", err)
		return
	}
	// Made here, not by the database: a provider-held agent's account is named by it (ADR 0102).
	agentID, err := uuid.NewV7()
	if err != nil {
		writeInternal(w, r, "create agent: make the ID", err)
		return
	}
	// Only a gateway-held wallet has a key; an owner-held one is the owner's address and nothing more (ADR 0099), and a
	// provider-held one is an account at the provider (ADR 0102).
	var ref *string
	var keyEnc []byte
	switch custody {
	case agents.CustodyGateway:
		wk, err := wallet.NewKey()
		if err != nil {
			writeInternal(w, r, "create agent: generate wallet", err)
			return
		}
		id := uuid.NewString()
		ref, address = &id, wk.Address
		keyEnc, err = wallet.SealKey(s.wallets, *ref, wk.Private)
		clear(wk.Private)
		if err != nil {
			writeInternal(w, r, "create agent: seal wallet key", err)
			return
		}
	case agents.CustodyProvider:
		// Before the first write: while the provider answers, the request holds only its own idempotency claim row.
		providerAddress, providerRef, err := s.custody.CreateAccount(r.Context(), agentID)
		switch {
		case errors.Is(err, wallet.ErrProviderUnavailable):
			slog.WarnContext(r.Context(), "create agent: the custody provider did not answer", "error", err)
			writeError(w, http.StatusBadGateway, reasonCustodyUnavailable)
			return
		case err != nil:
			writeInternal(w, r, "create agent: custody provider", err)
			return
		}
		ref, address = &providerRef, providerAddress
	}

	q := s.q(r)
	owner, _ := ownerFrom(r.Context())
	var expires *time.Time
	if in.ExpiresAt != nil {
		utc := in.ExpiresAt.UTC()
		expires = &utc
	}
	agent, err := q.CreateAgent(r.Context(), db.CreateAgentParams{
		OwnerID: owner, Name: name, KeyHash: key.Hash, KeyPrefix: key.Prefix,
		WalletAddress: address, WalletKeyRef: ref, WalletCustody: custody, ExpiresAt: expires, ID: &agentID,
	})
	if err == nil && keyEnc != nil {
		err = q.CreateWalletKey(r.Context(), db.CreateWalletKeyParams{Ref: *ref, AgentID: agent.ID, KeyEnc: keyEnc})
	}
	var row db.Rule
	if err == nil {
		row, err = q.CreateRules(r.Context(), db.CreateRulesParams{
			AgentID: agent.ID, PerPurchaseMicro: perPurchase, DailyMicro: daily, AnySeller: rules.anySeller, BlockedCategories: blocked,
		})
	}
	if err == nil && confirm != nil {
		row, err = q.SetRulesConfirm(r.Context(), db.SetRulesConfirmParams{AgentID: agent.ID, ConfirmAboveMicro: confirm})
	}
	for _, host := range sellers {
		if err != nil {
			break
		}
		err = q.AddAllowedSeller(r.Context(), db.AddAllowedSellerParams{AgentID: agent.ID, Host: host})
	}
	// Last, so the day row it locks is held only until the commit.
	if err == nil && s.faucet != nil {
		err = s.grantFaucet(r.Context(), q, agent.ID)
	}
	if isConstraint(err, "agents_wallet_address_key") {
		writeError(w, http.StatusConflict, reasonWalletAddressTaken)
		return
	}
	if err != nil {
		writeInternal(w, r, "create agent: insert", err)
		return
	}
	writeJSON(w, http.StatusCreated, agentWithKey{agentBody(agent, rules, row.Version), key.Plain})
}

// ListAgents returns the owner's agents with their rules. With include=balances it also reads each agent's balances
// (ADR 0058); without it, it makes no chain or issuer call.
func (s *server) ListAgents(w http.ResponseWriter, r *http.Request, params ListAgentsParams) {
	if params.Include != nil && !params.Include.Valid() {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	list, err := q.ListAgentsForOwner(r.Context(), owner)
	if err != nil {
		writeInternal(w, r, "list agents", err)
		return
	}
	rules, err := q.ListRulesForOwner(r.Context(), owner)
	if err != nil {
		writeInternal(w, r, "list agents: rules", err)
		return
	}
	hosts, err := q.ListAllowedSellersForOwner(r.Context(), owner)
	if err != nil {
		writeInternal(w, r, "list agents: sellers", err)
		return
	}
	sellers := map[uuid.UUID][]string{}
	for _, h := range hosts {
		sellers[h.AgentID] = append(sellers[h.AgentID], h.Host)
	}
	byAgent := map[uuid.UUID]db.Rule{}
	for _, rule := range rules {
		byAgent[rule.AgentID] = rule
	}
	out := make([]Agent, 0, len(list))
	for _, a := range list {
		rule := byAgent[a.ID]
		out = append(out, agentBody(a, ruleValuesOf(rule, sellers[a.ID]), rule.Version))
	}
	if params.Include != nil && s.balances != nil {
		today, err := q.ListTodayForOwner(r.Context(), db.ListTodayForOwnerParams{OwnerID: owner, Day: usageDay(s.clock.Now())})
		if err != nil {
			writeInternal(w, r, "list agents: today", err)
			return
		}
		splits := make(map[uuid.UUID]Today, len(today))
		for _, row := range today {
			splits[row.AgentID] = todayOf(row)
		}
		read := s.balances.ReadMany(r.Context(), list)
		if r.Context().Err() != nil {
			return // the browser left mid-read: nobody is waiting for a reply and nothing failed
		}
		for i, b := range read {
			if b.Err != nil {
				// Whatever the cause, this agent's wallet is unread and the list still answers for the others.
				slog.WarnContext(r.Context(), "list agents: balances unavailable", "agent_id", list[i].ID, "error", b.Err)
				continue
			}
			out[i].Balances = &AgentBalances{Wallet: walletBalanceOf(list[i], b.Balances), Card: cardBalanceOf(b.Balances), Today: splits[list[i].ID]}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// GetAgent returns one of the owner's agents.
func (s *server) GetAgent(w http.ResponseWriter, r *http.Request, id Id) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.GetAgentForOwner(r.Context(), db.GetAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	body, err := loadAgent(r, q, agent)
	if err != nil {
		writeInternal(w, r, "get agent", err)
		return
	}
	w.Header().Set("ETag", sellersETag(body.Rules.AllowedSellers))
	writeJSON(w, http.StatusOK, body)
}

// sellersETag is a strong entity tag over the sorted allowed-seller list, the only part of the rules that a whole-list
// write can lose (ADR 0071).
func sellersETag(sellers []string) string {
	sum := sha256.Sum256([]byte(strings.Join(sellers, "\n")))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// ifMatches reports whether an If-Match header lets a change through to a list with this ETag. No header always does.
func ifMatches(header *string, etag string) bool {
	if header == nil {
		return true
	}
	for tag := range strings.SplitSeq(*header, ",") {
		if tag = strings.TrimSpace(tag); tag == "*" || tag == etag {
			return true
		}
	}
	return false
}

// UpdateAgent merges rule changes into the agent's rules and freezes or unfreezes it.
func (s *server) UpdateAgent(w http.ResponseWriter, r *http.Request, id Id, params UpdateAgentParams) {
	var in AgentUpdate
	if !decodeJSON(w, r, &in) {
		return
	}
	patch := in.Rules
	if in.Frozen == nil && (patch == nil || *patch == (RulesPatch{})) {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	if agent.Status == agents.StatusClosed {
		writeError(w, http.StatusConflict, reasonAgentClosed)
		return
	}
	row, err := q.GetRules(r.Context(), agent.ID)
	var sellers []string
	if err == nil {
		sellers, err = q.ListAllowedSellers(r.Context(), agent.ID)
	}
	if err != nil {
		writeInternal(w, r, "update agent: read rules", err)
		return
	}
	if !ifMatches(params.IfMatch, sellersETag(sellers)) {
		writeError(w, http.StatusPreconditionFailed, reasonPreconditionFailed)
		return
	}
	current := ruleValuesOf(row, sellers)
	next, ok := mergeRules(current, patch)
	if !ok {
		writeError(w, http.StatusBadRequest, reasonInvalidRequest)
		return
	}
	if agent.WalletCustody == agents.CustodyOwner && !isAlways(next.confirmAbove) {
		writeError(w, http.StatusUnprocessableEntity, reasonConfirmAlways)
		return
	}
	if !next.equal(current) {
		row, err = q.UpdateRules(r.Context(), db.UpdateRulesParams{
			AgentID: agent.ID, PerPurchaseMicro: next.perPurchase, DailyMicro: next.daily, AnySeller: next.anySeller, BlockedCategories: orEmpty(next.blocked),
		})
		if err == nil && !slices.Equal(next.sellers, current.sellers) {
			err = q.DeleteAllowedSellers(r.Context(), agent.ID)
			for _, host := range next.sellers {
				if err != nil {
					break
				}
				err = q.AddAllowedSeller(r.Context(), db.AddAllowedSellerParams{AgentID: agent.ID, Host: host})
			}
		}
	}
	// Its own statement: the issuer never sees the confirm setting, so changing it leaves the rules version alone.
	if err == nil && !equalConfirm(next.confirmAbove, current.confirmAbove) {
		row, err = q.SetRulesConfirm(r.Context(), db.SetRulesConfirmParams{AgentID: agent.ID, ConfirmAboveMicro: next.confirmAbove})
	}
	if err == nil && in.Frozen != nil {
		status := agents.StatusActive
		if *in.Frozen {
			status = agents.StatusFrozen
		}
		agent, err = q.SetAgentStatus(r.Context(), db.SetAgentStatusParams{ID: agent.ID, Status: status})
	}
	if err != nil {
		writeInternal(w, r, "update agent: write", err)
		return
	}
	s.reconcileAfterCommit(r, agent.ID)
	writeJSON(w, http.StatusOK, agentBody(agent, next, row.Version))
}

// CloseAgent closes an agent: its key stops working, and the row, rules and wallet key stay. Closing twice changes nothing.
// A card link goes to closing in the same transaction, and the issuer is asked to close its agent once that is committed.
func (s *server) CloseAgent(w http.ResponseWriter, r *http.Request, id Id, _ CloseAgentParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	if agent.Status != agents.StatusClosed {
		agent, err = q.SetAgentStatus(r.Context(), db.SetAgentStatusParams{ID: agent.ID, Status: agents.StatusClosed})
		if err == nil {
			err = purchases.RejectWaitingIn(r.Context(), q, s.clock.Now(), agent.ID)
		}
		if err == nil {
			if _, err = q.StartOffboarding(r.Context(), agent.ID); errors.Is(err, pgx.ErrNoRows) {
				err = nil // no link, or it is closing already
			}
		}
		if err != nil {
			writeInternal(w, r, "close agent", err)
			return
		}
	}
	s.reconcileAfterCommit(r, agent.ID)
	body, err := loadAgent(r, q, agent)
	if err != nil {
		writeInternal(w, r, "close agent: read", err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// RotateAgentKey replaces the agent's key at once and returns the new one once.
func (s *server) RotateAgentKey(w http.ResponseWriter, r *http.Request, id Id, _ RotateAgentKeyParams) {
	owner, _ := ownerFrom(r.Context())
	q := s.q(r)
	agent, err := q.LockAgentForOwner(r.Context(), db.LockAgentForOwnerParams{ID: id, OwnerID: owner})
	if !agentFound(w, r, err) {
		return
	}
	if agent.Status == agents.StatusClosed {
		writeError(w, http.StatusConflict, reasonAgentClosed)
		return
	}
	key, err := agents.NewKey()
	if err == nil {
		agent, err = q.SetAgentKey(r.Context(), db.SetAgentKeyParams{ID: agent.ID, KeyHash: key.Hash, KeyPrefix: key.Prefix})
	}
	var body Agent
	if err == nil {
		body, err = loadAgent(r, q, agent)
	}
	if err != nil {
		writeInternal(w, r, "rotate agent key", err)
		return
	}
	writeJSON(w, http.StatusOK, agentWithKey{body, key.Plain})
}

// walletOf reads the optional wallet object: its custody kind and, for an owner-held wallet, the owner's address in
// checksummed form. ok is false for an unknown kind, an owner-held wallet without a valid address, and an address with
// any other kind.
func walletOf(in *WalletInput) (custody, address string, ok bool) {
	switch {
	case in == nil:
		return agents.CustodyGateway, "", true
	case !in.Custody.Valid():
		return "", "", false
	case in.Custody != WalletCustodyOwner:
		return string(in.Custody), "", in.Address == nil
	case in.Address == nil || *in.Address == "": // the withdrawal rule takes "" as "no address"; an owner-held wallet needs one
		return "", "", false
	}
	address, err := owners.NormalizeDeliveryAddress(*in.Address)
	return agents.CustodyOwner, address, err == nil
}

func isAlways(confirmAbove *int64) bool { return confirmAbove != nil && *confirmAbove == 0 }

// agentFound answers 404 or 500 for a failed agent lookup and reports whether the handler may go on.
func agentFound(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, reasonNotFound)
	default:
		writeInternal(w, r, "find agent", err)
	}
	return false
}

// mergeRules applies a patch to the current rules. It reports false when a value is invalid.
func mergeRules(cur ruleValues, p *RulesPatch) (ruleValues, bool) {
	if p == nil {
		return cur, true
	}
	var err error
	if p.PerPurchase != nil {
		if cur.perPurchase, err = money.Parse(*p.PerPurchase); err != nil {
			return cur, false
		}
	}
	if p.Daily != nil {
		if cur.daily, err = money.Parse(*p.Daily); err != nil {
			return cur, false
		}
	}
	if p.AnySeller != nil {
		cur.anySeller = *p.AnySeller
	}
	ok := true
	if p.BlockedCategories != nil {
		cur.blocked, ok = normalizeAll(*p.BlockedCategories, agents.NormalizeCategory)
	}
	if ok && p.AllowedSellers != nil {
		cur.sellers, ok = normalizeAll(*p.AllowedSellers, agents.NormalizeHost)
	}
	if ok {
		if confirm, given, valid := parseConfirm(p.Confirm, p.ConfirmAbove); !valid {
			ok = false
		} else if given {
			cur.confirmAbove = confirm
		}
	}
	return cur, ok
}

func (a ruleValues) equal(b ruleValues) bool {
	return a.perPurchase == b.perPurchase && a.daily == b.daily && a.anySeller == b.anySeller &&
		slices.Equal(a.blocked, b.blocked) && slices.Equal(a.sellers, b.sellers)
}

func deref(s *[]string) []string {
	if s == nil {
		return nil
	}
	return *s
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
