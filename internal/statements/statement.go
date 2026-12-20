// Package statements builds a customer's monthly account statement from the
// ledger and from nothing else: every figure comes from the ledger's gRPC
// API (GetAccount and ListEntries), and the statement is refused unless it
// ties out to the ledger's own balance.
//
// A statement covers one account and one calendar month of business dates
// (the ledger's effective_date, an Asia/Dubai date), not of UTC timestamps.
// All amounts are int64 minor units; nothing is rounded because nothing is
// divided. The output is deterministic: the same ledger state gives the same
// bytes, and the bytes carry a SHA-256 of their own content.
// See docs/design/statements.md.
package statements

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// SchemaVersion is the machine format's version. It changes only when a
// field is removed, renamed or changes meaning; adding a field does not.
const SchemaVersion = "mizan.statement/1"

// Timezone is the business calendar's zone. The ledger's business date is
// the Asia/Dubai date, so a month is a month of those dates.
const Timezone = "Asia/Dubai"

// Typed errors for errors.Is. Each means the statement was not produced.
var (
	// ErrBalanceMismatch: the entries the ledger returned do not add up to
	// the balance the ledger reports. The statement would be wrong.
	ErrBalanceMismatch = errors.New("statements: entries do not match the ledger balance")
	// ErrLedgerMoved: the ledger changed while the entries were being read.
	// Nothing is wrong; run it again.
	ErrLedgerMoved = errors.New("statements: the ledger changed while reading, retry")
	// ErrMonthNotOver: the month is not finished (or the clock says so).
	ErrMonthNotOver = errors.New("statements: the month is not over yet")
	// ErrBadRequest: the request itself is invalid.
	ErrBadRequest = errors.New("statements: invalid request")
	// ErrBadLedgerData: the ledger returned something a statement cannot be
	// built from (wrong currency, entries out of date order, unknown kind).
	ErrBadLedgerData = errors.New("statements: unexpected data from the ledger")
	// ErrTampered: Verify found a statement that disagrees with itself.
	ErrTampered = errors.New("statements: statement is not internally consistent")
)

// Statement is the machine format. Field order here is the order in the
// JSON, and the hash covers exactly that encoding, so do not reorder.
type Statement struct {
	SchemaVersion       string  `json:"schema_version"`
	Account             Account `json:"account"`
	Period              Period  `json:"period"`
	OpeningBalanceMinor int64   `json:"opening_balance_minor"`
	Entries             []Line  `json:"entries"`
	ClosingBalanceMinor int64   `json:"closing_balance_minor"`
	Totals              Totals  `json:"totals"`
	// Holds are authorisations placed in the period. They are not in any
	// balance above. See the design note: the ledger API does not say which
	// were later settled or released.
	Holds       []Hold `json:"holds"`
	ContentHash string `json:"content_hash"`
}

// Account identifies the statement's account without personal data beyond
// what the caller passed in.
type Account struct {
	// ID is the ledger's account id.
	ID       string `json:"id"`
	Currency string `json:"currency"`
	// Exponent is the number of minor-unit decimals (AED: 2).
	Exponent int `json:"exponent"`
	// NormalSide is the side that increases the balance: "credit" for a
	// customer deposit account (a liability of the bank).
	NormalSide string `json:"normal_side"`
	IBANMasked string `json:"iban_masked,omitempty"`
	// Holder is a display name the caller supplied; the ledger has none.
	Holder string `json:"holder,omitempty"`
}

// Period is the statement month.
type Period struct {
	Month    string `json:"month"` // 2026-02
	From     string `json:"from"`  // first business date, inclusive
	To       string `json:"to"`    // last business date, inclusive
	Timezone string `json:"timezone"`
	// Basis says what the dates are: business dates, not timestamps.
	Basis string `json:"basis"`
}

// Line is one entry that moved the balance.
type Line struct {
	Seq          int    `json:"seq"`
	BusinessDate string `json:"business_date"`
	// PostedAt is when the ledger recorded it, as Asia/Dubai local time with
	// its offset. The business date, not this, decides the month.
	PostedAt            string `json:"posted_at"`
	TransactionID       string `json:"transaction_id"`
	Kind                string `json:"kind"` // posted, post_pending
	Code                string `json:"code"`
	Description         string `json:"description"`
	ExternalRef         string `json:"external_ref,omitempty"`
	DebitMinor          int64  `json:"debit_minor"`
	CreditMinor         int64  `json:"credit_minor"`
	RunningBalanceMinor int64  `json:"running_balance_minor"`
}

