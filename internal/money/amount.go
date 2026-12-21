// Package money holds the value types and rules behind profit accrual and
// instalment schedules: integer minor-unit amounts, exact rational accrual,
// day counts, rounding, allocation and schedule generation.
//
// Floats are never used for money. Amounts are int64 minor units (fils for
// AED); accruals are exact rationals (math/big) in minor units; rates are
// exact decimals. See docs/design/day-count-and-rounding.md for the rules.
package money

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// Typed errors for errors.Is.
var (
	ErrOverflow         = errors.New("money: arithmetic overflow")
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	ErrUnknownCurrency  = errors.New("money: unknown currency")
	ErrInvalidAmount    = errors.New("money: invalid amount")
	ErrInvalidRate      = errors.New("money: invalid rate")
	ErrRateRange        = errors.New("money: rate out of range")
	ErrInvalidPeriod    = errors.New("money: invalid period")
	ErrInvalidArgument  = errors.New("money: invalid argument")
)

// Currency is an ISO 4217 alphabetic code.
type Currency string

// exponents is the number of minor-unit decimal places per currency.
var exponents = map[Currency]int{
	"AED": 2, "SAR": 2, "QAR": 2, "USD": 2, "EUR": 2, "GBP": 2, "INR": 2, "PKR": 2,
	"KWD": 3, "BHD": 3, "OMR": 3, "JOD": 3,
	"JPY": 0, "KRW": 0,
}

// Exponent returns the number of minor-unit decimals for c (AED: 2).
func Exponent(c Currency) (int, error) {
	e, ok := exponents[c]
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownCurrency, string(c))
	}
	return e, nil
}

// Amount is a quantity of money in minor units (fils for AED).
type Amount struct {
	Minor    int64
	Currency Currency
}

// NewAmount returns an Amount, rejecting unknown currencies.
func NewAmount(minor int64, c Currency) (Amount, error) {
	if _, err := Exponent(c); err != nil {
		return Amount{}, err
	}
	return Amount{Minor: minor, Currency: c}, nil
}

func (a Amount) same(b Amount) error {
	if a.Currency != b.Currency {
		return fmt.Errorf("%w: %s vs %s", ErrCurrencyMismatch, a.Currency, b.Currency)
	}
	return nil
}

// Add returns a+b, or ErrOverflow.
func (a Amount) Add(b Amount) (Amount, error) {
	if err := a.same(b); err != nil {
		return Amount{}, err
	}
	m, err := addInt64(a.Minor, b.Minor)
	if err != nil {
		return Amount{}, err
	}
	return Amount{m, a.Currency}, nil
}

// Sub returns a-b, or ErrOverflow.
func (a Amount) Sub(b Amount) (Amount, error) {
	if err := a.same(b); err != nil {
		return Amount{}, err
	}
	m, err := subInt64(a.Minor, b.Minor)
	if err != nil {
		return Amount{}, err
	}
	return Amount{m, a.Currency}, nil
}

// Neg returns -a, or ErrOverflow for math.MinInt64.
func (a Amount) Neg() (Amount, error) {
	if a.Minor == math.MinInt64 {
		return Amount{}, ErrOverflow
	}
	return Amount{-a.Minor, a.Currency}, nil
}

// MulInt returns a*n, or ErrOverflow.
func (a Amount) MulInt(n int64) (Amount, error) {
	m, err := mulInt64(a.Minor, n)
	if err != nil {
		return Amount{}, err
	}
	return Amount{m, a.Currency}, nil
}

// Cmp compares two amounts of the same currency: -1, 0, +1.
func (a Amount) Cmp(b Amount) (int, error) {
	if err := a.same(b); err != nil {
		return 0, err
	}
	switch {
	case a.Minor < b.Minor:
		return -1, nil
	case a.Minor > b.Minor:
		return 1, nil
	}
	return 0, nil
}

// String renders the amount as a plain decimal, e.g. "10000.00 AED".
func (a Amount) String() string {
	e, err := Exponent(a.Currency)
	if err != nil {
		return fmt.Sprintf("%d %s", a.Minor, a.Currency)
	}
	neg := a.Minor < 0
	s := new(big.Int).Abs(big.NewInt(a.Minor)).String() // safe for MinInt64
	if e > 0 {
		for len(s) <= e {
			s = "0" + s
		}
		s = s[:len(s)-e] + "." + s[len(s)-e:]
	}
	if neg {
		s = "-" + s
	}
	return s + " " + string(a.Currency)
}

// ParseAmount parses a plain decimal such as "10000.00" or "-0.5" into minor
// units of c. No separators, exponents or signs other than a leading '-' or
// '+'. More fractional digits than the currency allows is an error (no
// silent rounding of input).
func ParseAmount(s string, c Currency) (Amount, error) {
	e, err := Exponent(c)
	if err != nil {
		return Amount{}, err
	}
	if len(s) == 0 || len(s) > 40 {
		return Amount{}, ErrInvalidAmount
	}
	neg := false
	switch s[0] {
	case '-':
		neg, s = true, s[1:]
	case '+':
		s = s[1:]
	}
	ip, fp, hasDot := strings.Cut(s, ".")
	if ip == "" || !allDigits(ip) || (hasDot && (fp == "" || !allDigits(fp))) || len(fp) > e {
		return Amount{}, ErrInvalidAmount
	}
	fp += strings.Repeat("0", e-len(fp))
	n, ok := new(big.Int).SetString(ip+fp, 10)
	if !ok {
		return Amount{}, ErrInvalidAmount
	}
	if neg {
		n.Neg(n)
	}
	if !n.IsInt64() {
		return Amount{}, ErrOverflow
	}
	return Amount{n.Int64(), c}, nil
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func addInt64(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func subInt64(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, ErrOverflow
	}
	return a - b, nil
}

func mulInt64(a, b int64) (int64, error) {
	if a == 0 || b == 0 {
		return 0, nil
	}
	p := a * b
	if p/b != a || (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
		return 0, ErrOverflow
	}
	return p, nil
}
