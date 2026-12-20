// Package iban parses, validates, generates and masks International Bank
// Account Numbers (ISO 13616) with the ISO 7064 mod-97-10 check.
//
// Privacy (ADR-007): a full IBAN is personal data. No error returned by this
// package echoes the input, and IBAN deliberately has no GoString or
// MarshalText. Use Masked for logs, events and ledger counterparty
// references.
package iban

import (
	"errors"
	"fmt"
	"strings"
)

// Typed errors for errors.Is. They carry no input data.
var (
	ErrLength   = errors.New("iban: invalid length")
	ErrCountry  = errors.New("iban: unknown country code")
	ErrChecksum = errors.New("iban: check digits do not match")
	ErrFormat   = errors.New("iban: invalid format")
)

// MizanBankCode is the bank code used for IBANs generated for Mizan accounts.
//
// FICTIONAL: Mizan is a portfolio project, not a licensed bank. "999" is
// chosen only because it does not look like an assigned UAE bank code; it
// has not been checked against any registry and must never be presented as
// a real institution identifier.
const MizanBankCode = "999"

const (
	countryAE    = "AE"
	aeBankLen    = 3
	aeAccountLen = 16
	maskStars    = "****"
)

// countryLengths maps ISO 3166 country code to total IBAN length (ISO 13616
// registry). AE (23) is the one Mizan relies on. The other lengths are
// transcribed from the SWIFT IBAN registry; the tests confirm them only for
// the countries with an example IBAN, so check the current registry before
// relying on any other entry.
var countryLengths = map[string]int{
	"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16,
	"BG": 22, "BH": 22, "BR": 29, "BY": 28, "CH": 21, "CR": 22, "CY": 28,
	"CZ": 24, "DE": 22, "DK": 18, "DO": 28, "EE": 20, "EG": 29, "ES": 24,
	"FI": 18, "FO": 18, "FR": 27, "GB": 22, "GE": 22, "GI": 23, "GL": 18,
	"GR": 27, "GT": 28, "HR": 21, "HU": 28, "IE": 22, "IL": 23, "IQ": 23,
	"IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20, "LB": 28, "LC": 32,
	"LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27, "MD": 24, "ME": 22,
	"MK": 19, "MR": 27, "MT": 31, "MU": 30, "NL": 18, "NO": 15, "PK": 24,
	"PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "SA": 24,
	"SC": 31, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "ST": 25, "SV": 28,
	"TL": 23, "TN": 24, "TR": 26, "UA": 29, "VA": 22, "VG": 24, "XK": 20,
}

// IBAN is a validated IBAN in electronic form. The zero value is invalid
// (empty); obtain values from Parse or New.
type IBAN struct {
	s string
}

// Parse normalises s (removes spaces, upper-cases ASCII letters) and
// validates country, length, character set and the mod-97-10 check.
func Parse(s string) (IBAN, error) {
	n := normalise(s)
	if len(n) < 5 {
		return IBAN{}, fmt.Errorf("%w: too short", ErrLength)
	}
	if !isUpper(n[0]) || !isUpper(n[1]) || !isDigit(n[2]) || !isDigit(n[3]) {
		return IBAN{}, fmt.Errorf("%w: country code and check digits", ErrFormat)
	}
	for i := 4; i < len(n); i++ {
		if !isDigit(n[i]) && !isUpper(n[i]) {
			return IBAN{}, fmt.Errorf("%w: character outside A-Z and 0-9", ErrFormat)
		}
	}
	want, ok := countryLengths[n[:2]]
	if !ok {
		return IBAN{}, ErrCountry
	}
	if len(n) != want {
		return IBAN{}, fmt.Errorf("%w: does not match country length", ErrLength)
	}
	if n[:2] == countryAE {
		for i := 4; i < len(n); i++ {
			if !isDigit(n[i]) {
				return IBAN{}, fmt.Errorf("%w: UAE bank code and account must be numeric", ErrFormat)
			}
		}
	}
	if mod97(n[4:], n[:4]) != 1 {
		return IBAN{}, ErrChecksum
	}
	return IBAN{s: n}, nil
}

