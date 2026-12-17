// Package purchases runs an agent's payments and settles the purchases they leave behind: Pay asks an x402 seller,
// reserves, signs and pays from the wallet; Checkout reads a shop's checkout session, reserves, swaps the agent's card
// for a one-time token and completes the session; and the Reconciler finishes any purchase a crash or a timeout left
// open. Every outside effect is written down before the next one happens, and every status change is a
// compare-and-set, so one request ID (or one checkout attempt) pays at most once.
package purchases

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/budget"
	"github.com/Dentsun/allowance/internal/clock"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/events"
	"github.com/Dentsun/allowance/internal/reasons"
	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

// ErrInvalidInput means the request was refused before anything was sent or written.
var ErrInvalidInput = errors.New("purchases: invalid input")

// ErrRequestIDReused means the request ID was already used for another method, URL or body (ADR 0067). Nothing was
// paid and no purchase was written or changed.
var ErrRequestIDReused = errors.New("purchases: request ID reused for a different request")

const (
	maxURLBytes      = 2048
	maxBodyBytes     = 64 << 10
	dbTimeout        = 5 * time.Second // every write after the payment is signed, and each chain read
	secondCallSlack  = 5 * time.Second // the second request may run this long past the signed window
	settleSlack      = 10 * time.Second
	defaultPollEvery = time.Second
	defaultAwaitFor  = 75 * time.Second
)

// Chain is the part of wallet.Chain the flow uses; tests wrap the real one to inject faults.
type Chain interface {
	Domain(ctx context.Context) (wallet.Domain, error)
	SignX402(ctx context.Context, ref, from string, req x402.Requirements, id uuid.UUID) (x402.ExactEVMPayload, error)
	SignAuthorization(ctx context.Context, ref string, a wallet.Authorization) ([]byte, error)
	AuthorizationUsed(ctx context.Context, from string, nonce [32]byte) (bool, error)
	Invalidate(address string)
}

// Settings are the gateway-wide choices the flows need: the one chain and token the wallet pays on, the seller hosts
// that may be called over plain http, the payment providers a card may be sent to, and where card numbers are opened.
type Settings struct {
	ChainID   int64
	Token     common.Address
	HTTPHosts []string
	// Local turns off the address check on seller hosts the agent names. Outside local mode a host on neither HTTPHosts
	// nor PrivateHosts is refused at connect time when it resolves to a non-public address (ADR 0098).
	Local        bool
	PrivateHosts []string
	// PaymentProviders maps a shop's provider name to the provider's base URL. A card goes nowhere else (P5).
	PaymentProviders map[string]string
	// Cards opens an agent's card number. Nil means no card is offered, and every checkout has no funding source.
	Cards CardOpener
	// Relayer sends withdrawals and faucet grants and pays their gas. Nil means withdrawals are off.
	Relayer wallet.Relayer
	// Faucet reads and signs for the faucet pool at FaucetPool: a Chain whose signer holds the pool key (ADR 0055). Nil,
	// or a nil Relayer, fails every pending grant with pool_empty.
	Faucet     *wallet.Chain
	FaucetPool common.Address
	// ConfirmWait is how long a purchase waits for its owner's confirmation. Zero means 15 minutes (ADR 0090).
	ConfirmWait time.Duration
}

// CardOpener opens the card number sealed on an agent's issuer link and says whether the gateway still offers the
// issuer a connection belongs to; *links.Service is the real one.
type CardOpener interface {
	OpenCard(link db.AgentIssuerLink) (string, error)
	Offers(issuer string) bool
}

// Service runs pay requests.
type Service struct {
	pool       *pgxpool.Pool
	clock      clock.Clock
	budget     *budget.Service
	chain      Chain
	sealer     wallet.Keystore
	network    string
	asset      string
	httpHosts  []string
	providers  map[string]string
	cards      CardOpener
	relayer    wallet.Relayer
	faucet     *wallet.Chain
	faucetPool common.Address
	client     *http.Client // for the hosts in trusted and the operator's own URLs
	guarded    *http.Client // for every other host: the same client in local mode
	trusted    []string
	fpKey      []byte

	// PollEvery is how often a waiting call looks again: for the chain to answer, or for another call's purchase.
	PollEvery time.Duration
	// AwaitFor is how long a duplicate call waits for the purchase it found before it answers pending.
	AwaitFor time.Duration
	// ConfirmWait is how long a purchase waits for its owner's confirmation; a deadline is fixed when the purchase parks.
	ConfirmWait time.Duration
}

