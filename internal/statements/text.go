package statements

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FormatMinor writes minor units as a decimal with thousands separators and
// exactly exp decimals: FormatMinor(-123456, 2) is "-1,234.56". It never
// rounds; minor units are already the smallest unit.
func FormatMinor(minor int64, exp int) string {
	neg := minor < 0
	u := uint64(minor) //nolint:gosec // two's complement negation below handles MinInt64
	if neg {
		u = -u
	}
	s := strconv.FormatUint(u, 10)
	for len(s) <= exp {
		s = "0" + s
	}
	whole, frac := s[:len(s)-exp], s[len(s)-exp:]
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if exp > 0 {
		b.WriteByte('.')
		b.WriteString(frac)
	}
	return b.String()
}

// clean makes free text safe for one line of plain text.
func clean(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s))
}

// Text is the human-readable statement: plain text, fixed columns, no
// timestamps of its own, so the same statement always renders the same bytes.
func (s *Statement) Text() []byte {
	exp := s.Account.Exponent
	amt := func(m int64) string { return FormatMinor(m, exp) }
	var b strings.Builder
	line := func(format string, a ...any) { b.WriteString(strings.TrimRight(fmt.Sprintf(format, a...), " ") + "\n") }

	line("MIZAN - STATEMENT OF ACCOUNT")
	line("============================")
	if s.Account.IBANMasked != "" {
		line("Account        %s", s.Account.IBANMasked)
	}
	if s.Account.Holder != "" {
		line("Holder         %s", clean(s.Account.Holder))
	}
	line("Account ref    %s", s.Account.ID)
	line("Currency       %s", s.Account.Currency)
	line("Period         %s to %s (business dates, %s)", s.Period.From, s.Period.To, s.Period.Timezone)
	line("")
	line("Opening balance   %s %s", amt(s.OpeningBalanceMinor), s.Account.Currency)
	line("Total debits      %s %s  (%d)", amt(s.Totals.DebitsMinor), s.Account.Currency, s.Totals.DebitCount)
	line("Total credits     %s %s  (%d)", amt(s.Totals.CreditsMinor), s.Account.Currency, s.Totals.CreditCount)
	line("Closing balance   %s %s", amt(s.ClosingBalanceMinor), s.Account.Currency)
	line("")

	if len(s.Entries) == 0 {
		line("No transactions in this period.")
	} else {
		rows := [][]string{{"Date", "Posted (" + s.Period.Timezone + ")", "Code", "Debit", "Credit", "Balance", "Description"}}
		for _, l := range s.Entries {
			d, c := "", ""
			if l.DebitMinor > 0 {
				d = amt(l.DebitMinor)
			} else {
				c = amt(l.CreditMinor)
			}
			rows = append(rows, []string{l.BusinessDate, local(l.PostedAt), l.Code, d, c, amt(l.RunningBalanceMinor), describe(l.Description, l.ExternalRef)})
		}
		table(line, rows, []bool{false, false, false, true, true, true, false})
	}
	line("")

	line("Holds placed in this period (not included in the balances above)")
	if len(s.Holds) == 0 {
		line("  None.")
	} else {
		rows := [][]string{{"Date", "Posted (" + s.Period.Timezone + ")", "Code", "Debit", "Credit", "", "Description"}}
		for _, h := range s.Holds {
			d, c := "", ""
			if h.Side == "debit" {
				d = amt(h.AmountMinor)
			} else {
				c = amt(h.AmountMinor)
			}
			rows = append(rows, []string{h.BusinessDate, local(h.PostedAt), h.Code, d, c, "", describe(h.Description, h.ExternalRef)})
		}
		table(line, rows, []bool{false, false, false, true, true, false, false})
		line("  A hold that was settled also appears above as its own entry; a hold that")
		line("  was released or expired moved no money. This list does not say which.")
	}
	line("")
	line("Dates are business dates of the bank's ledger, not the time of the entry.")
	line("Amounts are in %s. Debits reduce and credits increase the balance.", s.Account.Currency)
	line("Schema         %s", s.SchemaVersion)
	line("Content hash   %s", s.ContentHash)
	line("(SHA-256 of the machine-readable JSON statement; the same figures, the same hash.)")
	return []byte(b.String())
}

func local(rfc3339 string) string {
	if len(rfc3339) >= 19 {
		return strings.Replace(rfc3339[:19], "T", " ", 1)
	}
	return rfc3339
}

func describe(desc, ref string) string {
	desc = clean(desc)
	if ref = clean(ref); ref != "" {
		if desc != "" {
			desc += " "
		}
		desc += "[ref " + ref + "]"
	}
	return desc
}

// table prints rows with columns padded to their widest cell; right-aligned
// columns are for amounts. The last column is not padded.
func table(line func(string, ...any), rows [][]string, right []bool) {
	w := make([]int, len(right))
	for _, r := range rows {
		for i, c := range r {
			if n := utf8.RuneCountInString(c); n > w[i] {
				w[i] = n
			}
		}
	}
	for ri, r := range rows {
		var sb strings.Builder
		sb.WriteString(" ")
		for i, c := range r {
			pad := strings.Repeat(" ", w[i]-utf8.RuneCountInString(c))
			switch {
			case i == len(r)-1:
				sb.WriteString(" " + c)
			case right[i]:
				sb.WriteString(" " + pad + c)
			default:
				sb.WriteString(" " + c + pad)
			}
		}
		line("%s", sb.String())
		if ri == 0 {
			line("%s", " "+strings.Repeat("-", sb.Len()-1))
		}
	}
}
