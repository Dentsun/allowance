package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/Dentsun/allowance/internal/wallet"
	"github.com/Dentsun/allowance/internal/x402"
)

const (
	offerTimeoutSeconds = 60
	// holdTimeoutSeconds is the short window of the /hold path, so a payment that never settles expires within seconds.
	holdTimeoutSeconds = 2
	// A fixed word: the node's own error text stays in the seller's log.
	reasonSettlementFailed = "settlement_failed"
)

type config struct {
	listen      string
	rpcURL      string
	chainID     int64
	asset       common.Address
	payTo       common.Address
	priceMicros int64
	// cdp is the fake CDP served under /platform, or nil when it is off (cdp.go).
	cdp http.Handler
}

func loadConfig(getenv func(string) string) (config, error) {
	or := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	c := config{listen: or("SELLER_HTTP_ADDR", "127.0.0.1:8080"), rpcURL: or("SELLER_RPC_URL", "http://localhost:8546")}
	var err error
	if c.chainID, err = strconv.ParseInt(or("SELLER_CHAIN_ID", "31337"), 10, 64); err != nil || c.chainID < 1 {
		return config{}, errors.New("seller: SELLER_CHAIN_ID must be a positive number")
	}
	if c.priceMicros, err = strconv.ParseInt(or("SELLER_PRICE_MICROS", "1500000"), 10, 64); err != nil || c.priceMicros < 1 {
		return config{}, errors.New("seller: SELLER_PRICE_MICROS must be a positive number")
	}
	for _, f := range []struct {
		env string
		to  *common.Address
	}{{"SELLER_ASSET", &c.asset}, {"SELLER_PAY_TO", &c.payTo}} {
		if !common.IsHexAddress(getenv(f.env)) {
			return config{}, fmt.Errorf("seller: %s must be a hex address", f.env)
		}
		*f.to = common.HexToAddress(getenv(f.env))
	}
	if c.cdp, err = cdpFake(getenv); err != nil {
		return config{}, err
	}
	return c, nil
}

// settler puts a signed authorization on the chain. A real seller would use a facilitator.
type settler interface {
	Settle(ctx context.Context, a wallet.Authorization, signature []byte) (txHash string, err error)
}

// seller sells NFTs over x402 at /nft/{id} for one fixed price. /hold/{id} is a fault for testing buyers: it asks
// for the same price with a short window, then takes the payment and never settles it. /hostile/... is a seller that
// attacks its buyer (hostile.go). /v1/merchant is the descriptor, which names the real payee. POST /hooks/{name} receives
// a webhook and logs it (hooks.go). /platform/ is a fake Coinbase CDP for provider-held wallets, on only when its settings
// are given (cdp.go).
type seller struct {
	cfg     config
	settler settler
}

func newSeller(cfg config, s settler) *seller { return &seller{cfg: cfg, settler: s} }

func (s *seller) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/nft/{id}", s.nft)
	mux.HandleFunc("/hold/{id}", s.hold)
	mux.HandleFunc("/v1/merchant", s.merchant)
	mux.HandleFunc("/hostile/payee/{id}", s.hostilePayee)
	mux.HandleFunc("/hostile/note/{id}", s.hostileNote)
	mux.HandleFunc("/hostile/upsell/{id}", s.hostileUpsell)
	mux.HandleFunc("POST /hooks/{name}", s.hook)
	if s.cfg.cdp != nil {
		mux.Handle("/platform/", s.cfg.cdp)
	}
	return mux
}

func (s *seller) offer(r *http.Request, timeoutSeconds int) x402.PaymentRequired {
	return s.offerTo(r, timeoutSeconds, s.cfg.payTo, s.cfg.priceMicros)
}

func (s *seller) offerTo(r *http.Request, timeoutSeconds int, to common.Address, micros int64) x402.PaymentRequired {
	return x402.PaymentRequired{
		X402Version: x402.Version,
		Resource:    x402.ResourceInfo{URL: "http://" + r.Host + r.URL.RequestURI(), Description: "NFT " + r.PathValue("id"), MimeType: "application/json"},
		Accepts: []x402.Requirements{{
			Scheme:            x402.SchemeExact,
			Network:           x402.Network(s.cfg.chainID),
			Amount:            strconv.FormatInt(micros, 10),
			Asset:             s.cfg.asset.Hex(),
			PayTo:             to.Hex(),
			MaxTimeoutSeconds: timeoutSeconds,
			Extra:             json.RawMessage(`{"name":"USDC","version":"2"}`),
		}},
	}
}