// Hold is one authorisation placed in the period.
type Hold struct {
	BusinessDate  string `json:"business_date"`
	PostedAt      string `json:"posted_at"`
	TransactionID string `json:"transaction_id"`
	Code          string `json:"code"`
	Description   string `json:"description"`
	ExternalRef   string `json:"external_ref,omitempty"`
	Side          string `json:"side"` // debit or credit
	AmountMinor   int64  `json:"amount_minor"`
}

// Totals of the lines.
type Totals struct {
	DebitsMinor  int64 `json:"debits_minor"`
	CreditsMinor int64 `json:"credits_minor"`
	DebitCount   int   `json:"debit_count"`
	CreditCount  int   `json:"credit_count"`
	HoldCount    int   `json:"hold_count"`
}

// encode is the one JSON encoding: two-space indent, no HTML escaping, a
// trailing newline.
func encode(s *Statement) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(s); err != nil {
		return nil, fmt.Errorf("statements: encode: %w", err)
	}
	return b.Bytes(), nil
}

// hashOf is the SHA-256 of the encoding with content_hash empty.
func hashOf(s *Statement) (string, error) {
	c := *s
	c.ContentHash = ""
	b, err := encode(&c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Seal sets ContentHash.
func (s *Statement) Seal() error {
	h, err := hashOf(s)
	if err != nil {
		return err
	}
	s.ContentHash = h
	return nil
}

// JSON is the machine-readable statement.
func (s *Statement) JSON() ([]byte, error) { return encode(s) }

// Decode reads a statement from its JSON. Unknown fields are refused, so a
// reader notices a newer schema instead of dropping fields.
func Decode(b []byte) (*Statement, error) {
	var s Statement
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("statements: decode: %w", err)
	}
	if s.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("statements: schema %q, this build reads %q", s.SchemaVersion, SchemaVersion)
	}
	return &s, nil
}

// Verify recomputes everything a reader can check without the ledger: each
// running balance, the totals, the identity
//
//	opening + increases - decreases = closing
//
// (increases are credits for a credit-normal account) and the content hash.
// It cannot tell that a statement was regenerated from different ledger
// data; Generate's tie to the ledger's own balance does that.
func Verify(s *Statement) error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrTampered, fmt.Sprintf(format, a...))
	}
	if s.SchemaVersion != SchemaVersion {
		return fail("schema %q", s.SchemaVersion)
	}
	credit := s.Account.NormalSide == "credit"
	if !credit && s.Account.NormalSide != "debit" {
		return fail("normal side %q", s.Account.NormalSide)
	}
	bal := s.OpeningBalanceMinor
	var debits, credits int64
	var nd, nc int
	var err error
	for i, l := range s.Entries {
		if l.Seq != i+1 {
			return fail("line %d has seq %d", i+1, l.Seq)
		}
		if (l.DebitMinor > 0) == (l.CreditMinor > 0) || l.DebitMinor < 0 || l.CreditMinor < 0 {
			return fail("line %d is not one positive debit or credit", l.Seq)
		}
		if l.BusinessDate < s.Period.From || l.BusinessDate > s.Period.To {
			return fail("line %d is dated %s, outside the period", l.Seq, l.BusinessDate)
		}
		d := l.CreditMinor - l.DebitMinor
		if !credit {
			d = -d
		}
		if bal, err = addMinor(bal, d); err != nil {
			return fail("line %d: %v", l.Seq, err)
		}
		if bal != l.RunningBalanceMinor {
			return fail("line %d running balance %d, recomputed %d", l.Seq, l.RunningBalanceMinor, bal)
		}
		if l.DebitMinor > 0 {
			nd++
			debits, err = addMinor(debits, l.DebitMinor)
		} else {
			nc++
			credits, err = addMinor(credits, l.CreditMinor)
		}
		if err != nil {
			return fail("totals: %v", err)
		}
	}
	if bal != s.ClosingBalanceMinor {
		return fail("opening + movements = %d, closing says %d", bal, s.ClosingBalanceMinor)
	}
	t := Totals{DebitsMinor: debits, CreditsMinor: credits, DebitCount: nd, CreditCount: nc, HoldCount: len(s.Holds)}
	if t != s.Totals {
		return fail("totals %+v, recomputed %+v", s.Totals, t)
	}
	want, err := hashOf(s)
	if err != nil {
		return err
	}
	if want != s.ContentHash {
		return fail("content hash %s, recomputed %s", s.ContentHash, want)
	}
	return nil
}

func addMinor(a, b int64) (int64, error) {
	if (b > 0 && a > 1<<63-1-b) || (b < 0 && a < -1<<63-b) {
		return 0, errors.New("amount overflows int64")
	}
	return a + b, nil
}
