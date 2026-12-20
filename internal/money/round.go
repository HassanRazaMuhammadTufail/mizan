package money

import (
	"fmt"
	"math/big"
)

// RoundingMode selects how a fractional minor-unit value becomes whole.
type RoundingMode int

const (
	// HalfEven rounds to nearest, ties to the even neighbour (banker's
	// rounding). The default for posting.
	HalfEven RoundingMode = iota + 1
	// HalfUp rounds to nearest, ties away from zero.
	HalfUp
	// Down truncates toward zero.
	Down
	// Up rounds away from zero when there is any fraction.
	Up
)

func (m RoundingMode) String() string {
	switch m {
	case HalfEven:
		return "half-even"
	case HalfUp:
		return "half-up"
	case Down:
		return "down"
	case Up:
		return "up"
	}
	return fmt.Sprintf("RoundingMode(%d)", int(m))
}

// Round converts an exact rational (in minor units) to whole minor units.
// A result outside int64 is ErrOverflow.
func Round(x *big.Rat, mode RoundingMode) (int64, error) {
	if x == nil {
		return 0, fmt.Errorf("%w: nil value", ErrInvalidArgument)
	}
	neg := x.Sign() < 0
	n := new(big.Int).Abs(x.Num())
	d := x.Denom()
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	twice := new(big.Int).Lsh(r, 1)
	cmp := twice.Cmp(d)
	inc := false
	switch mode {
	case HalfEven:
		inc = cmp > 0 || (cmp == 0 && q.Bit(0) == 1)
	case HalfUp:
		inc = cmp >= 0
	case Down:
	case Up:
		inc = r.Sign() != 0
	default:
		return 0, fmt.Errorf("%w: unknown rounding mode %d", ErrInvalidArgument, int(mode))
	}
	if inc {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, ErrOverflow
	}
	return q.Int64(), nil
}
