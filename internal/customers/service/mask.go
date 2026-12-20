package service

import (
	"strings"
	"unicode/utf8"
)

// The masked forms GetCustomer returns. Each keeps just enough for a person
// to recognise the customer on a call, and nothing that identifies them on
// its own. The date of birth and the Emirates ID number are never returned
// masked: they are left out.

// maskName keeps each word's first letter: "Mariam Al Hashimi" becomes
// "M*** A*** H***".
func maskName(s string) string {
	words := strings.Fields(s)
	out := make([]string, 0, len(words))
	for _, w := range words {
		r, _ := utf8.DecodeRuneInString(w)
		out = append(out, string(r)+"***")
	}
	return strings.Join(out, " ")
}

// maskMobile keeps the first four characters (for +971, the country code)
// and the last two: "+971501234567" becomes "+971*******67".
func maskMobile(s string) string {
	if len(s) < 8 {
		return strings.Repeat("*", len(s))
	}
	return s[:4] + strings.Repeat("*", len(s)-6) + s[len(s)-2:]
}

// maskEmail keeps the local part's first character and the domain:
// "mariam@example.ae" becomes "m***@example.ae".
func maskEmail(s string) string {
	at := strings.LastIndexByte(s, '@')
	if at < 1 {
		return "***"
	}
	r, _ := utf8.DecodeRuneInString(s)
	return string(r) + "***" + s[at:]
}
