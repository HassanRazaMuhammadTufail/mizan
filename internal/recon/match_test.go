package recon_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

var day = time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC)

const (
	u1 = "11111111-1111-4111-8111-111111111111"
	u2 = "22222222-2222-4222-8222-222222222222"
	u3 = "33333333-3333-4333-8333-333333333333"
	p1 = "a1111111-1111-4111-8111-111111111111"
	p2 = "a2222222-2222-4222-8222-222222222222"
	p3 = "a3333333-3333-4333-8333-333333333333"
	r3 = "b3333333-3333-4333-8333-333333333333"
)

func re(u, c string, m int64) recon.RailEntry { return recon.RailEntry{UETR: u, Currency: c, Minor: m} }

func lp(txn, code, ref, c string, m int64) recon.LedgerPosting {
	return recon.LedgerPosting{TxnID: txn, Code: code, ExternalRef: ref, Currency: c, Minor: m}
}

func only(t *testing.T, in recon.Input) recon.Item {
	t.Helper()
	rep := recon.Match(in)
	if len(rep.Items) != 1 {
		t.Fatalf("items %+v", rep.Items)
	}
	return rep.Items[0]
}

func TestMatchClassifies(t *testing.T) {
	in := recon.Payment{ID: p1, Kind: "inbound", State: "settled", UETR: u1, Currency: "AED", Amount: 500}
	out := recon.Payment{ID: p2, Kind: "outbound", State: "settled", UETR: u2, Currency: "AED", Amount: 300}
	cases := []struct {
		name string
		in   recon.Input
		want string
	}{
		{"inbound matched", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500)}, Ledger: []recon.LedgerPosting{lp("t1", "payment_in", p1, "AED", 500)},
			Payments: []recon.Payment{in}}, recon.TypeMatched},
		{"outbound matched", recon.Input{Rail: []recon.RailEntry{re(u2, "AED", -300)}, Ledger: []recon.LedgerPosting{lp("t2", "payment_out", p2, "AED", -300)},
			Payments: []recon.Payment{out}}, recon.TypeMatched},
		{"rail and ledger differ", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500)}, Ledger: []recon.LedgerPosting{lp("t1", "payment_in", p1, "AED", 50)},
			Payments: []recon.Payment{in}}, recon.BreakAmountMismatch},
		{"payment amount differs", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 400)}, Ledger: []recon.LedgerPosting{lp("t1", "payment_in", p1, "AED", 400)},
			Payments: []recon.Payment{in}}, recon.BreakAmountMismatch},
		{"other currency", recon.Input{Rail: []recon.RailEntry{re(u1, "USD", 500)}, Ledger: []recon.LedgerPosting{lp("t1", "payment_in", p1, "AED", 500)},
			Payments: []recon.Payment{in}}, recon.BreakAmountMismatch},
		{"missing payment", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500)}}, recon.BreakMissingPayment},
		{"missing on rail", recon.Input{Ledger: []recon.LedgerPosting{lp("t1", "payment_in", p1, "AED", 500)}, Payments: []recon.Payment{in}}, recon.BreakMissingOnRail},
		{"missing posting", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500)}, Payments: []recon.Payment{in}}, recon.BreakMissingPosting},
		{"ledger without payment", recon.Input{Ledger: []recon.LedgerPosting{lp("t9", "payment_in", "not-a-payment", "AED", 7)}}, recon.BreakLedgerWithoutPayment},
		{"internal transfer id is not a rail payment", recon.Input{Ledger: []recon.LedgerPosting{lp("t9", "transfer", p3, "AED", 7)},
			Payments: []recon.Payment{{ID: p3, Kind: "internal", State: "settled", Currency: "AED", Amount: 7}}}, recon.BreakLedgerWithoutPayment},
		{"returned inbound pair", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500), re(u1, "AED", -500)},
			Payments: []recon.Payment{{ID: p1, Kind: "inbound", State: "rejected", UETR: u1, Currency: "AED", Amount: 500}}}, recon.TypeReturnedPair},
		{"returned pair on a credited payment is not a pair", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", 500), re(u1, "AED", -500)},
			Payments: []recon.Payment{in}}, recon.BreakMissingPosting},
		{"inbound returned the next day: the return leg alone", recon.Input{Rail: []recon.RailEntry{re(u1, "AED", -500)},
			Payments: []recon.Payment{{ID: p1, Kind: "inbound", State: "rejected", UETR: u1, Currency: "AED", Amount: 500}}}, recon.TypeReturnedPair},
		{"outbound returned the next day: the return leg alone", recon.Input{Rail: []recon.RailEntry{re(u3, "AED", 300)},
			Ledger: []recon.LedgerPosting{lp("t4", "payment_return", r3, "AED", 300)},
			Payments: []recon.Payment{{ID: p3, Kind: "outbound", State: "returned", UETR: u3, Currency: "AED", Amount: 300},
				{ID: r3, Kind: "return", State: "settled", Currency: "AED", Amount: 300, OriginalID: p3}}}, recon.TypeMatched},
		{"partial return leg differs from the ledger", recon.Input{Rail: []recon.RailEntry{re(u3, "AED", 300)},
			Ledger: []recon.LedgerPosting{lp("t4", "payment_return", r3, "AED", 200)},
			Payments: []recon.Payment{{ID: p3, Kind: "outbound", State: "returned", UETR: u3, Currency: "AED", Amount: 300},
				{ID: r3, Kind: "return", State: "settled", Currency: "AED", Amount: 200, OriginalID: p3}}}, recon.BreakAmountMismatch},
		{"returned outbound pair", recon.Input{Rail: []recon.RailEntry{re(u3, "AED", -300), re(u3, "AED", 300)},
			Ledger: []recon.LedgerPosting{lp("t3", "payment_out", p3, "AED", -300), lp("t4", "payment_return", r3, "AED", 300)},
			Payments: []recon.Payment{{ID: p3, Kind: "outbound", State: "returned", UETR: u3, Currency: "AED", Amount: 300},
				{ID: r3, Kind: "return", State: "settled", Currency: "AED", Amount: 300, OriginalID: p3}}}, recon.TypeReturnedPair},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.in.Date = day
			if got := only(t, c.in); got.Type != c.want {
				t.Fatalf("got %s (%+v), want %s", got.Type, got, c.want)
			}
		})
	}
}

