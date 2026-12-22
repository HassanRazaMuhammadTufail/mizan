package prove

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

const (
	tD  = "2026-11-22"
	tD1 = "2026-11-23"
)

// Each way a payment can go wrong over a day close fails checkFlight.
func TestCheckFlight(t *testing.T) {
	settled := flightWant{name: "p", d: tD, resolved: tD1, settled: true, fund: 1000, amount: 100}
	voided := settled
	voided.settled = false
	sameDay := settled
	sameDay.resolved = tD
	okSettled := func() flightObs {
		return flightObs{holdDates: []string{tD}, settleDates: []string{tD1}, postedD: 1000, heldD: 100, posted: 900, railState: rail.StateSettled}
	}
	okVoided := func() flightObs {
		return flightObs{holdDates: []string{tD}, voidDates: []string{tD1}, postedD: 1000, heldD: 100, posted: 1000, railState: rail.StateRejected}
	}
	for name, c := range map[string]struct {
		want flightWant
		obs  func() flightObs
		mod  func(o *flightObs)
		fail bool
	}{
		"settled after the close": {settled, okSettled, func(*flightObs) {}, false},
		"voided after the close":  {voided, okVoided, func(*flightObs) {}, false},
		"settled the same day": {sameDay, okSettled, func(o *flightObs) {
			o.settleDates, o.postedD, o.heldD = []string{tD}, 900, 0
		}, false},
		"settled into the closed day": {settled, okSettled, func(o *flightObs) { o.settleDates = []string{tD} }, true},
		"settled twice":               {settled, okSettled, func(o *flightObs) { o.settleDates = []string{tD1, tD1} }, true},
		"released at the close": {settled, okSettled, func(o *flightObs) {
			o.voidDates, o.settleDates, o.heldD, o.posted = []string{tD}, nil, 0, 1000
		}, true},
		"held twice":                {settled, okSettled, func(o *flightObs) { o.holdDates = []string{tD, tD1} }, true},
		"hold still open":           {settled, okSettled, func(o *flightObs) { o.held = 100 }, true},
		"voided twice":              {voided, okVoided, func(o *flightObs) { o.voidDates = []string{tD1, tD1} }, true},
		"voided, settled at rail":   {voided, okVoided, func(o *flightObs) { o.railState = rail.StateSettled }, true},
		"money moved before it did": {settled, okSettled, func(o *flightObs) { o.postedD = 900 }, true},
	} {
		o := c.obs()
		c.mod(&o)
		s := &sc{}
		checkFlight(s, c.want, o)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", name, s.failed(), c.fail, s.checks)
		}
	}
}

