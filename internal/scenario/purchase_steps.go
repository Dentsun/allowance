package scenario

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sellerService is the Compose service of the sample seller, whose log a delivery step reads.
const sellerService = "seller"

// LogReader returns what a Compose service has logged since the stack came up. ComposeFaults is one.
type LogReader interface {
	Logs(ctx context.Context, service string) (string, error)
}

// purchaseKey names a purchase by the agent that asked and the request ID it used.
type purchaseKey struct{ agent, request string }

// agentOrFirst is the agent a step is about: the step's own, or the scenario's first.
func (x *run) agentOrFirst(agent string) string {
	if agent == "" {
		return x.sc.Agents[0].ID
	}
	return agent
}

// rememberPurchase keeps the purchase ID a pay result names under the request ID the agent used, for a later owner or
// delivery step.
func (x *run) rememberPurchase(agent string, args map[string]any, reply any) {
	request, _ := args["request_id"].(string)
	if m, ok := reply.(map[string]any); ok && request != "" {
		if id, err := uuid.Parse(fmt.Sprint(m["purchase_id"])); err == nil {
			x.purchases[purchaseKey{agent, request}] = id
		}
	}
}

// answerPurchase confirms (plain, or signed for an owner-held wallet) or rejects the purchase the agent asked for under
// a request ID, and checks a refusal the step expects.
func (x *run) answerPurchase(ctx context.Context, agent string, o OwnerAction) error {
	request := cmp.Or(o.Confirm, o.Reject, o.SignConfirm)
	id, ok := x.purchases[purchaseKey{agent, request}]
	if !ok {
		return fmt.Errorf("agent %s has no purchase under request ID %q: an earlier tool step of that agent must have asked for it", agent, request)
	}
	var err error
	switch {
	case o.SignConfirm != "":
		err = x.signAndConfirm(ctx, agent, id, o.WrongKey)
	case o.Confirm != "":
		_, err = x.owner.ConfirmPurchase(ctx, id)
	default:
		_, err = x.owner.RejectPurchase(ctx, id)
	}
	return refusal(err, o.Refused)
}

// setWebhook sets the owner's webhook and hands the secret and the URL to the evidence, so the secret scan checks they
// reach no reply, activity row or log.
func (x *run) setWebhook(ctx context.Context, url string) error {
	hook, err := x.owner.PutWebhook(ctx, url)
	if err != nil {
		return err
	}
	x.webhookSecret = hook.Secret
	x.Evidence.secret("webhook secret", hook.Secret)
	x.Evidence.secret("webhook url", url)
	return nil
}

// delivery is one line the sample seller logs for a webhook it received.
type delivery struct {
	Msg       string `json:"msg"`
	Hook      string `json:"hook"`
	Signature string `json:"signature"`
	EventID   string `json:"event_id"`
	EventType string `json:"event_type"`
	Body      string `json:"body"`
}

// eventBody is the part of a webhook body a delivery step reads.
type eventBody struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Purchase struct {
			ID string `json:"id"`
		} `json:"purchase"`
	} `json:"data"`
}

// deliveryStep polls the seller's log until the delivery of the event shows, then verifies every delivery of it.
func (x *run) deliveryStep(ctx context.Context, agent string, d Delivery) error {
	purchase, ok := x.purchases[purchaseKey{agent, d.Request}]
	switch {
	case x.Logs == nil:
		return errors.New("a delivery step needs the runner's Logs")
	case x.webhookSecret == "":
		return errors.New("a delivery step needs an earlier owner webhook step")
	case !ok:
		return fmt.Errorf("agent %s has no purchase under request ID %q: an earlier tool step of that agent must have asked for it", agent, d.Request)
	}
	within := checkWithin
	if d.Within != "" {
		within, _ = time.ParseDuration(d.Within) // Parse checked it
	}
	deadline := time.Now().Add(within)
	for {
		logs, err := x.Logs.Logs(ctx, sellerService)
		if err != nil {
			return err
		}
		if found := findDeliveries(logs, d, purchase); len(found) > 0 {
			for _, f := range found {
				if err := verifyDelivery(x.webhookSecret, f); err != nil {
					return fmt.Errorf("%s delivery for %s: %w", d.Event, d.Request, err)
				}
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no %s delivery for %s on /hooks/%s within %s", d.Event, d.Request, d.Hook, within)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(checkEvery):
		}
	}
}

// findDeliveries returns the log's deliveries to the hook whose body is the event about the purchase.
func findDeliveries(logs string, d Delivery, purchase uuid.UUID) []delivery {
	var out []delivery
	for line := range strings.SplitSeq(logs, "\n") {
		var l delivery
		if json.Unmarshal([]byte(line), &l) != nil || l.Msg != "webhook delivery" || l.Hook != d.Hook {
			continue
		}
		var b eventBody
		if json.Unmarshal([]byte(l.Body), &b) == nil && b.Type == d.Event && b.Data.Purchase.ID == purchase.String() {
			out = append(out, l)
		}
	}
	return out
}

// verifyDelivery checks a delivery as a receiver should: the HMAC over the exact body, in constant time, and the
// unsigned headers against the body. It does not judge the time in the signature: the host's clock and a container's
// can differ. The error never holds the secret.
func verifyDelivery(secret string, d delivery) error {
	var t, v1 string
	for part := range strings.SplitSeq(d.Signature, ",") {
		switch k, v, _ := strings.Cut(part, "="); k {
		case "t":
			t = v
		case "v1":
			v1 = v
		}
	}
	got, err := hex.DecodeString(v1)
	if _, perr := strconv.ParseInt(t, 10, 64); perr != nil || err != nil || len(got) == 0 {
		return errors.New("the Allowance-Signature header is not t=<unix seconds>,v1=<hex>")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "." + d.Body))
	if !hmac.Equal(got, mac.Sum(nil)) {
		return errors.New("the signature does not match the body and the webhook's secret")
	}
	var b eventBody
	_ = json.Unmarshal([]byte(d.Body), &b) // a body that does not parse fails the checks below
	switch {
	case b.ID == "" || b.ID != d.EventID:
		return errors.New("the Allowance-Event-Id header is not the body's id")
	case b.Type == "" || b.Type != d.EventType:
		return errors.New("the Allowance-Event-Type header is not the body's type")
	}
	return nil
}
