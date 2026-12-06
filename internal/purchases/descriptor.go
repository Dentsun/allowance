package purchases

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"

	"github.com/Dentsun/allowance/internal/agents"
	"github.com/Dentsun/allowance/internal/db"
	"github.com/Dentsun/allowance/internal/reasons"
)

const (
	descriptorPath  = "/v1/merchant"
	descriptorTTL   = time.Hour
	maxDescriptorID = 128 // longest merchant ID or API version kept
)

// merchantDescriptor is the part of the seller's GET /v1/merchant reply the gateway reads. Everything in it is
// seller text: it is checked and kept as data, and never becomes an amount, a payee the owner did not see, or an
// instruction.
type merchantDescriptor struct {
	MerchantID string `json:"merchant_id"`
	Category   string `json:"category"`
	Checkout   struct {
		APIVersion string `json:"api_version"`
	} `json:"checkout"`
	X402 *struct {
		PayTo     string `json:"pay_to"`
		DeliverTo bool   `json:"deliver_to"`
	} `json:"x402"`
}

// descriptor returns what the gateway knows about the seller's host: a stored row younger than descriptorTTL, or a
// fresh read of the seller's descriptor, stored for the next payment by any agent. A seller with no descriptor (a
// 4xx answer, apart from 408 and 429) is stored as an empty row and allowed by its host alone. A read that fails
// (transport error, 5xx, 3xx, 408, 429, or a descriptor with a bad value) returns the reason to refuse the payment
// with, and stores nothing. The fetch goes to the host and port of the URL the agent gave, and the row is keyed on
// that same host and port, so naming another port cannot write the row of the real seller.
func (s *Service) descriptor(ctx context.Context, r request) (db.SellerDescriptor, reasons.Reason, error) {
	q := db.New(s.pool)
	switch d, err := q.GetSellerDescriptor(ctx, r.descKey); {
	case err == nil && s.clock.Now().Sub(d.FetchedAt) < descriptorTTL:
		return d, "", nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return db.SellerDescriptor{}, "", err
	}
	reply, err := s.call(ctx, request{method: http.MethodGet, url: r.origin + descriptorPath}, "", firstCallTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return db.SellerDescriptor{}, "", ctx.Err()
		}
		return db.SellerDescriptor{}, reasons.FromTransport(err), nil
	}
	row := db.SellerDescriptor{Host: r.descKey, FetchedAt: s.clock.Now()}
	switch {
	case reply.status == http.StatusOK:
		var ok bool
		if row, ok = parseDescriptor(row, reply.body); !ok {
			return db.SellerDescriptor{}, reasons.SellerError, nil
		}
	case reply.status >= http.StatusBadRequest && reply.status < http.StatusInternalServerError &&
		reply.status != http.StatusRequestTimeout && reply.status != http.StatusTooManyRequests:
	default:
		if reason := reasons.FromHTTPStatus(reply.status); reason != reasons.Unknown {
			return db.SellerDescriptor{}, reason, nil
		}
		return db.SellerDescriptor{}, reasons.SellerError, nil
	}
	err = q.UpsertSellerDescriptor(ctx, db.UpsertSellerDescriptorParams(row))
	return row, "", err
}

// parseDescriptor fills row from a 200 body. A body that does not start with '{' is a page that is not a descriptor
// (a site that answers every path with HTML), so row stays empty. It reports false for a body that starts like a
// descriptor but cannot be read as one (a field of the wrong type, a reply cut short) and for one that holds a
// value the gateway would have to pass on unchecked: a category the rules cannot take, an overlong text, a payee
// that is not an address.
func parseDescriptor(row db.SellerDescriptor, body []byte) (db.SellerDescriptor, bool) {
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return row, true
	}
	var d merchantDescriptor
	if json.Unmarshal(body, &d) != nil {
		return row, false
	}
	if d.Category != "" {
		category, err := agents.NormalizeCategory(d.Category)
		if err != nil {
			return row, false
		}
		row.Category = category
	}
	if !plainText(d.MerchantID) || !plainText(d.Checkout.APIVersion) {
		return row, false
	}
	row.MerchantID, row.ApiVersion = d.MerchantID, d.Checkout.APIVersion
	if d.X402 != nil {
		if d.X402.PayTo != "" {
			if !common.IsHexAddress(d.X402.PayTo) {
				return row, false
			}
			row.PayeeAddress = common.HexToAddress(d.X402.PayTo).Hex()
		}
		row.DeliverTo = d.X402.DeliverTo
	}
	return row, true
}

func plainText(s string) bool {
	return utf8.RuneCountInString(s) <= maxDescriptorID && strings.IndexFunc(s, unicode.IsControl) < 0
}

// deliveryBody is the body of an NFT purchase for a seller that takes a delivery address: the owner's address,
// or the agent's own wallet when the owner has set none. It is the whole body, so nothing the model wrote reaches
// the seller.
func (s *Service) deliveryBody(ctx context.Context, agent db.Agent) (string, error) {
	owner, err := db.New(s.pool).GetOwnerByID(ctx, agent.OwnerID)
	if err != nil {
		return "", err
	}
	to := owner.DeliveryAddress
	if to == "" {
		to = agent.WalletAddress
	}
	b, err := json.Marshal(map[string]string{"deliver_to": to})
	return string(b), err
}
