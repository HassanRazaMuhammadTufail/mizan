package recon_test

import (
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

func TestAgeBucket(t *testing.T) {
	for days, want := range map[int]string{0: "0-1", 1: "0-1", 2: "2-7", 7: "2-7", 8: "8-30", 30: "8-30", 31: "31-90", 90: "31-90", 91: "90+", 400: "90+"} {
		if got := recon.AgeBucket(days); got != want {
			t.Errorf("%d days: %s, want %s", days, got, want)
		}
	}
}

func TestAge(t *testing.T) {
	asOf := time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC)
	items := []recon.SuspenseItem{
		{ID: "a", Status: recon.SuspensePosted, BusinessDate: asOf.AddDate(0, 0, -1), Currency: "AED", AmountMinor: 100},
		{ID: "b", Status: recon.SuspensePosted, BusinessDate: asOf.AddDate(0, 0, -10), Currency: "AED", AmountMinor: -40},
		{ID: "c", Status: recon.SuspenseProposed, BusinessDate: asOf.AddDate(0, 0, -10), Currency: "AED", AmountMinor: 60},
		{ID: "d", Status: recon.SuspenseCleared, BusinessDate: asOf.AddDate(0, 0, -100), Currency: "AED", AmountMinor: 5},
		{ID: "e", Status: recon.SuspenseApproved, BusinessDate: asOf.AddDate(0, 0, -95), Currency: "USD", AmountMinor: 7},
	}
	r := recon.Age(items, asOf, 7)
	if r.AsOf != "2026-05-01" || len(r.Items) != 4 || r.Overdue != 3 {
		t.Fatalf("%+v", r)
	}
	if b := r.Buckets["AED"]["8-30"]; b.Items != 2 || b.NetMinor != 20 || b.GrossMinor != 100 {
		t.Fatalf("8-30 %+v", b)
	}
	if b := r.Buckets["AED"]["0-1"]; b.Items != 1 || b.NetMinor != 100 {
		t.Fatalf("0-1 %+v", b)
	}
	if b := r.Buckets["USD"]["90+"]; b.Items != 1 {
		t.Fatalf("USD %+v", r.Buckets)
	}
	if r.Items[0].Overdue || !r.Items[1].Overdue || r.Items[1].AgeDays != 10 {
		t.Fatalf("items %+v", r.Items)
	}
}

func TestSuspenseKeys(t *testing.T) {
	it := recon.SuspenseItem{BreakID: "b0b0b0b0-0000-4000-8000-000000000000", Seq: 2,
		BusinessDate: time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)}
	if it.PostKey() != "recon-suspense:2026-04-10:b0b0b0b0-0000-4000-8000-000000000000:2" ||
		it.ClearKey() != "recon-suspense-clear:2026-04-10:b0b0b0b0-0000-4000-8000-000000000000:2" {
		t.Fatal(it.PostKey(), it.ClearKey())
	}
	if len(it.PostKey()) > 200 || len(it.ClearKey()) > 200 {
		t.Fatal("ledger keys are at most 200 characters")
	}
}

// Suspense postings on the settlement account are not rail movements: they
// make no item and are reported apart.
func TestMatchLeavesSuspensePostingsOut(t *testing.T) {
	rep := recon.Match(recon.Input{Date: day, Ledger: []recon.LedgerPosting{
		{TxnID: p1, Code: recon.SuspenseCode, ExternalRef: "b0b0b0b0-0000-4000-8000-000000000000", Currency: "AED", Minor: 4500},
		{TxnID: p2, Code: recon.SuspenseCode, ExternalRef: "b0b0b0b0-0000-4000-8000-000000000000", Currency: "AED", Minor: -1200},
	}})
	if rep.Breaks != 0 || len(rep.Items) != 0 || rep.Ledger["AED"].Entries != 0 || rep.Suspense["AED"].NetMinor != 3300 ||
		rep.Suspense["AED"].Entries != 2 {
		t.Fatalf("%+v", rep)
	}
	if empty := recon.Match(recon.Input{Date: day}); empty.Suspense != nil {
		t.Fatal("suspense totals on a day without any")
	}
}