func TestMatchIsDeterministic(t *testing.T) {
	in := recon.Input{Date: day, SettlementAccountID: "s",
		Rail: []recon.RailEntry{re(u2, "AED", -300), re(u1, "AED", 500), re(u3, "AED", 9)},
		Ledger: []recon.LedgerPosting{lp("t2", "payment_out", p2, "AED", -300), lp("tx", "payment_in", "x", "AED", 1),
			lp("t1", "payment_in", p1, "AED", 500)},
		Payments: []recon.Payment{{ID: p2, Kind: "outbound", State: "settled", UETR: u2, Currency: "AED", Amount: 300},
			{ID: p1, Kind: "inbound", State: "settled", UETR: u1, Currency: "AED", Amount: 500}}}
	a, sa, err := recon.Match(in).JSON()
	if err != nil {
		t.Fatal(err)
	}
	// Same facts, other order.
	in.Rail[0], in.Rail[2] = in.Rail[2], in.Rail[0]
	in.Ledger[0], in.Ledger[2] = in.Ledger[2], in.Ledger[0]
	in.Payments[0], in.Payments[1] = in.Payments[1], in.Payments[0]
	b, sb, _ := recon.Match(in).JSON()
	if !bytes.Equal(a, b) || sa != sb {
		t.Fatalf("not deterministic:\n%s\n%s", a, b)
	}
	rep := recon.Match(in)
	if rep.Breaks != 2 || rep.Counts[recon.TypeMatched] != 2 || rep.Rail["AED"].NetMinor != 209 || rep.Ledger["AED"].NetMinor != 201 {
		t.Fatalf("%+v", rep)
	}
	if s := rep.Summary(); s != "reconciled 2026-03-14: 2 matched, 0 returned pairs, 2 breaks (ledger_without_payment 1, missing_payment 1)" {
		t.Fatalf("summary %q", s)
	}
}

func TestRailEntriesSigns(t *testing.T) {
	got := recon.RailEntries([]iso20022.Statement{{Entries: []iso20022.Entry{
		{Amount: iso20022.Amount{Minor: 5, Currency: "AED"}, Indicator: iso20022.Credit, UETR: "ABC"},
		{Amount: iso20022.Amount{Minor: 3, Currency: "AED"}, Indicator: iso20022.Debit, UETR: "abd"}}}})
	if len(got) != 2 || got[0].Minor != 5 || got[0].UETR != "abc" || got[1].Minor != -3 {
		t.Fatalf("%+v", got)
	}
}

type fakeLedger struct {
	closed bool
	err    error
}

func (f fakeLedger) DayClosed(context.Context, time.Time) (bool, error) { return f.closed, f.err }
func (f fakeLedger) SettlementPostings(context.Context, time.Time) ([]recon.LedgerPosting, error) {
	return nil, nil
}

type badRail struct{}

func (badRail) Statements(context.Context, time.Time) ([]iso20022.Statement, error) {
	return nil, recon.ErrStatement
}

func TestReconcileOutcomes(t *testing.T) {
	ctx := context.Background()
	r := &recon.Reconciler{Ledger: fakeLedger{}}
	if _, err := r.Reconcile(ctx, day); err == nil || err.Error()[:8] != "not yet:" {
		t.Fatalf("open day: %v", err)
	}
	r = &recon.Reconciler{Ledger: fakeLedger{err: recon.ErrDayNotFound}}
	if _, err := r.Reconcile(ctx, day); !errors.Is(err, recon.ErrDayNotFound) {
		t.Fatalf("unknown day: %v", err)
	}
	r = &recon.Reconciler{Ledger: fakeLedger{closed: true}, Rail: badRail{}}
	if _, err := r.Reconcile(ctx, day); !errors.Is(err, recon.ErrStatement) {
		t.Fatalf("bad statement: %v", err)
	}
}
