// Package recon reconciles Mizan's position on the instant-payment rail for
// one business date (task P3.9). It is a three-way match, by UETR:
//
//	the rail's camt.053 statements for the date (what settled at the rail)
//	  <-> payments records (what Mizan thinks it sent and received)
//	  <-> ledger entries dated that day on the rail settlement account
//
// Every UETR seen in any of the three becomes one item of a deterministic
// report: matched, a returned pair (an inbound payment returned, or an
// outbound payment returned, on the same day, netting to zero), or a break.
// Breaks are stored with a status staff move (open, explained, resolved),
// every move audited; a re-run of the same date that finds the same thing
// writes nothing. See docs/design/reconciliation.md.
//
// Nothing here holds personal data: statements are read for amounts, UETRs
// and end-to-end ids only; IBANs and names never reach a report, a break or
// a log line.
package recon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Item types. Matched and returned pairs are not breaks.
const (
	TypeMatched      = "matched"
	TypeReturnedPair = "returned_pair"

	// BreakAmountMismatch: the rail, the ledger and the payment disagree on
	// the amount (or currency).
	BreakAmountMismatch = "amount_mismatch"
	// BreakMissingPayment: on the rail's statement, no payment has the UETR
	// (a missed inbound: the rail does not retry callbacks).
	BreakMissingPayment = "missing_payment"
	// BreakMissingOnRail: the ledger moved money for a payment that day and
	// the rail's statement does not show it.
	BreakMissingOnRail = "missing_on_rail"
	// BreakMissingPosting: on the rail and in payments, but no ledger
	// posting that day (for example an inbound payment stored but not yet
	// credited, or an outbound one whose ACSC was lost).
	BreakMissingPosting = "missing_posting"
	// BreakLedgerWithoutPayment: a posting on the settlement account that no
	// rail payment explains.
	BreakLedgerWithoutPayment = "ledger_without_payment"
)

// BreakTypes lists the break types, in report order.
var BreakTypes = []string{BreakAmountMismatch, BreakLedgerWithoutPayment, BreakMissingOnRail,
	BreakMissingPayment, BreakMissingPosting}

// IsBreak reports whether an item type is a break.
func IsBreak(t string) bool { return t != TypeMatched && t != TypeReturnedPair }

// RailEntry is one camt.053 entry, signed from Mizan's side: a credit to a
// Mizan account (money in) is positive.
type RailEntry struct {
	UETR     string
	Currency string
	Minor    int64
}

// LedgerPosting is one transaction's net effect on the settlement account
// that day, signed the same way: the settlement account is an asset, so a
// debit (money in at the rail) is positive.
type LedgerPosting struct {
	TxnID       string
	Code        string
	ExternalRef string // payments sets the payment id
	Currency    string
	Minor       int64
}

// Payment is what reconciliation reads of a payments record: ids, codes and
// amounts, never the counterparty.
type Payment struct {
	ID         string
	Kind       string // internal, outbound, inbound, return
	State      string
	UETR       string // outbound and inbound
	Currency   string
	Amount     int64
	OriginalID string // return: the payment it returns
}

// Input is everything one date's match needs.
type Input struct {
	Date                time.Time
	SettlementAccountID string
	Statements          int
	Rail                []RailEntry
	Ledger              []LedgerPosting
	Payments            []Payment
}

// Item is one line of the report.
type Item struct {
	Type               string   `json:"type"`
	UETR               string   `json:"uetr,omitempty"`
	PaymentID          string   `json:"payment_id,omitempty"`
	PaymentKind        string   `json:"payment_kind,omitempty"`
	PaymentState       string   `json:"payment_state,omitempty"`
	PaymentAmountMinor *int64   `json:"payment_amount_minor,omitempty"`
	ReturnIDs          []string `json:"return_payment_ids,omitempty"`
	LedgerTxnIDs       []string `json:"ledger_txn_ids,omitempty"`
	Currency           string   `json:"currency"`
	RailEntries        int      `json:"rail_entries"`
	RailNetMinor       int64    `json:"rail_net_minor"`
	LedgerNetMinor     int64    `json:"ledger_net_minor"`
}

