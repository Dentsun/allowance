package owners

import (
	"errors"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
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
// are not the zero address, and returns it in EIP-55 form. All-lowercase and all-uppercase input carries no
// checksum and is accepted; mixed case must already match the checksum, so a mistyped letter is refused.
func NormalizeDeliveryAddress(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if !strings.HasPrefix(s, "0x") || !common.IsHexAddress(s) {
		return "", errInvalid
	}
	addr := common.HexToAddress(s)
	if addr == (common.Address{}) {
		return "", errInvalid
	}
	digits, checksummed := s[2:], addr.Hex()
	if digits != strings.ToLower(digits) && digits != strings.ToUpper(digits) && checksummed[2:] != digits {
		return "", errInvalid
	}
	return checksummed, nil
}