// NewService returns a Service. sealer seals each signed payment before it is stored. fpKey keys the fingerprint
// of each pay request, which tells a replay from a request ID reused for another request (ADR 0067).
func NewService(pool *pgxpool.Pool, clk clock.Clock, b *budget.Service, chain Chain, sealer wallet.Keystore, fpKey []byte, cfg Settings) *Service {
	s := &Service{
		pool: pool, clock: clk, budget: b, chain: chain, sealer: sealer, fpKey: fpKey,
		network: x402.Network(cfg.ChainID), asset: cfg.Token.Hex(), httpHosts: cfg.HTTPHosts, client: newSellerClient(nil),
		trusted:   slices.Concat(cfg.HTTPHosts, cfg.PrivateHosts),
		providers: cfg.PaymentProviders, cards: cfg.Cards, relayer: cfg.Relayer, faucet: cfg.Faucet, faucetPool: cfg.FaucetPool,
		PollEvery: defaultPollEvery, AwaitFor: defaultAwaitFor, ConfirmWait: cmp.Or(cfg.ConfirmWait, defaultConfirmWait),
	}
	s.guarded = s.client
	if !cfg.Local {
		s.guarded = newSellerClient(guardedDialer.DialContext)
	}
	return s
}

// Input is a pay request. It holds no amount, payee or address: those come from the seller's 402 and the owner's record.
type Input struct {
	URL       string
	RequestID string
	Method    string // empty means GET
	Body      string
	TaskID    *uuid.UUID // the agent's open task, nil when it has none
}

// request is an Input that passed validation, or one call the gateway makes to a seller.
type request struct {
	id, url, host, method, body string
	origin                      string // scheme and host with port, where the seller's descriptor is read
	descKey                     string // the host and effective port, which key the stored descriptor
	header                      http.Header
	operator                    bool // the URL is from the operator's configuration, never the agent: not guarded
}

func (s *Service) validate(in Input) (request, error) {
	r, _, err := s.sellerURL(in.URL)
	if err != nil {
		return request{}, err
	}
	r.id, r.method, r.body = in.RequestID, in.Method, in.Body
	if r.method == "" {
		r.method = http.MethodGet
	}
	if !slices.Contains([]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, r.method) ||
		len(in.Body) > maxBodyBytes || !validRequestID(in.RequestID) {
		return request{}, ErrInvalidInput
	}
	return r, nil
}

// sellerURL checks a URL the agent gave for a seller: https with a host name and no user information, or plain http to
// a configured seller host. It fills the request's URL, host, origin and descriptor key.
func (s *Service) sellerURL(raw string) (request, *url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxURLBytes || u.User != nil {
		return request{}, nil, ErrInvalidInput
	}
	host, err := agents.NormalizeHost(u.Hostname())
	plainHTTPOK := u.Scheme == "http" && slices.Contains(s.httpHosts, host)
	if err != nil || (u.Scheme != "https" && !plainHTTPOK) {
		return request{}, nil, ErrInvalidInput
	}
	r := request{url: raw, host: host, origin: u.Scheme + "://" + u.Host}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	r.descKey = net.JoinHostPort(host, port)
	return r, u, nil
}