// Key identifies a break within its date: type and subject.
func (it Item) Key() string {
	if it.UETR != "" {
		return it.Type + ":uetr:" + it.UETR
	}
	return it.Type + ":txn:" + it.LedgerTxnIDs[0]
}

// Totals sums one side's movements in one currency.
type Totals struct {
	Entries      int   `json:"entries"`
	CreditsMinor int64 `json:"in_minor"`
	DebitsMinor  int64 `json:"out_minor"`
	NetMinor     int64 `json:"net_minor"`
}

func (t *Totals) add(minor int64) {
	t.Entries++
	if minor >= 0 {
		t.CreditsMinor += minor
	} else {
		t.DebitsMinor -= minor
	}
	t.NetMinor += minor
}

// Report is the deterministic outcome of one date's match: the same inputs
// always give the same bytes (no clocks, sorted items).
type Report struct {
	BusinessDate        string            `json:"business_date"`
	SettlementAccountID string            `json:"settlement_account_id"`
	Statements          int               `json:"statements"`
	Rail                map[string]Totals `json:"rail"`
	Ledger              map[string]Totals `json:"ledger"`
	// Suspense is the date's recon_suspense postings on the settlement
	// account (breaks of earlier dates moved to or back from suspense). They
	// are not rail movements: they are not in Ledger and make no item.
	Suspense map[string]Totals `json:"suspense,omitempty"`
	Counts   map[string]int    `json:"counts"`
	Breaks   int               `json:"breaks"`
	Items    []Item            `json:"items"`
}

// JSON renders the report and its sha256.
func (r Report) JSON() ([]byte, string, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, "", err
	}
	b = append(b, '\n')
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// BreakItems are the report's breaks, in report order.
func (r Report) BreakItems() []Item {
	var out []Item
	for _, it := range r.Items {
		if IsBreak(it.Type) {
			out = append(out, it)
		}
	}
	return out
}

// Summary is one line for logs and eod's report.
func (r Report) Summary() string {
	var parts []string
	for _, t := range BreakTypes {
		if n := r.Counts[t]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", t, n))
		}
	}
	s := fmt.Sprintf("reconciled %s: %d matched, %d returned pairs, %d breaks", r.BusinessDate,
		r.Counts[TypeMatched], r.Counts[TypeReturnedPair], r.Breaks)
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	return s
}

// group is everything known about one UETR.
type group struct {
	uetr    string
	rail    []RailEntry
	pay     *Payment
	returns []*Payment
	ledger  []LedgerPosting
}

func railKind(k string) bool { return k == "outbound" || k == "inbound" }

