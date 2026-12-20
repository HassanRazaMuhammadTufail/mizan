package money

import (
	"fmt"
	"math/big"
)

// Allocate splits total across n equal parts using the largest-remainder
// method: every part gets floor(|total|/n), and the leftover units go one
// each to the first parts. Parts sum exactly to total and differ by at
// most one unit. A negative total yields non-positive parts.
func Allocate(total int64, n int) ([]int64, error) {
	if n <= 0 {
		return nil, fmt.Errorf("%w: parts must be positive", ErrInvalidArgument)
	}
	w := make([]int64, n)
	for i := range w {
		w[i] = 1
	}
	return AllocateWeighted(total, w)
}

// AllocateWeighted splits total in proportion to non-negative weights by
// the largest-remainder (Hamilton) method. Ties on the fractional
// remainder go to the lower index. Parts sum exactly to total; no part has
// the opposite sign to total; zero-weight parts get zero.
func AllocateWeighted(total int64, weights []int64) ([]int64, error) {
	if len(weights) == 0 {
		return nil, fmt.Errorf("%w: no weights", ErrInvalidArgument)
	}
	sum := new(big.Int)
	for _, w := range weights {
		if w < 0 {
			return nil, fmt.Errorf("%w: negative weight", ErrInvalidArgument)
		}
		sum.Add(sum, big.NewInt(w))
	}
	if sum.Sign() == 0 {
		return nil, fmt.Errorf("%w: weights sum to zero", ErrInvalidArgument)
	}
	neg := total < 0
	abs := new(big.Int).Abs(big.NewInt(total)) // safe for MinInt64
	parts := make([]*big.Int, len(weights))
	rems := make([]*big.Int, len(weights))
	allocated := new(big.Int)
	for i, w := range weights {
		num := new(big.Int).Mul(abs, big.NewInt(w))
		q, r := new(big.Int).QuoRem(num, sum, new(big.Int))
		parts[i], rems[i] = q, r
		allocated.Add(allocated, q)
	}
	left := new(big.Int).Sub(abs, allocated).Int64() // < len(weights)
	// Give one unit each to the largest remainders, lower index first on ties.
	for ; left > 0; left-- {
		best := -1
		for i := range rems {
			if weights[i] == 0 {
				continue
			}
			if best < 0 || rems[i].Cmp(rems[best]) > 0 {
				best = i
			}
		}
		parts[best].Add(parts[best], big.NewInt(1))
		rems[best] = big.NewInt(-1) // used up
	}
	out := make([]int64, len(parts))
	for i, p := range parts {
		if neg {
			p.Neg(p)
		}
		if !p.IsInt64() {
			return nil, ErrOverflow
		}
		out[i] = p.Int64()
	}
	return out, nil
}
