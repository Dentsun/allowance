// Package money converts between decimal strings and int64 micros (1 USD or 1 USDC is 1,000,000 micros).
package money

import (
	"errors"
	"strconv"
	"strings"
)

const (
	microsPerUnit = 1_000_000
	maxDecimals   = 6
)

var errInvalid = errors.New("money: not a decimal amount with at most 6 decimals that fits in int64 micros")

// Parse reads digits with an optional fraction of 1 to 6 digits. Signs, exponents, spaces and a bare
// "." or trailing "." are rejected, as is anything over int64 micros.
func Parse(s string) (int64, error) {
	whole, frac, hasFrac := strings.Cut(s, ".")
	if !digits(whole) || (hasFrac && (!digits(frac) || len(frac) > maxDecimals)) {
		return 0, errInvalid
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, errInvalid
	}
	var f int64
	if hasFrac {
		f, _ = strconv.ParseInt(frac+strings.Repeat("0", maxDecimals-len(frac)), 10, 64)
	}
	if w > (1<<63-1-f)/microsPerUnit {
		return 0, errInvalid
	}
	return w*microsPerUnit + f, nil
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Format writes micros as a decimal string with at least 2 decimals and no trailing zeros beyond them.
func Format(micros int64) string {
	sign, u := "", uint64(0)
	if micros < 0 {
		sign, u = "-", uint64(-(micros+1))+1 //nolint:gosec // -(micros+1) is never negative; the +1 keeps math.MinInt64 exact
	} else {
		u = uint64(micros)
	}
	frac := strconv.FormatUint(u%microsPerUnit+microsPerUnit, 10)[1:] // 6 digits, zero padded
	frac = strings.TrimRight(frac, "0")
	if len(frac) < 2 {
		frac += strings.Repeat("0", 2-len(frac))
	}
	return sign + strconv.FormatUint(u/microsPerUnit, 10) + "." + frac
}
