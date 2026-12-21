package money

import (
	"fmt"
	"math/big"
	"time"
)

// Instalment is one line of a Murabaha schedule. Total = Cost + Profit.
// Cost is the part that repays the bank's purchase cost; Profit is the
// deferred profit released in that instalment.
type Instalment struct {
	Number int
	Due    time.Time
	Total  Amount
	Cost   Amount
	Profit Amount
}

// Schedule is a generated instalment schedule. PeriodicRate is the solved
// effective profit rate per instalment period (nil for the flat method).
type Schedule struct {
	Instalments  []Instalment
	PeriodicRate *big.Rat
}

// ErrSchedule is returned when a schedule cannot be built consistently.
var ErrSchedule = fmt.Errorf("money: cannot build schedule")

const maxInstalments = 1200

// DueDates returns n monthly due dates starting at first, keeping first's
// day of month and clamping to month end (31 Jan, 28 Feb, 31 Mar...).
func DueDates(first time.Time, n int) []time.Time {
	f := civil(first)
	out := make([]time.Time, n)
	for k := 0; k < n; k++ {
		y, m := f.Year(), int(f.Month())-1+k
		y += m / 12
		m = m%12 + 1
		last := time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
		d := f.Day()
		if d > last {
			d = last
		}
		out[k] = time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	}
	return out
}

func checkScheduleArgs(cost, profit Amount, n int) error {
	if _, err := Exponent(cost.Currency); err != nil {
		return err
	}
	if cost.Currency != profit.Currency {
		return ErrCurrencyMismatch
	}
	if cost.Minor <= 0 || profit.Minor < 0 {
		return fmt.Errorf("%w: cost must be positive and profit non-negative", ErrInvalidAmount)
	}
	if n < 1 || n > maxInstalments {
		return fmt.Errorf("%w: instalments must be 1..%d", ErrInvalidArgument, maxInstalments)
	}
	return nil
}

// equalSplit divides total into n parts: n-1 equal parts of
// round-half-even(total/n) and a last part carrying the rounding
// difference. If that would make the last part negative (tiny totals with
// many parts) it falls back to truncation, where the last part is the
// largest.
func equalSplit(total int64, n int) ([]int64, error) {
	for _, mode := range []RoundingMode{HalfEven, Down} {
		reg, err := Round(big.NewRat(total, int64(n)), mode)
		if err != nil {
			return nil, err
		}
		rest, err := mulInt64(reg, int64(n-1))
		if err != nil {
			return nil, err
		}
		last, err := subInt64(total, rest)
		if err != nil {
			return nil, err
		}
		if last < 0 {
			continue
		}
		out := make([]int64, n)
		for i := range out {
			out[i] = reg
		}
		out[n-1] = last
		return out, nil
	}
	return nil, ErrSchedule
}

func buildInstalments(cur Currency, due []time.Time, totals, profits []int64) ([]Instalment, error) {
	out := make([]Instalment, len(totals))
	for i := range totals {
		c, err := subInt64(totals[i], profits[i])
		if err != nil || c < 0 || profits[i] < 0 {
			return nil, ErrSchedule
		}
		out[i] = Instalment{
			Number: i + 1,
			Due:    due[i],
			Total:  Amount{totals[i], cur},
			Cost:   Amount{c, cur},
			Profit: Amount{profits[i], cur},
		}
	}
	return out, nil
}

// FlatSchedule builds a flat-profit Murabaha schedule: total = cost +
// profit is split into n equal instalments with the rounding difference on
// the last, and the profit is split the same way (equal parts, difference
// on the last), so each instalment's cost part is Total - Profit. Totals of
// the columns equal cost and profit exactly. Profit recognition under this
// method is straight-line; the product uses EffectiveRateSchedule for
// recognition (see docs/design/day-count-and-rounding.md).
func FlatSchedule(cost, profit Amount, n int, firstDue time.Time) (Schedule, error) {
	if err := checkScheduleArgs(cost, profit, n); err != nil {
		return Schedule{}, err
	}
	total, err := addInt64(cost.Minor, profit.Minor)
	if err != nil {
		return Schedule{}, err
	}
	totals, err := equalSplit(total, n)
	if err != nil {
		return Schedule{}, err
	}
	profits, err := equalSplit(profit.Minor, n)
	if err != nil {
		return Schedule{}, err
	}
	ins, err := buildInstalments(cost.Currency, DueDates(firstDue, n), totals, profits)
	if err != nil {
		return Schedule{}, err
	}
	return Schedule{Instalments: ins}, nil
}

