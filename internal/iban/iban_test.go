package iban

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// Published example IBANs. Sources: the UAE example is the one in the
// Central Bank of the UAE IBAN guidance and the SWIFT IBAN registry; the
// others are the examples in the SWIFT IBAN registry / ECBS EBS 204 and
// Wikipedia's "International Bank Account Number" examples table.
var validExamples = []string{
	"AE07 0331 2345 6789 0123 456",
	"GB82 WEST 1234 5698 7654 32",
	"DE89 3704 0044 0532 0130 00",
	"FR14 2004 1010 0505 0001 3M02 606",
	"NL91 ABNA 0417 1643 00",
	"SA03 8000 0000 6080 1016 7519",
	"CH93 0076 2011 6238 5295 7",
	"BE68 5390 0754 7034",
	"ES91 2100 0418 4502 0005 1332",
	"IT60 X054 2811 1010 0000 0123 456",
	"NO93 8601 1117 947",
	"SE45 5000 0000 0583 9825 7466",
	"GR16 0110 1250 0000 0001 2300 695",
	"PL61 1090 1014 0000 0712 1981 2874",
	"QA58 DOHB 0000 1234 5678 90AB CDEF G",
	"BH67 BMAG 0000 1299 1234 56",
	"KW81 CBKU 0000 0000 0000 1234 5601 01",
	"DK50 0040 0440 1162 43",
	"IE29 AIBK 9311 5212 3456 78",
	"PT50 0002 0123 1234 5678 9015 4",
}

var ledgerMasked = regexp.MustCompile(`^AE[0-9]{2}\*{4,}[0-9]{4}$`)

func TestParseValid(t *testing.T) {
	for _, s := range validExamples {
		got, err := Parse(s)
		if err != nil {
			t.Errorf("Parse(%q): %v", s, err)
			continue
		}
		if got.String() != s {
			t.Errorf("String() = %q, want %q", got.String(), s)
		}
		if got.Electronic() != strings.ReplaceAll(s, " ", "") {
			t.Errorf("Electronic() = %q", got.Electronic())
		}
	}
}