func TestCheckDayBooks(t *testing.T) {
	ok := dayBooks{totals: "x", postedDebit: 5, postedCredit: 5, heldDebit: 2, heldCredit: 2, transactions: 3, entries: 6, sealedTxns: 3, sealedEntry: 6, digest: "aa"}
	for name, c := range map[string]struct {
		mod  func(b *dayBooks)
		fail bool
	}{
		"unchanged":             {func(*dayBooks) {}, false},
		"posting after seal":    {func(b *dayBooks) { b.transactions, b.entries = 4, 8 }, true},
		"unbalanced":            {func(b *dayBooks) { b.postedDebit = 6 }, true},
		"held side unbalanced":  {func(b *dayBooks) { b.heldCredit = 1 }, true},
		"same counts, new sums": {func(b *dayBooks) { b.totals = "y" }, true},
	} {
		b := ok
		c.mod(&b)
		s := &sc{}
		checkDayBooks(s, tD, b, ok)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

func TestCheckRace(t *testing.T) {
	for name, c := range map[string]struct {
		o    raceObs
		fail bool
	}{
		"split":          {raceObs{transfers: 5, postings: map[string]int{tD: 2, tD1: 3}}, false},
		"posted on both": {raceObs{transfers: 5, notOnce: 1, postings: map[string]int{tD: 3, tD1: 3}}, true},
		"a third day":    {raceObs{transfers: 5, postings: map[string]int{tD: 2, tD1: 2, "2026-11-24": 1}}, true},
		"one failed":     {raceObs{transfers: 5, failed: 1, postings: map[string]int{tD: 2, tD1: 2}}, true},
		"no race":        {raceObs{transfers: 5, postings: map[string]int{tD: 5}}, true},
	} {
		s := &sc{}
		checkRace(s, c.o, tD, tD1)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

func TestCheckReconDay(t *testing.T) {
	want := map[string]string{"u1": recon.TypeMatched, "u2": recon.BreakMissingPosting}
	names := map[string]string{"u1": "one", "u2": "two"}
	item := func(u, typ string) recon.Item { return recon.Item{UETR: u, Type: typ} }
	for name, c := range map[string]struct {
		items []recon.Item
		fail  bool
	}{
		"as expected":     {[]recon.Item{item("u1", recon.TypeMatched), item("u2", recon.BreakMissingPosting)}, false},
		"a break missing": {[]recon.Item{item("u1", recon.TypeMatched)}, true},
		"another type":    {[]recon.Item{item("u1", recon.TypeMatched), item("u2", recon.TypeMatched)}, true},
		"one too many": {[]recon.Item{item("u1", recon.TypeMatched), item("u2", recon.BreakMissingPosting),
			item("u3", recon.BreakMissingOnRail)}, true},
	} {
		s := &sc{}
		checkReconDay(s, recon.Report{BusinessDate: tD, Items: c.items}, want, names)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

func TestCheckSkewSuspense(t *testing.T) {
	brk := map[string]string{"b1": "u1", "b2": "u1"}
	pair := func() []recon.SuspenseItem {
		return []recon.SuspenseItem{{ID: "i1", BreakID: "b1", AmountMinor: -100, Status: recon.SuspenseProposed},
			{ID: "i2", BreakID: "b2", AmountMinor: 100, Status: recon.SuspenseProposed}}
	}
	for name, c := range map[string]struct {
		mod  func(p []recon.SuspenseItem) []recon.SuspenseItem
		fail bool
	}{
		"cancel":        {func(p []recon.SuspenseItem) []recon.SuspenseItem { return p }, false},
		"one side only": {func(p []recon.SuspenseItem) []recon.SuspenseItem { return p[:1] }, true},
		"do not cancel": {func(p []recon.SuspenseItem) []recon.SuspenseItem { p[1].AmountMinor = 90; return p }, true},
		"posted":        {func(p []recon.SuspenseItem) []recon.SuspenseItem { p[0].Status = recon.SuspensePosted; return p }, true},
	} {
		s := &sc{}
		checkSkewSuspense(s, c.mod(pair()), brk, []string{"u1"})
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

func TestCheckSealsVerify(t *testing.T) {
	for name, c := range map[string]struct {
		r    seal.Report
		fail bool
	}{
		"all valid": {seal.Report{Seals: 2, Valid: 2}, false},
		"no seals":  {seal.Report{}, true},
		"unsigned":  {seal.Report{Seals: 2, Valid: 1, Unsigned: []string{tD}}, true},
		"invalid":   {seal.Report{Seals: 2, Valid: 1, Invalid: []seal.Problem{{BusinessDate: tD}}}, true},
	} {
		s := &sc{}
		checkSealsVerify(s, c.r, nil)
		if s.failed() != c.fail {
			t.Errorf("%s: failed=%v, want %v", name, s.failed(), c.fail)
		}
	}
}

// The gate holds status reports only, lets later ones by while the first
// still wait, and lets those go on release.
func TestCallbackGate(t *testing.T) {
	g := &callbackGate{}
	send := func(msg string) chan struct{} {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", nil)
		r.Header.Set(service.MessageHeader, msg)
		done := make(chan struct{})
		go func() { defer close(done); g.wait(r) }()
		return done
	}
	through := func(what string, c chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s was held", what)
		}
	}
	through("a report before the gate shut", send("pacs.002"))
	letBy, release := g.close()
	held := send("pacs.002")
	for g.waiting.Load() != 1 {
		time.Sleep(time.Millisecond)
	}
	through("an inbound payment", send("pacs.008"))
	letBy()
	through("a report after letBy", send("pacs.002"))
	select {
	case <-held:
		t.Fatal("letBy released the waiting report")
	default:
	}
	release()
	through("the waiting report", held)
	release() // harmless twice
}

// The two scenarios' dates never overlap and are always past.
func TestMidnightDay(t *testing.T) {
	for _, now := range []string{"2026-12-22T10:00:00Z", "2026-03-01T00:30:00+04:00", "2026-02-28T21:00:00Z", "2028-03-31T12:00:00Z"} {
		n, err := time.Parse(time.RFC3339, now)
		if err != nil {
			t.Fatal(err)
		}
		d, err := midnightDay(n)
		if err != nil {
			t.Fatal(err)
		}
		last, err := lastOfPreviousMonth(n)
		if err != nil {
			t.Fatal(err)
		}
		// D+3 is open when p8-4 starts on last-2, in the same month.
		if d3 := d.AddDate(0, 0, 3); !d3.Before(last.AddDate(0, 0, -2)) || d.Month() != last.Month() || !last.Before(n) {
			t.Errorf("%s: D %s, last %s", now, d.Format(time.DateOnly), last.Format(time.DateOnly))
		}
	}
}

func TestOpenBaoImageIsCompose(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "image: "+OpenBaoImage+"\n") {
		t.Fatalf("compose.yaml does not run %s", OpenBaoImage)
	}
}
