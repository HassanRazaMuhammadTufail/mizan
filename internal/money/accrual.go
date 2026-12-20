package money

import (
	"fmt"
	"math/big"
	"time"
)

// Accrual is an exact (unrounded) amount in minor units of a currency. It
// is held as a rational, so it has unlimited sub-fil precision and adding
// accruals never loses anything. Treat as immutable.
type Accrual struct {
	v   *big.Rat
	cur Currency
}

// Currency returns the accrual's currency.
func (a Accrual) Currency() Currency { return a.cur }

// Rat returns a copy of the exact value in minor units.
func (a Accrual) Rat() *big.Rat {
	if a.v == nil {
		return new(big.Rat)
	}
	return new(big.Rat).Set(a.v)
}

// Add returns a+b exactly.
func (a Accrual) Add(b Accrual) (Accrual, error) {
	if a.cur != b.cur {
		return Accrual{}, fmt.Errorf("%w: %s vs %s", ErrCurrencyMismatch, a.cur, b.cur)
	}
	return Accrual{new(big.Rat).Add(a.Rat(), b.Rat()), a.cur}, nil
}

// Round rounds to a whole-minor-unit Amount.
func (a Accrual) Round(mode RoundingMode) (Amount, error) {
	m, err := Round(a.Rat(), mode)
	if err != nil {
		return Amount{}, err
	}
	return Amount{m, a.cur}, nil
}

// String renders minor units to 9 decimal places for logs and tests.
func (a Accrual) String() string {
	return a.Rat().FloatString(9) + " minor " + string(a.cur)
}

// Accrue returns principal * rate * days / basis exactly, where days is
// DayCount(conv, start, end) (start inclusive, end exclusive). Principal
// must not be negative.
func Accrue(principal Amount, rate Rate, start, end time.Time, conv Convention) (Accrual, error) {
	if err := rate.valid(); err != nil {
		return Accrual{}, err
	}
	if _, err := Exponent(principal.Currency); err != nil {
		return Accrual{}, err
	}
	if principal.Minor < 0 {
		return Accrual{}, fmt.Errorf("%w: negative principal", ErrInvalidAmount)
	}
	days, err := DayCount(conv, start, end)
	if err != nil {
		return Accrual{}, err
	}
	basis, _ := conv.Basis() // validated by DayCount
	v := new(big.Rat).Mul(rate.r, new(big.Rat).SetInt64(principal.Minor))
	v.Mul(v, big.NewRat(days, basis))
	return Accrual{v, principal.Currency}, nil
}

// AccrualLedger turns a sequence of exact accruals into whole-minor-unit
// postings without drift. After each Add the cumulative exact accrual C
// is rounded once and the posting is round(C) minus what was already
// posted, so the sub-unit remainder C - posted is carried forward and the
// postings always sum to round(total accrual) rounded a single time.
type AccrualLedger struct {
	cur    Currency
	mode   RoundingMode
	cum    *big.Rat
	posted int64
}

// NewAccrualLedger starts an empty ledger.
func NewAccrualLedger(c Currency, mode RoundingMode) (*AccrualLedger, error) {
	if _, err := Exponent(c); err != nil {
		return nil, err
	}
	if _, err := Round(new(big.Rat), mode); err != nil {
		return nil, err
	}
	return &AccrualLedger{cur: c, mode: mode, cum: new(big.Rat)}, nil
}

// Add records an accrual and returns the whole-unit amount to post now.
// On error the ledger is unchanged. Negative accruals are rejected, which
// makes every posting non-negative for the rounding modes above.
func (l *AccrualLedger) Add(a Accrual) (Amount, error) {
	if a.cur != l.cur {
		return Amount{}, fmt.Errorf("%w: %s vs %s", ErrCurrencyMismatch, a.cur, l.cur)
	}
	if a.v == nil || a.v.Sign() < 0 {
		return Amount{}, fmt.Errorf("%w: negative or empty accrual", ErrInvalidAmount)
	}
	next := new(big.Rat).Add(l.cum, a.v)
	target, err := Round(next, l.mode)
	if err != nil {
		return Amount{}, err
	}
	delta, err := subInt64(target, l.posted)
	if err != nil {
		return Amount{}, err
	}
	l.cum, l.posted = next, target
	return Amount{delta, l.cur}, nil
}

// Posted is the total posted so far.
func (l *AccrualLedger) Posted() Amount { return Amount{l.posted, l.cur} }

// Carry is the exact sub-unit remainder not yet posted (cumulative minus
// posted), in minor units. It may be slightly negative with half-up or
// half-even (when the last posting rounded up).
func (l *AccrualLedger) Carry() *big.Rat {
	return new(big.Rat).Sub(l.cum, new(big.Rat).SetInt64(l.posted))
}

// DailyPosting is one day's whole-unit posting.
type DailyPosting struct {
	Date   time.Time // the accrual day (calendar date, UTC midnight)
	Amount Amount
}

// maxDailyDays bounds DailyPostings (100 years).
const maxDailyDays = 36600

// DailyPostings accrues each day in [start, end) on a constant principal
// and returns the whole-unit posting per day via an AccrualLedger. The
// postings sum to Accrue(principal, rate, start, end).Round(mode).
func DailyPostings(principal Amount, rate Rate, start, end time.Time, conv Convention, mode RoundingMode) ([]DailyPosting, error) {
	days, err := DayCount(conv, start, end)
	if err != nil {
		return nil, err
	}
	if days > maxDailyDays {
		return nil, fmt.Errorf("%w: period too long", ErrInvalidPeriod)
	}
	l, err := NewAccrualLedger(principal.Currency, mode)
	if err != nil {
		return nil, err
	}
	out := make([]DailyPosting, 0, days)
	d := civil(start)
	for i := int64(0); i < days; i++ {
		next := d.AddDate(0, 0, 1)
		acc, err := Accrue(principal, rate, d, next, conv)
		if err != nil {
			return nil, err
		}
		p, err := l.Add(acc)
		if err != nil {
			return nil, err
		}
		out = append(out, DailyPosting{Date: d, Amount: p})
		d = next
	}
	return out, nil
}