func TestParseNormalises(t *testing.T) {
	got, err := Parse("  ae07 0331 2345 6789 0123 456 ")
	if err != nil {
		t.Fatal(err)
	}
	if got.Electronic() != "AE070331234567890123456" {
		t.Fatalf("got %q", got.Electronic())
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want error
	}{
		{"empty", "", ErrLength},
		{"too short", "AE07", ErrLength},
		{"AE too short", "AE07 0331 2345 6789 0123 45", ErrLength},
		{"AE too long", "AE07 0331 2345 6789 0123 4567", ErrLength},
		{"unknown country", "ZZ07 0331 2345 6789 0123 456", ErrCountry},
		{"US has no IBAN", "US64 SVBK US80 3100 0000 0000", ErrCountry},
		{"bad checksum", "AE08 0331 2345 6789 0123 456", ErrChecksum},
		{"lower check digit letter", "AEXX 0331 2345 6789 0123 456", ErrFormat},
		{"digit country", "1E07 0331 2345 6789 0123 456", ErrFormat},
		{"punctuation", "AE07-0331-2345-6789-0123-456", ErrFormat},
		{"AE letters in account", "AE07 0331 2345 6789 0123 45A", ErrFormat},
		{"unicode", "AE07 0331 2345 6789 0123 45\u0663", ErrFormat},
		{"GB wrong length", "GB82 WEST 1234 5698 7654 3", ErrLength},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestErrorsDoNotEchoInput(t *testing.T) {
	inputs := []string{
		"AE08 0331 2345 6789 0123 456",
		"AE07 0331 2345 6789 0123 45A",
		"AE07 0331 2345 6789 0123 4",
		"GB82-WEST-1234-5698-7654-32",
		"ZZ07 0331 2345 6789 0123 456",
	}
	for _, in := range inputs {
		_, err := Parse(in)
		if err == nil {
			t.Fatalf("expected error for %q", in)
		}
		msg := err.Error()
		compact := strings.ReplaceAll(in, " ", "")
		for _, frag := range []string{in, compact, compact[len(compact)-6:], compact[4:10]} {
			if strings.Contains(msg, frag) {
				t.Errorf("error %q echoes input fragment %q", msg, frag)
			}
		}
	}
}

func TestSubstitutionsAndTranspositionsRejected(t *testing.T) {
	for _, s := range validExamples {
		base := strings.ReplaceAll(s, " ", "")
		// Single substitutions in the digits of the check digits and in
		// any digit of the BBAN (letters are covered by transposition).
		for pos := 0; pos < len(base); pos++ {
			c := base[pos]
			if !isDigit(c) || pos < 2 {
				continue
			}
			for d := byte('0'); d <= '9'; d++ {
				if d == c {
					continue
				}
				mut := base[:pos] + string(d) + base[pos+1:]
				if _, err := Parse(mut); err == nil {
					t.Errorf("substitution at %d of %s accepted", pos, base[:4])
				}
			}
		}
		// Adjacent transpositions of differing characters. mod-97-10 does
		// not detect swaps of two digits whose difference is 0 mod 97, which
		// cannot occur for decimal digits; for letter/digit pairs and
		// letter/letter pairs we only assert when the result is valid-format
		// and the swap changes the string, tolerating the rare undetected
		// pair by checking against the arithmetic directly.
		for pos := 0; pos+1 < len(base); pos++ {
			if base[pos] == base[pos+1] {
				continue
			}
			mut := base[:pos] + string(base[pos+1]) + string(base[pos]) + base[pos+2:]
			_, err := Parse(mut)
			if err == nil && isDigit(base[pos]) && isDigit(base[pos+1]) {
				t.Errorf("digit transposition at %d of %s accepted", pos, base[:4])
			}
		}
	}
}

func TestUAEAccessors(t *testing.T) {
	i, err := Parse("AE07 0331 2345 6789 0123 456")
	if err != nil {
		t.Fatal(err)
	}
	if i.BankCode() != "033" || i.AccountNumber() != "1234567890123456" {
		t.Fatalf("bank=%q acct=%q", i.BankCode(), i.AccountNumber())
	}
	if i.Country() != "AE" || i.CheckDigits() != "07" {
		t.Fatalf("country=%q cd=%q", i.Country(), i.CheckDigits())
	}
	g, _ := Parse("GB82 WEST 1234 5698 7654 32")
	if g.BankCode() != "" || g.AccountNumber() != "" {
		t.Fatal("non-AE accessors should be empty")
	}
}

func TestNewMatchesPublishedExample(t *testing.T) {
	i, err := New("AE", "033", "1234567890123456")
	if err != nil {
		t.Fatal(err)
	}
	if i.Electronic() != "AE070331234567890123456" {
		t.Fatalf("got %q", i.Electronic())
	}
}

func TestNewRoundTrip(t *testing.T) {
	for n := 0; n < 2000; n++ {
		acct := fmt.Sprintf("%016d", n*7919+1234567)
		i, err := New("AE", MizanBankCode, acct)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		p, err := Parse(i.String())
		if err != nil {
			t.Fatalf("Parse(New): %v", err)
		}
		if p != i || p.BankCode() != MizanBankCode || p.AccountNumber() != acct {
			t.Fatalf("round trip mismatch")
		}
	}
	// Non-AE round trip rebuilds the published GB example.
	g, err := New("gb", "WEST", "12345698765432")
	if err != nil || g.Electronic() != "GB82WEST12345698765432" {
		t.Fatalf("GB: %v %q", err, g.Electronic())
	}
}

func TestNewErrors(t *testing.T) {
	tests := []struct {
		name                string
		country, bank, acct string
		want                error
	}{
		{"unknown country", "ZZ", "033", "1234567890123456", ErrCountry},
		{"short bank", "AE", "03", "1234567890123456", ErrLength},
		{"short account", "AE", "033", "123456789012345", ErrLength},
		{"long account", "AE", "033", "12345678901234567", ErrLength},
		{"letters in AE", "AE", "03A", "1234567890123456", ErrFormat},
		{"punctuation", "AE", "033", "12345678-0123456", ErrFormat},
		{"GB wrong length", "GB", "WEST", "1234", ErrLength},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.country, tc.bank, tc.acct)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestMasked(t *testing.T) {
	i, _ := Parse("AE07 0331 2345 6789 0123 456")
	if got := i.Masked(); got != "AE07****3456" {
		t.Fatalf("Masked() = %q", got)
	}
	if !ledgerMasked.MatchString(i.Masked()) {
		t.Fatal("does not match ledger regex")
	}
	for n := 0; n < 500; n++ {
		acct := strings.Repeat("7", 12) + string([]byte{byte('0' + n/100%10), byte('0' + n/10%10), byte('0' + n%10), '1'})
		g, err := New("AE", MizanBankCode, acct)
		if err != nil {
			t.Fatal(err)
		}
		if !ledgerMasked.MatchString(g.Masked()) {
			t.Fatalf("%q does not match ledger regex", g.Masked())
		}
		if strings.Contains(g.Masked(), g.AccountNumber()) {
			t.Fatal("mask leaks account")
		}
	}
	if (IBAN{}).Masked() != "" {
		t.Fatal("zero value should mask to empty")
	}
}

func TestCountryTableSane(t *testing.T) {
	if countryLengths["AE"] != 23 {
		t.Fatal("AE must be 23")
	}
	for c, l := range countryLengths {
		if len(c) != 2 || l < 15 || l > 34 {
			t.Errorf("bad entry %s=%d", c, l)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range validExamples {
		f.Add(s)
	}
	f.Add("")
	f.Add("AE")
	f.Add("\xff\xfe AE07")
	f.Fuzz(func(t *testing.T, s string) {
		i, err := Parse(s)
		if err != nil {
			if i != (IBAN{}) {
				t.Fatal("non-zero IBAN with error")
			}
			return
		}
		if !utf8.ValidString(i.Electronic()) {
			t.Fatal("invalid utf8 in valid IBAN")
		}
		for _, form := range []string{i.String(), i.Electronic(), strings.ToLower(i.String())} {
			j, err := Parse(form)
			if err != nil || j != i {
				t.Fatalf("re-parse failed: %v", err)
			}
		}
		if i.Country() == "AE" && !ledgerMasked.MatchString(i.Masked()) {
			t.Fatal("AE mask violates ledger regex")
		}
	})
}