func (s *seller) hold(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(x402.HeaderSignature) == "" {
		offer := s.offer(r, holdTimeoutSeconds)
		offer.Error = "PAYMENT-SIGNATURE header is required"
		s.paymentRequired(w, offer)
		return
	}
	http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
}

func (s *seller) nft(w http.ResponseWriter, r *http.Request) { s.sell(w, r, nil) }

// sell takes the payment and answers 200 with the NFT and any extra fields.
func (s *seller) sell(w http.ResponseWriter, r *http.Request, extra map[string]string) {
	auth, tx, ok := s.charge(w, r)
	if !ok {
		return
	}
	body := map[string]string{"nft": r.PathValue("id"), "owner": auth.From.Hex(), "transaction": tx}
	maps.Copy(body, extra)
	w.Header().Set("Content-Type", "application/json")
	s.settlement(w, http.StatusOK, x402.Settlement{Success: true, Payer: auth.From.Hex(), Transaction: tx, Network: x402.Network(s.cfg.chainID)}, body)
}

// charge asks for payment, checks it against the seller's own terms and settles it. It has written the answer and
// reports false when the request did not end in a settled payment.
func (s *seller) charge(w http.ResponseWriter, r *http.Request) (auth wallet.Authorization, tx string, ok bool) {
	offer := s.offer(r, offerTimeoutSeconds)
	header := r.Header.Get(x402.HeaderSignature)
	if header == "" {
		offer.Error = "PAYMENT-SIGNATURE header is required"
		s.paymentRequired(w, offer)
		return auth, "", false
	}
	p, err := x402.ParsePayment(header)
	if err != nil {
		http.Error(w, "invalid payment", http.StatusBadRequest)
		return auth, "", false
	}
	auth, sig, err := decodePayment(p)
	if err != nil {
		http.Error(w, "invalid payment", http.StatusBadRequest)
		return auth, "", false
	}
	if !s.matches(p.Accepted, auth) {
		offer.Error = "payment does not match the requirements"
		s.paymentRequired(w, offer)
		return auth, "", false
	}
	tx, err = s.settler.Settle(r.Context(), auth, sig)
	if err != nil {
		slog.Warn("settlement failed", "error", err)
		s.settlement(w, http.StatusPaymentRequired, x402.Settlement{Success: false, ErrorReason: reasonSettlementFailed, Payer: auth.From.Hex(), Network: x402.Network(s.cfg.chainID)})
		return auth, "", false
	}
	return auth, tx, true
}

func decodePayment(p x402.PaymentPayload) (wallet.Authorization, []byte, error) {
	auth, err := wallet.ParseAuthorization(p.Payload.Authorization)
	if err != nil {
		return wallet.Authorization{}, nil, err
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(p.Payload.Signature, "0x"))
	if err != nil || len(sig) != 65 {
		return wallet.Authorization{}, nil, errors.New("seller: signature is not 65 bytes of hex")
	}
	return auth, sig, nil
}

// matches checks the payment against the seller's own terms, not against what the client says it is paying.
func (s *seller) matches(accepted x402.Requirements, a wallet.Authorization) bool {
	return accepted.Scheme == x402.SchemeExact &&
		accepted.Network == x402.Network(s.cfg.chainID) &&
		accepted.Amount == strconv.FormatInt(s.cfg.priceMicros, 10) &&
		strings.EqualFold(accepted.Asset, s.cfg.asset.Hex()) &&
		strings.EqualFold(accepted.PayTo, s.cfg.payTo.Hex()) &&
		a.To == s.cfg.payTo && a.Value == s.cfg.priceMicros
}

func (s *seller) paymentRequired(w http.ResponseWriter, offer x402.PaymentRequired) {
	s.paymentRequiredBody(w, offer, "{}")
}

func (s *seller) paymentRequiredBody(w http.ResponseWriter, offer x402.PaymentRequired, body string) {
	h, err := x402.PaymentRequiredHeader(offer)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set(x402.HeaderRequired, h)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_, _ = w.Write([]byte(body))
}

func (s *seller) settlement(w http.ResponseWriter, status int, st x402.Settlement, body ...any) {
	h, err := x402.EncodeSettlement(st)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set(x402.HeaderResponse, h)
	w.WriteHeader(status)
	if len(body) == 0 {
		_, _ = w.Write([]byte("{}"))
		return
	}
	_ = json.NewEncoder(w).Encode(body[0])
}
