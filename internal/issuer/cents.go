package issuer

import "fmt"

const (
	microsPerCent = 10_000
	maxCents      = 999_999_999_999 // the largest amount or limit Drizzle accepts
)

// PerPurchaseCapCents is the cap in cents for the issuer: floored, at least 1 cent (ADR 0028).
func (r Rules) PerPurchaseCapCents() int64 { return floorCents(r.PerPurchaseCapMicros) }

// DailyLimitCents is the daily limit in cents for the issuer, floored the same way as the cap: Drizzle refuses 0.
func (r Rules) DailyLimitCents() int64 { return floorCents(r.DailyLimitMicros) }

func floorCents(micros int64) int64 {
	return min(max(micros/microsPerCent, 1), maxCents)
}

// ExactCents converts an amount to cents and refuses what would have to be rounded, so a card payment is never
// charged a different amount from the one the gateway reserved.
func ExactCents(micros int64) (int64, error) {
	if micros < 0 || micros%microsPerCent != 0 || micros/microsPerCent > maxCents {
		return 0, fmt.Errorf("%w: %d micros is not a whole number of cents in range", ErrInvalidRequest, micros)
	}
	return micros / microsPerCent, nil
}
