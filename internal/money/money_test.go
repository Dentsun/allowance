package money_test

import (
	"math"
	"testing"

	"github.com/Dentsun/allowance/internal/money"
)

func TestParse(t *testing.T) {
	ok := map[string]int64{
		"0":                    0,
		"1":                    1_000_000,
		"1.5":                  1_500_000,
		"1.50":                 1_500_000,
		"0.000001":             1,
		"0.01":                 10_000,
		"12.345678":            12_345_678,
		"007.10":               7_100_000,
		"9223372036854.775807": math.MaxInt64,
	}
	for in, want := range ok {
		if got, err := money.Parse(in); err != nil || got != want {
			t.Errorf("Parse(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	bad := []string{
		"", " ", "-1", "-0", "+1", "1e3", "1E3", "0x10", ".5", "5.", "1.0000001", "1,50", "1 ", " 1",
		"1.5.0", "NaN", "Inf", "١", "9223372036854.775808", "9223372036855", "99999999999999999999",
	}
	for _, in := range bad {
		if got, err := money.Parse(in); err == nil {
			t.Errorf("Parse(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormat(t *testing.T) {
	cases := map[int64]string{
		0:                "0.00",
		1:                "0.000001",
		10_000:           "0.01",
		1_500_000:        "1.50",
		1_000_000:        "1.00",
		12_345_678:       "12.345678",
		12_340_000:       "12.34",
		12_345_600:       "12.3456",
		-1_500_000:       "-1.50",
		math.MaxInt64:    "9223372036854.775807",
		math.MinInt64:    "-9223372036854.775808",
		100 * 1_000_000:  "100.00",
		3_000_000_000_00: "300000.00",
	}
	for in, want := range cases {
		if got := money.Format(in); got != want {
			t.Errorf("Format(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	for _, v := range []int64{0, 1, 999_999, 1_000_000, 1_500_000, 123_456_789, math.MaxInt64} {
		if got, err := money.Parse(money.Format(v)); err != nil || got != v {
			t.Errorf("round trip of %d = %d, %v", v, got, err)
		}
	}
}