// validRequestID accepts 1 to 255 printable ASCII characters, with no space.
func validRequestID(id string) bool {
	if id == "" || len(id) > 255 {
		return false
	}
	for i := range len(id) {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

// fingerprint is the HMAC of the request as the agent sent it: the method, the URL and the body before any delivery
// rewrite, without the task ID (ADR 0067). The separators cannot be forged: url.Parse rejects control characters.
func (s *Service) fingerprint(r request) []byte {
	mac := hmac.New(sha256.New, s.fpKey)
	mac.Write([]byte(r.method + "\n" + r.url + "\n"))
	mac.Write([]byte(r.body))
	return mac.Sum(nil)
}

// sameRequest reports whether a stored fingerprint matches fp. A row with none (from before ADR 0067, or a checkout) matches any.
func sameRequest(stored, fp []byte) bool {
	return len(stored) == 0 || hmac.Equal(stored, fp)
}

// Pay runs the x402 flow for an authenticated agent. It returns an error only for ErrInvalidInput, for
// ErrRequestIDReused and for internal faults; a decline, a seller that did not ask for payment and a payment still
// settling are Results. A call that arrives while another with the same request is in flight waits for it and
// returns its result.
func (s *Service) Pay(ctx context.Context, agent db.Agent, in Input) (Result, error) {
	r, err := s.validate(in)
	if err != nil {
		return Result{}, err
	}
	fp := s.fingerprint(r)
	switch p, err := db.New(s.pool).GetPurchaseByRequest(ctx, db.GetPurchaseByRequestParams{AgentID: agent.ID, DedupeKey: r.id}); {
	case err == nil && !sameRequest(p.RequestHash, fp):
		return Result{}, ErrRequestIDReused
	case err == nil:
		return s.await(ctx, p.ID)
	case !errors.Is(err, pgx.ErrNoRows):
		return Result{}, err
	}

	desc, refusal, err := s.descriptor(ctx, r)
	switch {
	case err != nil:
		return Result{}, err
	case refusal != "":
		return unrecorded(refusal), nil
	}
	if desc.DeliverTo && r.method == http.MethodPost {
		if r.body, err = s.deliveryBody(ctx, agent); err != nil {
			return Result{}, err
		}
	}

	reply, err := s.call(ctx, r, "", firstCallTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return unrecorded(reasons.FromTransport(err)), nil
	}
	if reply.status != http.StatusPaymentRequired {
		resp := reply.response()
		return Result{Status: StatusFree, SellerResponse: &resp, Message: "The seller did not ask for payment, so nothing was paid."}, nil
	}
	required, err := x402.ParsePaymentRequired(reply.header.Get(x402.HeaderRequired))
	if err != nil {
		return unrecorded(reasons.SellerError), nil
	}
	option, ok := required.Select(s.network, s.asset)
	if !ok {
		return unrecorded(reasons.SellerError), nil
	}
	amount, err := option.AmountMicro()
	if err != nil {
		return unrecorded(reasons.SellerError), nil
	}
	// The domain read warms the chain client, so an outage shows here, before anything is stored. A node that hangs
	// is cut off at the bound, so the caller hears processor_unavailable and not its own timeout.
	dom, err := s.domain(ctx)
	if err != nil {
		return s.chainDown(ctx, "domain", err)
	}

	out, err := s.budget.Reserve(ctx, budget.Request{
		AgentID: agent.ID, DedupeKey: r.id, Rail: "x402", Source: "wallet", SellerHost: r.host, Category: desc.Category, Currency: "USDC", AmountMicro: amount,
		TaskID: in.TaskID, RequestHash: fp,
	})
	switch {
	case errors.Is(err, budget.ErrBalanceUnavailable):
		return s.chainDown(ctx, "balance", err)
	case err != nil:
		return Result{}, err
	case out.Replayed && !sameRequest(out.Purchase.RequestHash, fp):
		return Result{}, ErrRequestIDReused
	case out.Decline != nil || out.Replayed:
		return s.await(ctx, out.Purchase.ID)
	}
	id := out.Purchase.ID

	if out.Reservation.AmountMicro != amount {
		slog.ErrorContext(ctx, "pay: reservation differs from the quoted amount", "purchase_id", id)
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.Unknown})
	}
	payee, err := db.New(s.pool).GetAllowedSellerPayee(ctx, db.GetAllowedSellerPayeeParams{AgentID: agent.ID, Host: r.host})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return s.abandonOnFault(ctx, id, err)
	}
	if payee == "" {
		payee = desc.PayeeAddress
	}
	if payee != "" && !strings.EqualFold(payee, option.PayTo) {
		return s.abandon(ctx, id, budget.Decline{Reason: reasons.PaymentMismatch, Rule: RulePayee, Values: map[string]int64{"amount_micro": amount}})
	}

	if out.Confirm {
		// P7: the owner has not said yes, so nothing is signed until the flow is resumed by a confirm.
		return s.park(ctx, id, resumeState{URL: r.url, Method: r.method, Body: r.body, PayTo: option.PayTo}, ownerPayment(agent, dom, option.PayTo, amount, id), s.ConfirmWait)
	}
	if res, stopped, err := s.agentStopped(ctx, id, agent.ID, amount); stopped {
		return res, err
	}
	return s.signAndPay(ctx, agent, r, id, required, option)
}

// domain reads the token's signing domain, cut off at dbTimeout so a node that hangs does not hold the caller.
func (s *Service) domain(ctx context.Context) (wallet.Domain, error) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return s.chain.Domain(ctx)
}