// Match classifies one date. It is pure: no I/O, no clock.
func Match(in Input) Report {
	rep := Report{
		BusinessDate: in.Date.Format(time.DateOnly), SettlementAccountID: in.SettlementAccountID,
		Statements: in.Statements, Rail: map[string]Totals{}, Ledger: map[string]Totals{},
		Counts: map[string]int{}, Items: []Item{},
	}
	byID := map[string]*Payment{}
	byUETR := map[string]*Payment{}
	for i := range in.Payments {
		p := &in.Payments[i]
		byID[p.ID] = p
		if p.UETR != "" && railKind(p.Kind) {
			byUETR[p.UETR] = p
		}
	}
	groups := map[string]*group{}
	get := func(u string) *group {
		g := groups[u]
		if g == nil {
			g = &group{uetr: u, pay: byUETR[u]}
			groups[u] = g
		}
		return g
	}
	for _, e := range in.Rail {
		t := rep.Rail[e.Currency]
		t.add(e.Minor)
		rep.Rail[e.Currency] = t
		g := get(e.UETR)
		g.rail = append(g.rail, e)
	}
	var orphans []LedgerPosting
	for _, l := range in.Ledger {
		if l.Code == SuspenseCode {
			if rep.Suspense == nil {
				rep.Suspense = map[string]Totals{}
			}
			t := rep.Suspense[l.Currency]
			t.add(l.Minor)
			rep.Suspense[l.Currency] = t
			continue
		}
		t := rep.Ledger[l.Currency]
		t.add(l.Minor)
		rep.Ledger[l.Currency] = t
		p := byID[strings.ToLower(l.ExternalRef)]
		if p != nil && p.Kind == "return" {
			p = byID[p.OriginalID]
		}
		if p == nil || !railKind(p.Kind) || p.UETR == "" {
			orphans = append(orphans, l)
			continue
		}
		g := get(p.UETR)
		g.ledger = append(g.ledger, l)
	}
	for _, p := range in.Payments {
		if p.Kind != "return" {
			continue
		}
		if o := byID[p.OriginalID]; o != nil && o.UETR != "" && groups[o.UETR] != nil {
			pp := p
			groups[o.UETR].returns = append(groups[o.UETR].returns, &pp)
		}
	}

	for _, g := range groups {
		rep.Items = append(rep.Items, classify(g))
	}
	for _, l := range orphans {
		rep.Items = append(rep.Items, Item{Type: BreakLedgerWithoutPayment, LedgerTxnIDs: []string{l.TxnID},
			Currency: l.Currency, LedgerNetMinor: l.Minor})
	}
	sort.Slice(rep.Items, func(i, j int) bool {
		a, b := rep.Items[i], rep.Items[j]
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.UETR != b.UETR {
			return a.UETR < b.UETR
		}
		return strings.Join(a.LedgerTxnIDs, ",") < strings.Join(b.LedgerTxnIDs, ",")
	})
	for _, it := range rep.Items {
		rep.Counts[it.Type]++
		if IsBreak(it.Type) {
			rep.Breaks++
		}
	}
	return rep
}

func classify(g *group) Item {
	it := Item{UETR: g.uetr, RailEntries: len(g.rail)}
	ccys := map[string]bool{}
	var railIn, railOut int64
	for _, e := range g.rail {
		it.RailNetMinor += e.Minor
		ccys[e.Currency] = true
		if e.Minor > 0 {
			railIn += e.Minor
		} else {
			railOut -= e.Minor
		}
	}
	for _, l := range g.ledger {
		it.LedgerNetMinor += l.Minor
		ccys[l.Currency] = true
		it.LedgerTxnIDs = append(it.LedgerTxnIDs, l.TxnID)
	}
	sort.Strings(it.LedgerTxnIDs)
	for _, r := range g.returns {
		it.ReturnIDs = append(it.ReturnIDs, r.ID)
	}
	sort.Strings(it.ReturnIDs)
	if p := g.pay; p != nil {
		it.PaymentID, it.PaymentKind, it.PaymentState = p.ID, p.Kind, p.State
		amt := p.Amount
		it.PaymentAmountMinor = &amt
		ccys[p.Currency] = true
	}
	for c := range ccys {
		if it.Currency == "" || c < it.Currency {
			it.Currency = c
		}
	}

	switch p := g.pay; {
	case p == nil:
		it.Type = BreakMissingPayment
	case len(g.rail) == 0:
		it.Type = BreakMissingOnRail
	case len(ccys) > 1:
		it.Type = BreakAmountMismatch
	case len(g.ledger) == 0:
		if p.Kind == "inbound" && p.State == "rejected" && railIn <= p.Amount && railOut <= p.Amount &&
			(railIn == p.Amount || railOut == p.Amount) {
			// Decision 33 of payments: a returned inbound payment is not
			// posted; the rail shows the credit and the return, on the
			// same day or (one leg each) on two.
			it.Type = TypeReturnedPair
		} else {
			it.Type = BreakMissingPosting
		}
	case it.RailNetMinor != it.LedgerNetMinor:
		it.Type = BreakAmountMismatch
	// The leg in the payment's direction must carry its amount; a day with
	// only the return leg (returned on a later day) has none to check.
	case (p.Kind == "outbound" && railOut != 0 && railOut != p.Amount) || (p.Kind == "inbound" && railIn != 0 && railIn != p.Amount):
		it.Type = BreakAmountMismatch
	case it.RailNetMinor == 0:
		it.Type = TypeReturnedPair
	default:
		it.Type = TypeMatched
	}
	return it
}
