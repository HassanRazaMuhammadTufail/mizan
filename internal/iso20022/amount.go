package iso20022

import (
	"errors"
	"strconv"
	"strings"
)

// maxDigits is the XSD totalDigits limit of ActiveCurrencyAndAmount.
const maxDigits = 18

// Amount is an int64 in minor units plus an ISO 4217 code, the convention of
// the ledger proto. No floats are involved anywhere.
type Amount struct {
	Minor    int64
	Currency string
}

// exponents is the ISO 4217 minor unit exponent of the currencies Mizan may
// meet. Anything not listed is rejected.
var exponents = map[string]int{
	"AED": 2, "USD": 2, "EUR": 2, "GBP": 2, "SAR": 2, "QAR": 2, "INR": 2,
	"PKR": 2, "EGP": 2, "CHF": 2, "CNY": 2, "SGD": 2, "CAD": 2, "AUD": 2,
	"KWD": 3, "BHD": 3, "OMR": 3, "JOD": 3, "TND": 3, "LYD": 3,
	"JPY": 0, "KRW": 0, "VND": 0, "IQD": 0,
}

// Exponent returns the minor unit exponent of an ISO 4217 code.
func Exponent(ccy string) (int, bool) {
	e, ok := exponents[ccy]
	return e, ok
}

// Static reasons, never carrying the offending value.
var (
	errNegative    = errors.New("negative amount")
	errUnknownCcy  = errors.New("unknown or missing currency")
	errTooManyDigs = errors.New("more than 18 digits")
	errAmtSyntax   = errors.New("not a plain decimal amount")
	errFraction    = errors.New("more fraction digits than the currency allows")
)

// FormatAmount renders minor units as the XML decimal with exactly the
// currency's number of fraction digits.
func FormatAmount(minor int64, ccy string) (string, error) {
	exp, ok := Exponent(ccy)
	if !ok {
		return "", errUnknownCcy
	}
	if minor < 0 {
		return "", errNegative
	}
	s := strconv.FormatInt(minor, 10)
	if len(s) < exp+1 {
		s = strings.Repeat("0", exp+1-len(s)) + s
	}
	if len(s) > maxDigits {
		return "", errTooManyDigs
	}
	if exp == 0 {
		return s, nil
	}
	return s[:len(s)-exp] + "." + s[len(s)-exp:], nil
}

// ParseAmount converts an XML decimal to minor units. It accepts only
// digits with an optional ".digits" part; no sign, exponent or spaces.
func ParseAmount(s, ccy string) (int64, error) {
	exp, ok := Exponent(ccy)
	if !ok {
		return 0, errUnknownCcy
	}
	whole, frac, hasPoint := strings.Cut(s, ".")
	if !allDigits(whole) || (hasPoint && !allDigits(frac)) {
		if strings.HasPrefix(s, "-") {
			return 0, errNegative
		}
		return 0, errAmtSyntax
	}
	if len(frac) > exp {
		return 0, errFraction
	}
	if len(whole)+len(frac) > maxDigits {
		return 0, errTooManyDigs
	}
	frac += strings.Repeat("0", exp-len(frac))
	v, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return 0, errTooManyDigs
	}
	return v, nil
}

func allDigits(s string) bool {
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