// New builds an IBAN from a country code, bank code and account number,
// computing the check digits (98 - mod97). For AE the bank code must be 3
// digits and the account number 16 digits. For other registry countries
// bankCode+account is the BBAN and must have the registry length.
func New(country, bankCode, account string) (IBAN, error) {
	country = normalise(country)
	want, ok := countryLengths[country]
	if !ok {
		return IBAN{}, ErrCountry
	}
	bban := normalise(bankCode) + normalise(account)
	for i := 0; i < len(bban); i++ {
		if !isDigit(bban[i]) && !isUpper(bban[i]) {
			return IBAN{}, fmt.Errorf("%w: character outside A-Z and 0-9", ErrFormat)
		}
	}
	if country == countryAE {
		if len(normalise(bankCode)) != aeBankLen || len(normalise(account)) != aeAccountLen {
			return IBAN{}, fmt.Errorf("%w: UAE needs 3-digit bank code and 16-digit account", ErrLength)
		}
		for i := 0; i < len(bban); i++ {
			if !isDigit(bban[i]) {
				return IBAN{}, fmt.Errorf("%w: UAE bank code and account must be numeric", ErrFormat)
			}
		}
	}
	if len(bban)+4 != want {
		return IBAN{}, fmt.Errorf("%w: does not match country length", ErrLength)
	}
	cd := 98 - mod97(bban, country+"00")
	n := fmt.Sprintf("%s%02d%s", country, cd, bban)
	return Parse(n)
}

// String returns the print format, grouped in blocks of four.
func (i IBAN) String() string {
	var b strings.Builder
	for j := 0; j < len(i.s); j += 4 {
		if j > 0 {
			b.WriteByte(' ')
		}
		end := j + 4
		if end > len(i.s) {
			end = len(i.s)
		}
		b.WriteString(i.s[j:end])
	}
	return b.String()
}

// Electronic returns the compact form without spaces.
func (i IBAN) Electronic() string { return i.s }

// Country returns the two-letter country code.
func (i IBAN) Country() string {
	if len(i.s) < 2 {
		return ""
	}
	return i.s[:2]
}

// CheckDigits returns the two check digits.
func (i IBAN) CheckDigits() string {
	if len(i.s) < 4 {
		return ""
	}
	return i.s[2:4]
}

// BankCode returns the 3-digit UAE bank code, or "" for non-AE IBANs.
func (i IBAN) BankCode() string {
	if i.Country() != countryAE {
		return ""
	}
	return i.s[4 : 4+aeBankLen]
}

// AccountNumber returns the 16-digit UAE account number, or "" for non-AE
// IBANs.
func (i IBAN) AccountNumber() string {
	if i.Country() != countryAE {
		return ""
	}
	return i.s[4+aeBankLen:]
}

// Masked returns country code, check digits, "****" and the last four
// characters, e.g. AE07****3456. For AE this matches the ledger's
// counterparty_ref_is_masked pattern ^AE[0-9]{2}\*{4,}[0-9]{4}$. It is safe
// to log. The zero value yields "".
func (i IBAN) Masked() string {
	if len(i.s) < 8 {
		return ""
	}
	return i.s[:4] + maskStars + i.s[len(i.s)-4:]
}

func normalise(s string) string {
	b := make([]byte, 0, len(s))
	for k := 0; k < len(s); k++ {
		c := s[k]
		switch {
		case c == ' ':
			continue
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		}
		b = append(b, c)
	}
	return string(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

// mod97 computes the mod-97 remainder of the digit string formed by
// head followed by tail, where letters expand to 10..35, one character at a
// time so the running value never exceeds 97*100.
func mod97(head, tail string) int {
	rem := 0
	for _, part := range [2]string{head, tail} {
		for k := 0; k < len(part); k++ {
			c := part[k]
			if isDigit(c) {
				rem = (rem*10 + int(c-'0')) % 97
			} else {
				rem = (rem*100 + int(c-'A') + 10) % 97
			}
		}
	}
	return rem
}
