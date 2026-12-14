package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/agents"
)

const maxURLLen = 2048

// NewSecret returns a webhook secret: "whsec_" and 32 random bytes in base 62, like an agent key.
func NewSecret() (string, error) { return agents.NewToken("whsec_") }

// SecretAAD binds a sealed secret to its owner, so one copied to another owner's row does not open.
func SecretAAD(owner uuid.UUID) []byte { return []byte(owner.String()) }

// ValidateURL checks an owner's webhook URL: https (http only when allowHTTP, which is a local environment), a host, no
// user info and no fragment. The error never repeats the URL.
func ValidateURL(raw string, allowHTTP bool) error {
	if len(raw) == 0 || len(raw) > maxURLLen {
		return errors.New("events: the webhook URL is empty or too long")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f || raw[i] == '#' {
			return errors.New("events: the webhook URL holds a space, a control character, a non-ASCII character or a fragment")
		}
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return errors.New("events: the webhook URL is not a URL")
	case u.Scheme != "https" && (!allowHTTP || u.Scheme != "http"):
		return errors.New("events: the webhook URL must be https")
	case u.Hostname() == "" || u.User != nil:
		return errors.New("events: the webhook URL needs a host and no user info")
	}
	return nil
}

// Sign returns the Allowance-Signature header value: t=<unix seconds>,v1=<hex HMAC-SHA256 of "<unix seconds>.<body>">.
func Sign(secret []byte, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(t + "."))
	mac.Write(body)
	return "t=" + t + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}
