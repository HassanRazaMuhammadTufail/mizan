package money

import (
	"fmt"
	"math/big"
	"strings"
)

// Rate is an exact annual rate as a rational (e.g. 0.0325 = 3.25% p.a.).
// For Wakala this is the expected profit rate; for Murabaha, the profit
// rate. The arithmetic is identical to an interest rate; only the label
// differs. The zero Rate is invalid; use ParseRate or NewRate.
type Rate struct{ r *big.Rat }

const (
	maxRateIntDigits  = 4
	maxRateFracDigits = 12
)

// ParseRate parses a plain decimal fraction such as "0.0325" (not "3.25%").
// At most 4 integer and 12 fractional digits; no sign, exponent or
// separators. Rates above 1 (100% p.a.) are rejected with ErrRateRange.
func ParseRate(s string) (Rate, error) {
	ip, fp, hasDot := strings.Cut(s, ".")
	if !allDigits(ip) || len(ip) > maxRateIntDigits ||
		(hasDot && (!allDigits(fp) || len(fp) > maxRateFracDigits)) {
		return Rate{}, ErrInvalidRate
	}
	n, ok := new(big.Int).SetString(ip+fp, 10)
	if !ok {
		return Rate{}, ErrInvalidRate
	}
	d := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fp))), nil)
	return newRate(new(big.Rat).SetFrac(n, d))
}

// NewRate builds a rate from a fraction, e.g. NewRate(13, 400) = 3.25%.
func NewRate(num, den int64) (Rate, error) {
	if den <= 0 || num < 0 {
		return Rate{}, ErrInvalidRate
	}
	return newRate(big.NewRat(num, den))
}

func newRate(r *big.Rat) (Rate, error) {
	if r.Cmp(big.NewRat(1, 1)) > 0 {
		return Rate{}, ErrRateRange
	}
	return Rate{r}, nil
}

func (r Rate) valid() error {
	if r.r == nil {
		return fmt.Errorf("%w: zero Rate", ErrInvalidRate)
	}
	return nil
}

// Rat returns a copy of the exact rational value.
func (r Rate) Rat() *big.Rat {
	if r.r == nil {
		return new(big.Rat)
	}
	return new(big.Rat).Set(r.r)
}

// String renders the rate as a decimal fraction (up to 12 places, trimmed).
func (r Rate) String() string {
	if r.r == nil {
		return "<invalid>"
	}
	s := r.r.FloatString(maxRateFracDigits)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