// ownerPayment is what an owner-held wallet signs for a purchase, less the expiry, for the event of its park (ADR
// 0100); nil for any other wallet. payTo is the payee already checked; nothing else from the seller's reply is in it.
func ownerPayment(agent db.Agent, dom wallet.Domain, payTo string, amount int64, id uuid.UUID) *events.Payment {
	if agent.WalletCustody != agents.CustodyOwner {
		return nil
	}
	nonce := wallet.Nonce(id)
	return &events.Payment{
		From: common.HexToAddress(agent.WalletAddress).Hex(), To: common.HexToAddress(payTo).Hex(), Value: strconv.FormatInt(amount, 10),
		Nonce: hexutil.Encode(nonce[:]), Token: dom.Contract.Hex(), ChainID: dom.ChainID,
		Domain: events.PaymentDomain{Name: dom.Name, Version: dom.Version}, ValidBeforeMaxSeconds: ownerWindowMax,
	}
}

// agentStopped ends a reserved purchase whose agent is frozen, closed or expired now, with the decline a new purchase from
// it would get, before anything leaves the gateway (P8). While the agent is active it does nothing and reports false.
func (s *Service) agentStopped(ctx context.Context, id, agentID uuid.UUID, amount int64) (Result, bool, error) {
	agent, err := db.New(s.pool).GetAgent(ctx, agentID)
	if err != nil {
		res, err := s.abandonOnFault(ctx, id, err)
		return res, true, err
	}
	d := budget.AgentStopped(agent, s.clock.Now(), amount)
	if d == nil {
		return Result{}, false, nil
	}
	res, err := s.abandon(ctx, id, *d)
	return res, true, err
}

// signAndPay signs the seller's offer and sends it. It is the end of the flow for a purchase that needs no confirmation
// and the end of Resume for one that had it, unless the owner signed it.
func (s *Service) signAndPay(ctx context.Context, agent db.Agent, r request, id uuid.UUID, required x402.PaymentRequired, option x402.Requirements) (Result, error) {
	signed, err := s.chain.SignX402(ctx, wallet.KeyRef(agent.WalletKeyRef), agent.WalletAddress, option, id)
	if err != nil {
		switch {
		case errors.Is(err, wallet.ErrUnsupportedRequirements):
			return s.abandon(ctx, id, budget.Decline{Reason: reasons.SellerError})
		case errors.Is(err, wallet.ErrProviderUnavailable) && ctx.Err() == nil:
			// The custody provider did not sign: nothing was sent, so a retry is safe (ADR 0102). Its text is fixed.
			slog.WarnContext(ctx, "pay: the custody provider did not sign", "purchase_id", id, "error", err)
			return s.abandon(ctx, id, budget.Decline{Reason: reasons.ProcessorUnavailable})
		}
		return s.abandonOnFault(ctx, id, err)
	}
	return s.sendPayment(ctx, r, id, required, option, signed)
}

// sendPayment stores the signed payment, sends the request that carries it and settles the purchase.
func (s *Service) sendPayment(ctx context.Context, r request, id uuid.UUID, required x402.PaymentRequired, option x402.Requirements, signed x402.ExactEVMPayload) (Result, error) {
	paying, header, err := s.storePayment(ctx, id, required.Resource, option, signed)
	if err != nil {
		return s.abandonOnFault(ctx, id, err)
	}
	if paying == nil {
		return s.await(ctx, id) // the reconciler took the purchase, or its agent was stopped: nothing is sent
	}

	wait := time.Unix(paying.ValidBefore, 0).Add(secondCallSlack).Sub(s.clock.Now())
	paid, callErr := s.call(ctx, r, header, wait)
	if ctx.Err() != nil {
		return s.result(ctx, id) // the caller left: the reconciler settles it
	}
	rep := newPaidReply(paid, callErr)
	if err := s.storeReply(ctx, id, rep); err != nil {
		slog.ErrorContext(ctx, "pay: could not store the seller's reply; settling with it in memory", "purchase_id", id, "error", err)
	}
	return s.settle(ctx, id, *paying, rep, true)
}

// chainDown answers a read of the chain that failed before anything was stored. A caller that left is not the
// chain's fault.
func (s *Service) chainDown(ctx context.Context, what string, err error) (Result, error) {
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	slog.WarnContext(ctx, "pay: chain read failed", "read", what, "error", err)
	return unrecorded(reasons.ProcessorUnavailable), nil
}

