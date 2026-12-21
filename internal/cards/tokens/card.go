package tokens

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// DefaultBIN is the only issuer prefix the vault accepts unless configured
// otherwise: the simulated network's test range (internal/cardnet). A real
// card number cannot be tokenised by mistake.
const DefaultBIN = "400000"

// Errors. None of them ever carries a card number.
var (
	// ErrPAN means the value is not a 12 to 19 digit, Luhn-valid number.
	ErrPAN = errors.New("tokens: not a valid card number")
	// ErrBIN means the number is valid but not in one of the vault's ranges.
	ErrBIN = errors.New("tokens: card number outside the accepted ranges")
	// ErrExpiry means the expiry is not YYMM with a month 01 to 12.
	ErrExpiry = errors.New("tokens: expiry must be YYMM")
	// ErrToken means the value is not in the token format.
	ErrToken = errors.New("tokens: not a token")
	// ErrNotFound means no card has that token, or that number.
	ErrNotFound = errors.New("tokens: not found")
	// ErrConflict means a row changed under a rewrap or reindex; run again.
	ErrConflict = errors.New("tokens: row changed concurrently")
)

// Token is a card token: "ctk_" and 32 hex digits, 128 random bits. It is
// not derived from the card number in any way, never passes a Luhn check and
// cannot be mistaken for a card number. A token is not secret by itself; the
// mapping to the number is, and only the vault holds it.
type Token string

var tokenRE = regexp.MustCompile(`^ctk_[0-9a-f]{32}$`)

// ParseToken checks the format.
func ParseToken(s string) (Token, error) {
	if !tokenRE.MatchString(s) {
		return "", ErrToken
	}
	return Token(s), nil
}

func newToken() (Token, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("tokens: random: %w", err)
	}
	return Token("ctk_" + hex.EncodeToString(b[:])), nil
}

// Card is a detokenised card. Its fields are iso8583's masking types, so
// fmt (%v, %+v, %#v, %s, %q), slog and JSON all print the masked forms; only
// PAN.Reveal and Expiry.Reveal give the digits.
type Card struct {
	PAN    iso8583.PAN
	Expiry iso8583.Expiry
}

// String prints the masked number only.
func (c Card) String() string { return "tokens.Card{PAN:" + c.PAN.Masked() + " Expiry:****}" }

// GoString keeps %#v masked.
func (c Card) GoString() string { return c.String() }

// LogValue keeps slog masked.
func (c Card) LogValue() slog.Value {
	return slog.GroupValue(slog.String("pan", c.PAN.Masked()), slog.String("expiry", "****"))
}

// Masked is what any part of the cards service may see: the token and the
// truncated number (first six and last four digits).
type Masked struct {
	Token  Token  `json:"token"`
	First6 string `json:"first6"`
	Last4  string `json:"last4"`
	Length int    `json:"length"`
}

// String is the masked number, e.g. 400000******0002.
func (m Masked) String() string {
	stars := m.Length - 10
	if stars < 0 || len(m.First6) != 6 || len(m.Last4) != 4 {
		return strings.Repeat("*", 16)
	}
	return m.First6 + strings.Repeat("*", stars) + m.Last4
}

// checkPAN validates the number and its range without ever putting it in an
// error.
func checkPAN(pan string, bins []string) error {
	if len(pan) < 12 || len(pan) > 19 || !digits(pan) || !luhn(pan) {
		return ErrPAN
	}
	for _, b := range bins {
		if strings.HasPrefix(pan, b) {
			return nil
		}
	}
	return ErrBIN
}

func checkExpiry(e string) error {
	if len(e) != 4 || !digits(e) || e[2:] < "01" || e[2:] > "12" {
		return ErrExpiry
	}
	return nil
}

func digits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// luhn reports whether s (ASCII digits) passes the Luhn mod-10 check.
func luhn(s string) bool {
	sum, dbl := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if dbl {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		dbl = !dbl
	}
	return sum%10 == 0
}

func validBINs(bins []string) ([]string, error) {
	if len(bins) == 0 {
		return []string{DefaultBIN}, nil
	}
	out := make([]string, 0, len(bins))
	for _, b := range bins {
		if len(b) < 6 || len(b) > 8 || !digits(b) {
			return nil, fmt.Errorf("tokens: BIN %q must be 6 to 8 digits", b)
		}
		out = append(out, b)
	}
	return out, nil
}

// payload is what the envelope encrypts: the number, "=", the expiry.
func payload(pan, expiry string) []byte {
	b := make([]byte, 0, len(pan)+1+len(expiry))
	b = append(b, pan...)
	b = append(b, '=')
	return append(b, expiry...)
}

func parsePayload(b []byte) (Card, error) {
	i := strings.IndexByte(string(b), '=')
	if i < 0 {
		return Card{}, errors.New("tokens: malformed envelope payload")
	}
	pan, exp := string(b[:i]), string(b[i+1:])
	if len(pan) < 12 || len(pan) > 19 || !digits(pan) || !luhn(pan) || checkExpiry(exp) != nil {
		return Card{}, errors.New("tokens: malformed envelope payload")
	}
	return Card{PAN: iso8583.PAN(pan), Expiry: iso8583.Expiry(exp)}, nil
}

// indexLabel separates card number indexes from anything else ever hashed
// with the same key.
const indexLabel = "mizan/blind-index/pan/v1\x00"

func indexInput(pan string) []byte {
	b := make([]byte, 0, len(indexLabel)+len(pan))
	b = append(b, indexLabel...)
	return append(b, pan...)
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
