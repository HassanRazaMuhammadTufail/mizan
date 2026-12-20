package money

import (
	"fmt"
	"time"
)

// Convention is a day-count convention.
type Convention int

const (
	// Actual365Fixed counts actual days and divides by 365 every year,
	// including leap years. The default for AED retail products.
	Actual365Fixed Convention = iota + 1
	// Actual360 counts actual days and divides by 360. Available for
	// wholesale/interbank-style products; not the default.
	Actual360
)

func (c Convention) String() string {
	switch c {
	case Actual365Fixed:
		return "Actual/365 Fixed"
	case Actual360:
		return "Actual/360"
	}
	return fmt.Sprintf("Convention(%d)", int(c))
}

// Basis is the year length in days used as the divisor.
func (c Convention) Basis() (int64, error) {
	switch c {
	case Actual365Fixed:
		return 365, nil
	case Actual360:
		return 360, nil
	}
	return 0, fmt.Errorf("%w: unknown convention %d", ErrInvalidArgument, int(c))
}

// civil drops the time of day and location, keeping the calendar date
// as seen in t's own location (callers pass Asia/Dubai dates).
func civil(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// DayCount returns the number of accrual days in [start, end): start is
// inclusive, end exclusive. Only the calendar date of each argument is
// used. end before start is an error; equal dates give 0. Both supported
// conventions count actual calendar days, so the convention only affects
// the year basis (see Convention.Basis); it is validated here regardless.
func DayCount(c Convention, start, end time.Time) (int64, error) {
	if _, err := c.Basis(); err != nil {
		return 0, err
	}
	s, e := civil(start), civil(end)
	if e.Before(s) {
		return 0, fmt.Errorf("%w: end before start", ErrInvalidPeriod)
	}
	return int64(e.Sub(s) / (24 * time.Hour)), nil
}