// storePayment seals the signed payment and, in one transaction, stores it and moves the purchase to paying. The
// second request is built only after this commits, so a crash after it leaves a purchase the reconciler can
// settle. It returns nil when the purchase was no longer reserved.
func (s *Service) storePayment(ctx context.Context, id uuid.UUID, res x402.ResourceInfo, option x402.Requirements, signed x402.ExactEVMPayload) (*payment, string, error) {
	pp := x402.PaymentPayload{X402Version: x402.Version, Resource: &res, Accepted: option, Payload: signed}
	header, err := x402.EncodePayment(pp)
	if err != nil {
		return nil, "", err
	}
	plain, err := json.Marshal(pp)
	if err != nil {
		return nil, "", err
	}
	sealed, err := s.sealer.Seal(plain, []byte("purchases:"+id.String()))
	if err != nil {
		return nil, "", err
	}
	validBefore, err := strconv.ParseInt(signed.Authorization.ValidBefore, 10, 64)
	if err != nil {
		return nil, "", err
	}
	rec := payment{From: signed.Authorization.From, To: signed.Authorization.To, Nonce: signed.Authorization.Nonce, ValidBefore: validBefore}
	raw, err := json.Marshal(map[string]payment{"payment": rec})
	if err != nil {
		return nil, "", err
	}
	if ok, err := s.markPaying(ctx, id, sealed, raw); !ok || err != nil {
		return nil, "", err
	}
	return &rec, header, nil
}

// markPaying stores the sealed payment and its raw record and moves the purchase from reserved to paying, in one
// statement. It reports false when the statement refused: the purchase was no longer reserved, or its agent was stopped,
// and then the purchase is declined here so the caller's await returns at once (P8). It ignores the caller's
// cancellation: the payment exists once it is signed, so it is written down whether or not anyone is still waiting.
func (s *Service) markPaying(ctx context.Context, id uuid.UUID, sealed, raw []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	q := db.New(s.pool)
	n, err := q.MarkPurchasePaying(ctx, db.MarkPurchasePayingParams{ID: id, SignedPayment: sealed, Raw: raw, UpdatedAt: s.clock.Now()})
	if n == 1 || err != nil {
		return n == 1, err
	}
	p, err := q.GetPurchase(ctx, id)
	if err != nil || p.Status != "reserved" {
		return false, err // another settler took it
	}
	_, _, err = s.agentStopped(ctx, id, p.AgentID, p.AmountMicro)
	return false, err
}

// abandon declines a purchase that was reserved but cannot be paid, releasing its reservation in the same
// transaction, and answers from the stored row.
func (s *Service) abandon(ctx context.Context, id uuid.UUID, d budget.Decline) (Result, error) {
	raw, err := json.Marshal(map[string]budget.Decline{"decline": d})
	if err == nil {
		err = s.transition(ctx, id, transition{from: "reserved", to: "declined", reason: string(d.Reason), raw: raw})
	}
	if err != nil {
		return Result{}, err
	}
	return s.result(ctx, id)
}

// abandonOnFault logs an internal fault, releases the purchase as unknown and returns the fault only if even that
// failed. A caller that left is not a fault: the purchase stays reserved, the answer is pending, and the reconciler
// expires it, so the same request ID is not stuck on a permanent unknown.
func (s *Service) abandonOnFault(ctx context.Context, id uuid.UUID, fault error) (Result, error) {
	if ctx.Err() != nil {
		return s.result(ctx, id)
	}
	slog.ErrorContext(ctx, "pay: internal fault before the payment was stored", "purchase_id", id, "error", fault)
	res, err := s.abandon(ctx, id, budget.Decline{Reason: reasons.Unknown})
	if err != nil {
		return Result{}, errors.Join(fault, err)
	}
	return res, nil
}

// await returns the result of a purchase another call owns: it polls until the purchase is settled, the caller
// leaves or AwaitFor passes, and then answers from whatever the row says (pending while it is open).
func (s *Service) await(ctx context.Context, id uuid.UUID) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.AwaitFor)
	defer cancel()
	for {
		p, err := db.New(s.pool).GetPurchase(ctx, id)
		if ctx.Err() != nil {
			return s.result(ctx, id)
		}
		if err != nil {
			return Result{}, err
		}
		if p.Status != "reserved" && p.Status != "paying" {
			return resultFor(p), nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.PollEvery):
		}
	}
}

// result loads the purchase and builds its answer. It ignores the caller's cancellation: a caller that left
// still gets the row as it stands.
func (s *Service) result(ctx context.Context, id uuid.UUID) (Result, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	p, err := db.New(s.pool).GetPurchase(ctx, id)
	if err != nil {
		return Result{}, err
	}
	return resultFor(p), nil
}

// txHash is the form of a transaction hash in a PAYMENT-RESPONSE: 0x and 64 hex digits.
func txHash(s string) bool {
	h, ok := strings.CutPrefix(s, "0x")
	if !ok || len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}
