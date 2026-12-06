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
	minKeyLen     = 32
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

// Issue returns a token for the owner and the time it stops working.
func (t *Tokens) Issue(owner uuid.UUID) (token string, expires time.Time, err error) {
	now := t.clk.Now().UTC().Truncate(time.Second) // the token holds whole seconds
	expires = now.Add(TokenLifetime)
	token, err = jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer:    tokenIssuer,
		Subject:   owner.String(),
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(expires),
	}).SignedString(t.key)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("owners: sign token: %w", err)
	}
	return token, expires, nil
}

// Verify returns the owner a valid, unexpired token was issued to.
func (t *Tokens) Verify(token string) (uuid.UUID, error) {
	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return t.key, nil },
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(tokenIssuer),
		jwt.WithTimeFunc(t.clk.Now),
	)
	if err != nil {
		return uuid.Nil, errors.New("owners: invalid token")
	}
	id, err := uuid.Parse(claims.Subject)
	if err != nil {
		return uuid.Nil, errors.New("owners: invalid token subject")
	}
	return id, nil
}
