package owners

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Dentsun/allowance/internal/clock"
)

const (
	tokenIssuer = "allowance"
	// TokenLifetime is how long a session token works.
	TokenLifetime = 15 * time.Minute
	// MaxSession is how long after the log-in a session can still be renewed; then the owner logs in again.
	MaxSession = 12 * time.Hour
	minKeyLen  = 32
)

// Tokens issues and checks owner session tokens (HS256 JWTs).
type Tokens struct {
	key []byte
	clk clock.Clock
}

// NewTokens returns a Tokens signing with key, which must be at least 32 bytes.
func NewTokens(key []byte, clk clock.Clock) (*Tokens, error) {
	if len(key) < minKeyLen {
		return nil, fmt.Errorf("owners: token key must be at least %d bytes", minKeyLen)
	}
	return &Tokens{key: key, clk: clk}, nil
}

// claims adds the log-in time, which renewals carry forward so a session has an end.
type claims struct {
	jwt.RegisteredClaims
	AuthTime *jwt.NumericDate `json:"auth_time,omitempty"`
}

// Issue returns a token for the owner and the time it stops working.
func (t *Tokens) Issue(owner uuid.UUID) (token string, expires time.Time, err error) {
	return t.issue(owner, t.clk.Now().UTC().Truncate(time.Second)) // the token holds whole seconds
}

func (t *Tokens) issue(owner uuid.UUID, authTime time.Time) (token string, expires time.Time, err error) {
	now := t.clk.Now().UTC().Truncate(time.Second)
	expires = now.Add(TokenLifetime)
	token, err = jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   owner.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
		AuthTime: jwt.NewNumericDate(authTime),
	}).SignedString(t.key)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("owners: sign token: %w", err)
	}
	return token, expires, nil
}

// Renew checks a token and returns a fresh one for the same owner that keeps the original log-in time. It
// refuses once MaxSession has passed since that log-in, so a cookie cannot be kept alive for ever.
func (t *Tokens) Renew(token string) (fresh string, owner uuid.UUID, err error) {
	var c claims
	if err := t.parse(token, &c); err != nil {
		return "", uuid.Nil, err
	}
	owner, err = uuid.Parse(c.Subject)
	if err != nil || c.AuthTime == nil {
		return "", uuid.Nil, errors.New("owners: invalid token")
	}
	if !t.clk.Now().Before(c.AuthTime.Add(MaxSession)) {
		return "", uuid.Nil, errors.New("owners: session is too old to renew")
	}
	fresh, _, err = t.issue(owner, c.AuthTime.Time)
	return fresh, owner, err
}

func (t *Tokens) parse(token string, into jwt.Claims) error {
	_, err := jwt.ParseWithClaims(token, into, func(*jwt.Token) (any, error) { return t.key, nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(tokenIssuer),
		jwt.WithTimeFunc(t.clk.Now),
	)
	if err != nil {
		return errors.New("owners: invalid token")
	}
	return nil
}

// Verify returns the owner a valid, unexpired token was issued to.
func (t *Tokens) Verify(token string) (uuid.UUID, error) {
	var c jwt.RegisteredClaims
	if err := t.parse(token, &c); err != nil {
		return uuid.Nil, err
	}
	id, err := uuid.Parse(c.Subject)
	if err != nil {
		return uuid.Nil, errors.New("owners: invalid token subject")
	}
	return id, nil
}
