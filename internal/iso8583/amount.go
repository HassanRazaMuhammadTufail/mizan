package iso8583

import "strconv"

// currencyExponent maps numeric ISO 4217 codes to their minor-unit exponent.
var currencyExponent = map[string]int{
	"784": 2, // AED
	"840": 2, // USD
	"978": 2, // EUR
	"826": 2, // GBP
	"682": 2, // SAR
	"634": 2, // QAR
	"356": 2, // INR
	"586": 2, // PKR
	"414": 3, // KWD
	"048": 3, // BHD
	"512": 3, // OMR
	"392": 0, // JPY
}

// Exponent returns the minor-unit exponent of a numeric ISO 4217 code and
// whether the currency is supported.
func Exponent(currency string) (int, bool) {
	e, ok := currencyExponent[currency]
	return e, ok
}

// FormatAmount renders minor units as a decimal string using the currency
// exponent, with integer arithmetic only. It returns false for an unknown
// currency or negative amount.
func FormatAmount(minor int64, currency string) (string, bool) {
	e, ok := Exponent(currency)
	if !ok || minor < 0 {
		return "", false
	}
	s := strconv.FormatInt(minor, 10)
	if e == 0 {
		return s, true
	}
	for len(s) <= e {
		s = "0" + s
	}
	return s[:len(s)-e] + "." + s[len(s)-e:], true
}
