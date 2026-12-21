package iso8583

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// PAN is a primary account number. Its fmt, slog, JSON and text output is
// always masked to the first 6 and last 4 digits; Reveal returns the digits.
type PAN string

// Reveal returns the full PAN. Use it only at the simulated network boundary.
func (p PAN) Reveal() string { return string(p) }

// Masked returns the first 6 and last 4 digits with the rest as stars. A
// value too short to mask that way is all stars.
func (p PAN) Masked() string {
	n := len(p)
	if n < 12 {
		return strings.Repeat("*", n)
	}
	return string(p[:6]) + strings.Repeat("*", n-10) + string(p[n-4:])
}

// String implements the masking behaviour for PAN.
func (p PAN) String() string { return p.Masked() }

// GoString implements the masking behaviour for PAN.
func (p PAN) GoString() string { return `iso8583.PAN("` + p.Masked() + `")` }

// Format implements the masking behaviour for PAN.
func (p PAN) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, p.Masked()) }

// LogValue implements the masking behaviour for PAN.
func (p PAN) LogValue() slog.Value { return slog.StringValue(p.Masked()) }

// MarshalText implements the masking behaviour for PAN.
func (p PAN) MarshalText() ([]byte, error) { return []byte(p.Masked()), nil }

// Expiry is a card expiry date (YYMM). It always prints as stars.
type Expiry string

// Reveal returns the YYMM value.
func (e Expiry) Reveal() string { return string(e) }

const maskedExpiry = "****"

// String implements the masking behaviour for Expiry.
func (e Expiry) String() string { return maskedExpiry }

// GoString implements the masking behaviour for Expiry.
func (e Expiry) GoString() string { return `iso8583.Expiry("` + maskedExpiry + `")` }

// Format implements the masking behaviour for Expiry.
func (e Expiry) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, maskedExpiry) }

// LogValue implements the masking behaviour for Expiry.
func (e Expiry) LogValue() slog.Value { return slog.StringValue(maskedExpiry) }

// MarshalText implements the masking behaviour for Expiry.
func (e Expiry) MarshalText() ([]byte, error) { return []byte(maskedExpiry), nil }

// Redacted returns a one-line description of m that masks the PAN and shows
// only whether field 14 is present. It is what String, Format and GoString
// return.
func (m Message) Redacted() string {
	var b strings.Builder
	b.WriteString("iso8583.Message{MTI:" + m.MTI)
	add := func(no int, v string) {
		if v != "" {
			b.WriteString(" F" + fmt.Sprint(no) + ":" + v)
		}
	}
	for i := range fields {
		sp := &fields[i]
		switch sp.no {
		case 2:
			add(2, m.PAN.Masked())
		case 14:
			if m.Expiry != "" {
				add(14, maskedExpiry)
			}
		default:
			add(sp.no, sp.get(&m))
		}
	}
	b.WriteString("}")
	return b.String()
}

// String implements the masking behaviour for Message.
func (m Message) String() string { return m.Redacted() }

// GoString implements the masking behaviour for Message.
func (m Message) GoString() string { return m.Redacted() }

// Format implements the masking behaviour for Message.
func (m Message) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, m.Redacted()) }

// LogValue logs a group of non-sensitive fields and the masked PAN.
// LogValue implements the masking behaviour for Message.
func (m Message) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("mti", m.MTI)}
	if m.PAN != "" {
		attrs = append(attrs, slog.String("pan", m.PAN.Masked()))
	}
	for _, f := range []struct{ k, v string }{
		{"processing_code", m.ProcessingCode}, {"stan", m.STAN}, {"rrn", m.RRN},
		{"currency", m.Currency}, {"response_code", m.ResponseCode},
		{"terminal_id", m.TerminalID}, {"merchant_id", m.MerchantID},
	} {
		if f.v != "" {
			attrs = append(attrs, slog.String(f.k, f.v))
		}
	}
	if m.Currency != "" {
		attrs = append(attrs, slog.Int64("amount_minor", m.Amount))
	}
	return slog.GroupValue(attrs...)
}
