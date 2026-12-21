// Package product is Mizan's product engine: banking products defined as Go
// code that call only the ledger. A product sets up a contract's ledger
// accounts and runs a daily hook for each business date; every posting it
// makes carries an idempotency key derived from (product, contract, what,
// when), so rerunning any day posts nothing new. The engine keeps no
// database: the ledger is the only state (docs/design/product-engine.md).
//
// Two products exist: Wakala savings (expected profit at a rate published
// each month, accrued daily, trued up to the declared pool return at month
// end through per-contract reserves, paid monthly; early closure) and
// Murabaha financing (asset purchase and sale at cost plus profit, deferred
// profit released at the effective rate and suspended while non-performing,
// instalments, late charges to charity, early settlement with a rebate).
package product

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
)

// Product is one banking product, written as code. Implementations must be
// safe to call again with the same arguments: every ledger effect goes
// through Run.Post with a key that names exactly one effect.
type Product interface {
	// Code is the product code stored on the contract's ledger accounts.
	Code() string
	// Validate checks a contract's terms before anything is posted.
	Validate(c Contract) error
	// SetUp opens the contract's accounts and makes its opening postings
	// (Murabaha: purchase and sale). Idempotent.
	SetUp(ctx context.Context, r *Run, c Contract) error
	// EndOfDay runs the product's daily hook for r.Date. It also catches up
	// days it missed in the current period, and checks its own accounts
	// against what it computed. Idempotent per (contract, date).
	EndOfDay(ctx context.Context, r *Run, c Contract) error
}

// Contract is one customer's contract for a product.
type Contract struct {
	ID         uuid.UUID      `json:"id"`
	Product    string         `json:"product"`
	CustomerID uuid.UUID      `json:"customer_id"`
	Currency   money.Currency `json:"currency"`
	// Wakala terms; optional for product "wakala_savings".
	Wakala *WakalaTerms `json:"wakala,omitempty"`
	// Murabaha terms; set for product "murabaha" only.
	Murabaha *MurabahaTerms `json:"murabaha,omitempty"`
}

// WakalaTerms are a Wakala contract's optional terms.
type WakalaTerms struct {
	// The customer's current account; the balance is paid there when the
	// contract closes. Required with CloseOn.
	CustomerAccountID uuid.UUID `json:"customer_account_id,omitempty"`
	// CloseOn, YYYY-MM-DD, is the date the customer asked to close the
	// contract early. Profit is paid pro rata up to and including that day.
	CloseOn string `json:"close_on,omitempty"`
}

// MurabahaTerms are fixed when the contract is signed.
type MurabahaTerms struct {
	// The customer's current account; instalments and late charges are
	// debited from it.
	CustomerAccountID uuid.UUID `json:"customer_account_id"`
	// The bank's purchase cost of the asset, in minor units.
	CostMinor int64 `json:"cost_minor"`
	// The agreed profit, fixed at signing, in minor units.
	ProfitMinor int64 `json:"profit_minor"`
	// Number of monthly instalments.
	Instalments int `json:"instalments"`
	// First due date, YYYY-MM-DD. Later ones keep its day of month.
	FirstDue string `json:"first_due"`
	// Charge for an instalment paid more than the grace period late, in
	// minor units. Paid to charity, never to bank income. Zero for none.
	LateChargeMinor int64 `json:"late_charge_minor"`
	// SettleOn, YYYY-MM-DD, is the date the customer asked to settle the
	// whole contract early. Empty for none.
	SettleOn string `json:"settle_on,omitempty"`
	// SettlementRebate is the share of the unearned profit the bank waives
	// (ibra') on early settlement, a decimal fraction from "0" to "1". The
	// rebate is at the bank's discretion, so it is set per contract when
	// the settlement is agreed. Empty means no rebate.
	SettlementRebate string `json:"settlement_rebate,omitempty"`
}

// Book lists the contracts the engine runs. The engine does not own
// contract data; v1 reads it from a file (cmd/product) or memory (tests).
type Book interface {
	Contracts(ctx context.Context) ([]Contract, error)
}

// MemoryBook is a Book held in memory. It is also the WakalaRates source:
// the rates the bank publishes for each month.
type MemoryBook struct {
	mu     sync.Mutex
	cs     []Contract
	months map[string]WakalaMonth
}

