// Package agents holds the rules for agent keys and the values an owner sets on an agent.
package agents

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	keyPrefix    = "alw_"
	keyBodyLen   = 43 // 62^43 just exceeds 2^256, so 32 random bytes always fit in 43 base62 digits
	keyLen       = len(keyPrefix) + keyBodyLen
	storedPrefix = 8
)

// Agent statuses, as stored.
const (
	StatusActive = "active"
	StatusFrozen = "frozen"
	StatusClosed = "closed"
)

// Wallet custody kinds, as stored: who holds the wallet's key (ADR 0099).
const (
	CustodyGateway  = "gateway"
	CustodyOwner    = "owner"
	CustodyProvider = "provider"
)

// Key is a newly generated agent key. Plain is shown to the owner once; only Hash and Prefix are stored.
type Key struct {
	Plain  string
	Hash   []byte
	Prefix string
}

// NewToken returns prefix followed by 32 random bytes in base62, zero padded to a fixed width. Agent keys and webhook
// secrets are made this way.
func NewToken(prefix string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	body := new(big.Int).SetBytes(b[:]).Text(62)
	return prefix + strings.Repeat("0", keyBodyLen-len(body)) + body, nil
}

// NewKey returns "alw_" followed by 32 random bytes in base62, zero padded to a fixed width.
func NewKey() (Key, error) {
	plain, err := NewToken(keyPrefix)
	if err != nil {
		return Key{}, err
	}
	h := sha256.Sum256([]byte(plain))
	return Key{Plain: plain, Hash: h[:], Prefix: plain[:storedPrefix]}, nil
}

// HashKey returns the SHA-256 of a presented key. A string that cannot be a key is refused first, so a
// caller cannot make the gateway hash a large value.
func HashKey(presented string) ([]byte, bool) {
	if len(presented) != keyLen || !strings.HasPrefix(presented, keyPrefix) {
		return nil, false
	}
	h := sha256.Sum256([]byte(presented))
	return h[:], true
}

// NormalizeHost validates a seller host and lower-cases it. A host is a DNS name with no scheme, port, path,
// user or brackets: sellers are matched on URL.Hostname(), so every port of a host is the same seller.
// Internationalised names must be given in punycode. IP literals are not accepted.
func NormalizeHost(s string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(s))
	if h == "" || len(h) > 253 {
		return "", errors.New("agents: host is empty or too long")
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("agents: host has an empty or malformed label")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", errors.New("agents: host may hold only letters, digits, hyphens and dots")
			}
		}
	}
	if isNumericLabel(h[strings.LastIndexByte(h, '.')+1:]) {
		return "", errors.New("agents: an IP address is not a seller host")
	}
	return h, nil
}

// isNumericLabel reports whether a host's last label is a decimal or 0x number: URL parsers read such a host as an IPv4 address.
func isNumericLabel(l string) bool {
	digits, isDigit := l, func(c rune) bool { return c >= '0' && c <= '9' }
	if rest, ok := strings.CutPrefix(l, "0x"); ok {
		digits, isDigit = rest, func(c rune) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' }
	}
	return strings.IndexFunc(digits, func(c rune) bool { return !isDigit(c) }) < 0
}

// NormalizeCategory validates a blocked category and lower-cases it.
func NormalizeCategory(s string) (string, error) {
	c := strings.ToLower(strings.TrimSpace(s))
	if c == "" || utf8.RuneCountInString(c) > 64 || strings.IndexFunc(c, unicode.IsControl) >= 0 {
		return "", errors.New("agents: category is empty, too long or holds control characters")
	}
	return c, nil
}

// NormalizeName trims an agent name and checks it is 1 to 100 characters with no control characters.
func NormalizeName(s string) (string, error) {
	n := strings.TrimSpace(s)
	if n == "" || utf8.RuneCountInString(n) > 100 || strings.IndexFunc(n, unicode.IsControl) >= 0 {
		return "", errors.New("agents: name is empty, too long or holds control characters")
	}
	return n, nil
}
