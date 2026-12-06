package owners

import (
	"errors"
	"net/mail"
	"strings"
	"unicode/utf8"
)

var errInvalid = errors.New("owners: invalid input")

// NormalizeEmail trims and lowercases an address and checks its shape. It accepts ASCII only, so Go's and
// Postgres's lowercasing can never disagree about the same email.
func NormalizeEmail(s string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(s))
	if len(e) < 3 || len(e) > 254 {
		return "", errInvalid
	}
	for i := 0; i < len(e); i++ {
		if e[i] >= utf8.RuneSelf {
			return "", errInvalid
		}
	}
	// Address == e rejects the display-name form "Name <a@b.co>".
	if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
		return "", errInvalid
	}
	return e, nil
}

// ValidatePassword requires 8 or more characters and at most 256 bytes (the cap bounds hashing work).
func ValidatePassword(p string) error {
	if len(p) > 256 || utf8.RuneCountInString(p) < 8 {
		return errInvalid
	}
	return nil
}

// NormalizeDeliveryAddress accepts "" (the NFT goes to the agent's own wallet) or 0x plus 40 hex digits that
// are not the zero address, and returns it lowercase.
func NormalizeDeliveryAddress(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	digits, ok := strings.CutPrefix(s, "0x")
	if !ok || len(digits) != 40 {
		return "", errInvalid
	}
	zero := true
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		switch {
		case c >= '0' && c <= '9':
			zero = zero && c == '0'
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
			zero = false
		default:
			return "", errInvalid
		}
	}
	if zero {
		return "", errInvalid
	}
	// shortcut: the EIP-55 checksum is not checked, add it when go-ethereum arrives with the agent wallet task
	return "0x" + strings.ToLower(digits), nil
}