// Add appends contracts.
func (b *MemoryBook) Add(cs ...Contract) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cs = append(b.cs, cs...)
}

// Contracts returns a copy of the contracts.
func (b *MemoryBook) Contracts(context.Context) ([]Contract, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Contract(nil), b.cs...), nil
}

// SetWakalaMonth publishes a month's expected profit rate, or declares its
// pool return. The expected rate must be published before the month starts
// and never changes; the pool return is declared once and never changes
// either. Both are inputs to postings whose idempotency keys are already in
// the ledger, so a change could only fail later (IDEMPOTENCY_KEY_REUSED).
func (b *MemoryBook) SetWakalaMonth(m WakalaMonth) error {
	if _, err := m.parse(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.months == nil {
		b.months = map[string]WakalaMonth{}
	}
	if old, ok := b.months[m.Month]; ok {
		if old.ExpectedRate != m.ExpectedRate || old.PublishedOn != m.PublishedOn ||
			(old.PoolReturn != "" && old.PoolReturn != m.PoolReturn) {
			return fmt.Errorf("%w: %s is already published (expected %s, pool return %q) and may not change",
				ErrRates, m.Month, old.ExpectedRate, old.PoolReturn)
		}
	}
	b.months[m.Month] = m
	return nil
}

// WakalaMonth implements WakalaRates.
func (b *MemoryBook) WakalaMonth(month time.Time) (WakalaMonth, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m, ok := b.months[month.Format(monthLayout)]
	return m, ok
}

// bookFile is the object form of the book file.
type bookFile struct {
	Contracts    []Contract    `json:"contracts"`
	WakalaMonths []WakalaMonth `json:"wakala_months"`
}

// LoadBook reads the book: either a JSON array of contracts, or an object
// {"contracts": [...], "wakala_months": [...]} that also carries the Wakala
// rates published for each month. Unknown fields are refused, contract ids
// must be unique and each month is checked as SetWakalaMonth does.
func LoadBook(r io.Reader) (*MemoryBook, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("product: book: %w", err)
	}
	var f bookFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
		err = dec.Decode(&f.Contracts)
	} else if err = dec.Decode(&f); err == nil && f.Contracts == nil {
		err = errors.New(`"contracts" is missing`)
	}
	if err != nil {
		return nil, fmt.Errorf("product: book: %w", err)
	}
	seen := map[uuid.UUID]bool{}
	for _, c := range f.Contracts {
		if c.ID == uuid.Nil || seen[c.ID] {
			return nil, fmt.Errorf("product: book: contract id %q is empty or repeated", c.ID)
		}
		seen[c.ID] = true
	}
	b := &MemoryBook{cs: f.Contracts}
	for _, m := range f.WakalaMonths {
		if _, dup := b.WakalaMonth(mustMonth(m.Month)); dup {
			return nil, fmt.Errorf("product: book: Wakala month %s is repeated", m.Month)
		}
		if err := b.SetWakalaMonth(m); err != nil {
			return nil, fmt.Errorf("product: book: %w", err)
		}
	}
	return b, nil
}

// mustMonth parses YYYY-MM, or returns the zero time (which no month
// matches).
func mustMonth(s string) time.Time {
	t, _ := time.Parse(monthLayout, s)
	return t
}

// ErrInvalidContract is returned for contract terms a product refuses.
var ErrInvalidContract = errors.New("product: invalid contract")

// Date returns the calendar date y-m-d as UTC midnight, the form every
// date in this package takes.
func Date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ParseDate parses YYYY-MM-DD.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("product: date %q: want YYYY-MM-DD", s)
	}
	return t, nil
}

func civil(t time.Time) time.Time { return Date(t.Year(), t.Month(), t.Day()) }

func monthStart(t time.Time) time.Time { return Date(t.Year(), t.Month(), 1) }

// monthEnd is the last calendar day of t's month.
func monthEnd(t time.Time) time.Time { return Date(t.Year(), t.Month()+1, 0) }

// key builds an idempotency key: product:contract:what:when. Every effect
// of the engine has exactly one key, so the ledger's per-service
// idempotency is the engine's run log.
func key(product string, contract uuid.UUID, parts ...string) string {
	return strings.Join(append([]string{product, contract.String()}, parts...), ":")
}