const solverPrec = 256

// solvePeriodicRate finds i >= 0 with sum_{k=1..n} (total/n)/(1+i)^k = cost
// by bisection at fixed 256-bit precision (deterministic, no float64).
func solvePeriodicRate(cost, total int64, n int) *big.Rat {
	if total == cost {
		return new(big.Rat)
	}
	f := func(s string) *big.Float {
		x, _ := new(big.Float).SetPrec(solverPrec).SetString(s)
		return x
	}
	one := f("1")
	pay := new(big.Float).SetPrec(solverPrec).Quo(
		new(big.Float).SetPrec(solverPrec).SetInt64(total),
		new(big.Float).SetPrec(solverPrec).SetInt64(int64(n)))
	target := new(big.Float).SetPrec(solverPrec).SetInt64(cost)
	pv := func(i *big.Float) *big.Float {
		v := new(big.Float).SetPrec(solverPrec).Add(one, i)
		disc := new(big.Float).SetPrec(solverPrec).Set(one)
		sum := new(big.Float).SetPrec(solverPrec)
		for k := 0; k < n; k++ {
			disc.Quo(disc, v)
			sum.Add(sum, disc)
		}
		return sum.Mul(sum, pay)
	}
	lo, hi := f("0"), f("1000")
	for it := 0; it < 300; it++ {
		mid := new(big.Float).SetPrec(solverPrec).Add(lo, hi)
		mid.Quo(mid, f("2"))
		if pv(mid).Cmp(target) > 0 {
			lo = mid // PV too high -> rate too low
		} else {
			hi = mid
		}
	}
	r, _ := lo.Rat(nil)
	return r
}

// EffectiveRateSchedule builds the same instalment totals as FlatSchedule
// but splits each instalment into cost and profit by the effective-rate
// method: the periodic rate i is solved so the instalments discount to the
// cost, then each period's profit is round-half-even(opening cost balance
// * i), clamped to the profit still unreleased. The last instalment
// releases whatever profit remains, so profit sums to the contract profit
// exactly and the cost balance ends at zero. Periods are treated as equal
// (monthly); the day-count variant is a later refinement.
func EffectiveRateSchedule(cost, profit Amount, n int, firstDue time.Time) (Schedule, error) {
	if err := checkScheduleArgs(cost, profit, n); err != nil {
		return Schedule{}, err
	}
	total, err := addInt64(cost.Minor, profit.Minor)
	if err != nil {
		return Schedule{}, err
	}
	totals, err := equalSplit(total, n)
	if err != nil {
		return Schedule{}, err
	}
	rate := solvePeriodicRate(cost.Minor, total, n)
	profits := make([]int64, n)
	balance, remaining := cost.Minor, profit.Minor
	for k := 0; k < n-1; k++ {
		p, err := Round(new(big.Rat).Mul(rate, new(big.Rat).SetInt64(balance)), HalfEven)
		if err != nil {
			return Schedule{}, err
		}
		if p > remaining {
			p = remaining
		}
		if p > totals[k] {
			p = totals[k]
		}
		profits[k] = p
		remaining -= p
		balance -= totals[k] - p
	}
	profits[n-1] = remaining
	ins, err := buildInstalments(cost.Currency, DueDates(firstDue, n), totals, profits)
	if err != nil {
		return Schedule{}, err
	}
	return Schedule{Instalments: ins, PeriodicRate: rate}, nil
}
