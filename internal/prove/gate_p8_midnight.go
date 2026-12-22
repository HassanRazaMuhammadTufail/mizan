package prove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

// The second phase 8 gate scenario (ADR-008: "payments in flight across
// midnight"): outbound payments accepted and held on business day D, D
// closed by end of day while the rail has not answered, and the rail's
// answer after the close.
//
// Everything runs as shipped: the payments saga, the rail simulator, end of
// day's standard plan with its PostgreSQL run log, the ledger's
// CloseBusinessDay as "eod", seals signed by OpenBao, and the reconciler
// with its suspense step, reading the ledger, payments and the rail's
// camt.053 with the "recon" certificate (built as cmd/eod's newReconciler
// builds it). The harness decides only when things happen: when the rail's
// pacs.002 reaches payments (callbackGate) and when the rail's own business
// date moves on (Rail.SetBusinessDate).
//
// The payments:
//
//	before     settled before the close, for comparison
//	late-acsc  the rail settles it on D; its ACSC arrives after the close
//	late-rjct  the rail rejects it on D; its RJCT arrives after the close
//	unknown    the rail settles it on D and never answers; recovery finds
//	           out after the close
//	dropped    the rail takes it and does nothing; recovery resubmits it
//	           after the close and the rail settles it on D+1
//	rail-first the rail has moved to D+1 and settles it there while the
//	           ledger's D is still open

// midnightDay is the scenario's D: eight days before the end of the previous
// month. Like p8-4, the scenario needs days that are already past; it closes
// D, D+1 and D+2, all before the three days p8-4 uses.
func midnightDay(now time.Time) (time.Time, error) {
	last, err := lastOfPreviousMonth(now)
	return last.AddDate(0, 0, -8), err
}

// callbackGate holds the rail's status reports on their way to payments, as
// a slow network would: while it is shut, a pacs.002 that arrives waits.
// Opening it for new messages (letBy) leaves the waiting ones waiting;
// release lets those through.
type callbackGate struct {
	mu      sync.Mutex
	shut    chan struct{} // nil: open
	waiting atomic.Int64
}

func (g *callbackGate) close() (letBy, release func()) {
	ch := make(chan struct{})
	set := func(c chan struct{}) { g.mu.Lock(); g.shut = c; g.mu.Unlock() }
	set(ch)
	var once sync.Once
	return func() { set(nil) }, func() { set(nil); once.Do(func() { close(ch) }) }
}

func (g *callbackGate) wait(r *http.Request) {
	if r.Header.Get(service.MessageHeader) != "pacs.002" {
		return
	}
	g.mu.Lock()
	ch := g.shut
	g.mu.Unlock()
	if ch == nil {
		return
	}
	g.waiting.Add(1)
	defer g.waiting.Add(-1)
	select {
	case <-ch:
	case <-r.Context().Done():
	}
}

// ---------------------------------------------------------------------------
// One payment, as the ledger dates it
// ---------------------------------------------------------------------------

// flightObs is one outbound payment seen from the ledger's entries (as the
// auditor) and the rail's record.
type flightObs struct {
	holdDates, settleDates, voidDates []string
	// The debtor's posted balance and held amount at the end of D, computed
	// from the entries and resolutions dated up to D, and as they are now.
	postedD, heldD, posted, held int64
	railState                    rail.State
}

// flightWant is what the payment must have done.
type flightWant struct {
	name         string
	d, resolved  string // business dates of the hold and of its one resolution
	settled      bool   // settled, else voided
	fund, amount int64
}

func (sv *Services) observeFlight(ctx context.Context, acct, uetr string, d time.Time) (flightObs, error) {
	var o flightObs
	db := sv.LedgerAuditor
	for _, q := range []struct {
		into *[]string
		sql  string
	}{
		{&o.holdDates, `SELECT t.effective_date::text FROM ledger.transactions t WHERE t.kind = 'pending'
			AND EXISTS (SELECT 1 FROM ledger.entries e WHERE e.transaction_id = t.id AND e.account_id = $1::uuid) ORDER BY 1`},
		{&o.settleDates, `SELECT t.effective_date::text FROM ledger.transactions t WHERE t.kind = 'post_pending'
			AND EXISTS (SELECT 1 FROM ledger.entries e WHERE e.transaction_id = t.id AND e.account_id = $1::uuid) ORDER BY 1`},
		{&o.voidDates, `SELECT t.effective_date::text FROM ledger.transactions t WHERE t.kind = 'void_pending'
			AND EXISTS (SELECT 1 FROM ledger.entries e WHERE e.transaction_id = t.pending_id AND e.account_id = $1::uuid) ORDER BY 1`},
	} {
		if err := db.QueryRow(ctx, `SELECT coalesce(array_agg(x.d), '{}') FROM (`+q.sql+`) x(d)`, acct).Scan(q.into); err != nil {
			return o, err
		}
	}
	const asOf = `SELECT
		coalesce(sum(CASE WHEN t.kind NOT IN ('posted', 'post_pending') THEN 0 WHEN e.side = 'credit' THEN e.amount ELSE -e.amount END), 0)::bigint,
		coalesce(sum(CASE WHEN t.kind = 'pending' AND e.side = 'debit' AND NOT EXISTS (SELECT 1 FROM ledger.transactions r
		  WHERE r.pending_id = t.id AND r.effective_date <= $2) THEN e.amount ELSE 0 END), 0)::bigint
		FROM ledger.entries e JOIN ledger.transactions t ON t.id = e.transaction_id
		WHERE e.account_id = $1::uuid AND e.effective_date <= $2`
	if err := db.QueryRow(ctx, asOf, acct, d).Scan(&o.postedD, &o.heldD); err != nil {
		return o, err
	}
	var err error
	if o.posted, o.held, err = sv.balances(ctx, acct); err != nil {
		return o, err
	}
	_, o.railState = sv.railRecords(uetr)
	return o, nil
}

// checkFlight: held once on D, resolved once on the day it must be, the
// debtor's balances right at the end of D and now, and the ledger's outcome
// the rail's.
func checkFlight(s *sc, w flightWant, o flightObs) {
	n := w.name + ": "
	one := func(got []string, day string) bool { return len(got) == 1 && got[0] == day }
	s.check(n+"one hold, dated "+w.d, "I3", one(o.holdDates, w.d), "holds dated %v", o.holdDates)
	posted, heldD, postedD := w.fund, w.amount, w.fund
	if w.settled {
		posted -= w.amount
		s.check(n+"settled exactly once, dated "+w.resolved+", never voided", "I5", one(o.settleDates, w.resolved) && len(o.voidDates) == 0,
			"settlements dated %v, voids dated %v", o.settleDates, o.voidDates)
	} else {
		s.check(n+"voided exactly once, dated "+w.resolved+", never settled", "I5", one(o.voidDates, w.resolved) && len(o.settleDates) == 0,
			"voids dated %v, settlements dated %v", o.voidDates, o.settleDates)
	}
	if w.resolved == w.d {
		heldD, postedD = 0, posted
	}
	s.check(n+"the debtor's balances at the end of "+w.d, "I2", o.postedD == postedD && o.heldD == heldD,
		"posted %d held %d, want %d and %d", o.postedD, o.heldD, postedD, heldD)
	s.check(n+"the debtor's balances now", "I2", o.posted == posted && o.held == 0, "posted %d held %d, want %d and 0", o.posted, o.held, posted)
	s.check(n+"the ledger moved the money exactly if the rail did", "", (o.railState == rail.StateSettled) == (len(o.settleDates) == 1),
		"rail %s, %d settlements", o.railState, len(o.settleDates))
}

// ---------------------------------------------------------------------------
// A closed day
// ---------------------------------------------------------------------------

// dayBooks is everything the ledger has dated one day: its trial balance,
// and the counts its seal was taken over.
type dayBooks struct {
	// totals are the day's posted and held debits and credits per account.
	totals                                         string
	postedDebit, postedCredit                      int64
	heldDebit, heldCredit                          int64
	transactions, entries, sealedTxns, sealedEntry int
	digest                                         string
}

func (sv *Services) dayBooks(ctx context.Context, d time.Time) (dayBooks, error) {
	var b dayBooks
	err := sv.LedgerAuditor.QueryRow(ctx, `
		WITH x AS (
		  SELECT e.account_id, t.kind = 'pending' AS held, e.side, sum(e.amount) AS amount
		  FROM ledger.entries e JOIN ledger.transactions t ON t.id = e.transaction_id
		  WHERE e.effective_date = $1 GROUP BY 1, 2, 3)
		SELECT coalesce((SELECT string_agg(format('%s/%s/%s=%s', account_id, held, side, amount), ' ' ORDER BY account_id, held, side) FROM x), ''),
		  coalesce((SELECT sum(amount) FROM x WHERE NOT held AND side = 'debit'), 0)::bigint,
		  coalesce((SELECT sum(amount) FROM x WHERE NOT held AND side = 'credit'), 0)::bigint,
		  coalesce((SELECT sum(amount) FROM x WHERE held AND side = 'debit'), 0)::bigint,
		  coalesce((SELECT sum(amount) FROM x WHERE held AND side = 'credit'), 0)::bigint,
		  (SELECT count(*) FROM ledger.transactions WHERE effective_date = $1),
		  (SELECT count(*) FROM ledger.entries WHERE effective_date = $1),
		  s.transactions, s.entries, encode(s.digest, 'hex')
		FROM ledger.day_seals s WHERE s.business_date = $1`, d).
		Scan(&b.totals, &b.postedDebit, &b.postedCredit, &b.heldDebit, &b.heldCredit, &b.transactions, &b.entries,
			&b.sealedTxns, &b.sealedEntry, &b.digest)
	return b, err
}

// checkDayBooks: the day's trial balance balances, its seal covers every row
// it has, and nothing changed since before (the zero value: not compared).
func checkDayBooks(s *sc, day string, b, before dayBooks) {
	s.check(day+": its trial balance balances, posted and held", "I1",
		b.postedDebit == b.postedCredit && b.heldDebit == b.heldCredit && b.transactions > 0,
		"posted debits %d credits %d; held debits %d credits %d; %d transactions", b.postedDebit, b.postedCredit, b.heldDebit, b.heldCredit, b.transactions)
	s.check(day+": its seal covers every transaction and entry dated that day", "",
		b.sealedTxns == b.transactions && b.sealedEntry == b.entries, "sealed %d/%d, dated %d/%d", b.sealedTxns, b.sealedEntry, b.transactions, b.entries)
	if before != (dayBooks{}) {
		s.check(day+": nothing was added to or changed in the closed day", "", b == before, "%d transactions at the close, %d now", before.transactions, b.transactions)
	}
}

// ---------------------------------------------------------------------------
// Internal transfers racing the close
// ---------------------------------------------------------------------------

// racingCloser closes the day while transfers run: it waits for the first
// ones, lets the rest go, and closes at once.
type racingCloser struct {
	eod.DayCloser
	first, closing, closed chan struct{}
	once                   sync.Once
	from, to               time.Time
}

func (c *racingCloser) CloseDay(ctx context.Context, d time.Time) error {
	var err error
	ran := false
	c.once.Do(func() {
		ran = true
		select {
		case <-c.first:
		case <-ctx.Done():
			err = ctx.Err()
			return
		}
		close(c.closing)
		c.from = time.Now()
		err = c.DayCloser.CloseDay(ctx, d)
		c.to = time.Now()
		close(c.closed)
	})
	if ran {
		return err
	}
	return c.DayCloser.CloseDay(ctx, d)
}

// raceObs is where the racing transfers' postings landed.
type raceObs struct {
	transfers, failed int
	during            int            // calls that overlapped the close
	postings          map[string]int // by business date
	notOnce           int            // settled transfers without exactly one posting
	firstErr          string
}

func checkRace(s *sc, o raceObs, d, d1 string) {
	s.check("internal transfers racing the close: every one settled", "", o.transfers > 0 && o.failed == 0,
		"%d transfers (%d in progress during the close), %d failed: %s", o.transfers, o.during, o.failed, o.firstErr)
	s.check("internal transfers racing the close: each posted once, on "+d+" or "+d1, "I3",
		o.notOnce == 0 && len(o.postings) == 2 && o.postings[d] > 0 && o.postings[d1] > 0 && o.postings[d]+o.postings[d1] == o.transfers,
		"%d not posted exactly once; postings by day %v", o.notOnce, o.postings)
}

type racer struct {
	cid      uuid.UUID
	from, to string
}

// raceTransfers runs each racer's transfers around the close of c: one
// before it, two whenever they come, one after.
func (sv *Services) raceTransfers(ctx context.Context, rs []racer, c *racingCloser) func() ([]string, raceObs) {
	var mu sync.Mutex
	var ids []string
	var o raceObs
	type span struct{ from, to time.Time }
	var spans []span
	var wg sync.WaitGroup
	var first sync.WaitGroup
	first.Add(len(rs))
	go func() { first.Wait(); close(c.first) }()
	for i, r := range rs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 4 {
				switch n {
				case 1:
					select {
					case <-c.closing:
					case <-ctx.Done():
						return
					}
				case 3:
					select {
					case <-c.closed:
					case <-ctx.Done():
						return
					}
				}
				from := time.Now()
				resp, _, err := call(ctx, func() (*paymentsv1.CreateInternalTransferResponse, error) {
					return sv.pay["api"].CreateInternalTransfer(sv.asCustomerAPI(ctx, r.cid),
						transferReq(fmt.Sprintf("%s-midnight-%d-%d", sv.prefix, i, n), r.cid, r.from, r.to, 1_00))
				})
				if n == 0 {
					first.Done()
				}
				mu.Lock()
				o.transfers++
				spans = append(spans, span{from, time.Now()})
				if err != nil || resp.GetPayment().GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
					o.failed++
					if o.firstErr == "" {
						o.firstErr = fmt.Sprintf("%s %v", resp.GetPayment().GetState(), err)
					}
				} else {
					ids = append(ids, resp.GetPayment().GetId())
				}
				mu.Unlock()
			}
		}()
	}
	return func() ([]string, raceObs) {
		wg.Wait()
		for _, x := range spans {
			if x.from.Before(c.to) && x.to.After(c.from) {
				o.during++
			}
		}
		return ids, o
	}
}

func (sv *Services) observeRace(ctx context.Context, ids []string, o raceObs) (raceObs, error) {
	o.postings = map[string]int{}
	for _, id := range ids {
		rows, err := sv.LedgerAuditor.Query(ctx, `SELECT effective_date::text FROM ledger.transactions WHERE external_ref = $1`, id)
		if err != nil {
			return o, err
		}
		n := 0
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				rows.Close()
				return o, err
			}
			o.postings[d]++
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return o, err
		}
		if n != 1 {
			o.notOnce++
		}
	}
	return o, nil
}

// ---------------------------------------------------------------------------
// Reconciliation
// ---------------------------------------------------------------------------

// checkReconDay compares one date's reconciliation report with what it must
// say of each payment: want maps a UETR to its item type, and nothing else
// may be in the report.
func checkReconDay(s *sc, r recon.Report, want map[string]string, names map[string]string) {
	got := map[string]string{}
	var lines, wrong []string
	for _, it := range r.Items {
		n := names[it.UETR]
		if n == "" {
			n = "unexpected " + it.UETR
		}
		if got[it.UETR] != "" || want[it.UETR] != it.Type {
			wrong = append(wrong, n+" is "+it.Type)
		}
		got[it.UETR] = it.Type
		lines = append(lines, n+" "+it.Type)
	}
	for u, t := range want {
		if got[u] == "" {
			wrong = append(wrong, names[u]+" is absent, want "+t)
		}
	}
	sort.Strings(lines)
	sort.Strings(wrong)
	s.check("reconciliation of "+r.BusinessDate+" reports exactly the date skew", "", len(want) > 0 && len(wrong) == 0,
		"items: %s; wrong: %v", strings.Join(lines, ", "), wrong)
}

// checkSkewSuspense: each skewed payment has two breaks, one a day, whose
// proposed suspense amounts cancel, and nothing has been posted for them.
func checkSkewSuspense(s *sc, items []recon.SuspenseItem, breakUETR map[string]string, skewed []string) {
	sum, n := map[string]int64{}, map[string]int{}
	var bad []string
	for _, it := range items {
		u := breakUETR[it.BreakID]
		sum[u] += it.AmountMinor
		n[u]++
		if it.Status != recon.SuspenseProposed || it.LedgerTxnID != "" {
			bad = append(bad, it.ID+" is "+it.Status)
		}
	}
	for _, u := range skewed {
		if n[u] != 2 || sum[u] != 0 {
			bad = append(bad, fmt.Sprintf("%s: %d items, sum %d", u, n[u], sum[u]))
		}
	}
	s.check("each skewed payment's two breaks propose suspense amounts that cancel; nothing is posted without staff", "",
		len(items) == 2*len(skewed) && len(bad) == 0, "%d proposals for %d payments; problems: %v", len(items), len(skewed), bad)
}

// reconciler builds the reconciler as cmd/eod does.
func (sv *Services) reconciler(ctx context.Context) (*recon.Reconciler, error) {
	e := sv.emb
	rdb, err := e.serviceDB(ctx, "recon", "10-recon-roles.sql")
	if err != nil {
		return nil, err
	}
	var suspense string
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT id::text FROM ledger.accounts WHERE code = 'suspense:recon:AED'`).Scan(&suspense); err != nil {
		return nil, err
	}
	files := e.certs["recon"]
	conns, err := recon.Dial(recon.Endpoints{LedgerAddr: e.ledgerAddr, LedgerServer: "localhost",
		PaymentsAddr: sv.payAddr, PaymentsServer: "localhost", TLS: files, RailServer: "simulators", RailTLS: files}, nil)
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, conns.Close)
	log := quietLogger(e.log)
	return &recon.Reconciler{
		Rail:                recon.RailStatements{BaseURL: sv.railURL, Client: conns.Rail, Currency: currency},
		Ledger:              recon.GRPCLedger{Client: conns.Ledger, SettlementAccountID: sv.settlement.String()},
		Payments:            recon.GRPCPayments{Client: conns.Payments},
		Store:               recon.PGStore{Pool: rdb.app},
		SettlementAccountID: sv.settlement.String(), Logger: log,
		Suspense: &recon.Suspense{Pool: rdb.app, Ledger: conns.Ledger, SettlementAccountID: sv.settlement.String(),
			SuspenseAccountID: suspense, Currency: currency, Logger: log},
	}, nil
}

// ---------------------------------------------------------------------------
// The scenario
// ---------------------------------------------------------------------------

// finishLeftovers runs recovery until no payment of an earlier scenario is
// open. Some negative controls abandon one (p3-6's keeps a hold it never
// recorded). This scenario's own recovery would otherwise finish it on a day
// that was moved back: an extra payment in that day's reconciliation, and an
// account whose entries go back in time, which the statements step refuses.
func (sv *Services) finishLeftovers(ctx context.Context) error {
	for deadline, first := time.Now().Add(30*time.Second), true; ; first = false {
		var open []string
		if err := sv.PaymentsAuditor.QueryRow(ctx, `SELECT coalesce(array_agg(id::text || ' ' || state::text ORDER BY id), '{}')
			FROM payments.payments WHERE state IN ('created', 'held', 'sent', 'unknown') AND NOT (kind = 'inbound' AND state = 'held')`).Scan(&open); err != nil {
			return fmt.Errorf("find open payments: %w", err)
		}
		if len(open) == 0 {
			return nil
		}
		if first {
			sv.emb.log.WarnContext(ctx, "finishing payments earlier scenarios left open", "payments", open)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("earlier scenarios left payments recovery cannot finish: %v", open)
		}
		if _, err := sv.PaymentsSvc.RecoverStale(ctx); err != nil {
			return fmt.Errorf("recovery: %w", err)
		}
		if !sleepCtx(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
}

type flight struct {
	payer
	name, id, uetr string
	amount         int64
}

func scenarioMidnight(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund = 1_000_00
	env, err := sv.phase8(ctx)
	if err != nil {
		return nil, "", err
	}
	e := sv.emb
	rec, err := sv.reconciler(ctx)
	if err != nil {
		return nil, "", err
	}
	d := sv.midnight
	d1, d2 := d.AddDate(0, 0, 1), d.AddDate(0, 0, 2)
	day, next := d.Format(time.DateOnly), d1.Format(time.DateOnly)
	if err := sv.finishLeftovers(ctx); err != nil {
		return nil, "", err
	}
	if err := env.moveOpenDayBack(ctx, d); err != nil {
		return nil, "", err
	}
	if err := sv.Rail.SetBusinessDate(d); err != nil {
		return nil, "", err
	}

	flights := map[string]*flight{}
	names := map[string]string{} // UETR to name
	uetr := func(name string) string { return flights[name].uetr }
	newFlight := func(name string, amount int64) (*flight, error) {
		p, err := sv.newPayer(ctx, fund)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		f := &flight{payer: p, name: name, amount: amount}
		flights[name] = f
		return f, nil
	}
	// submit sends the payment; the rail meets it with the fault, if any.
	submit := func(f *flight, fault rail.Mode) (paymentsv1.PaymentState, error) {
		if fault != "" {
			if err := sv.rule(rail.Rule{Mode: fault}); err != nil {
				return 0, err
			}
		}
		r, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) {
			return sv.outbound(ctx, f.payer, sv.prefix+"-midnight-"+f.name, f.amount)
		})
		if err != nil {
			return 0, fmt.Errorf("%s: %w", f.name, err)
		}
		f.id, f.uetr = r.GetPayment().GetId(), r.GetPayment().GetUetr()
		names[f.uetr] = f.name
		return r.GetPayment().GetState(), nil
	}
	for i, name := range []string{"before", "late-acsc", "late-rjct", "unknown", "dropped", "rail-first", "control"} {
		// Different amounts, so no two can be mistaken for each other.
		if _, err := newFlight(name, int64(100_00+(i+1)*11_00)); err != nil {
			return nil, "", err
		}
	}
	// The payee of the racing transfers is a customer of its own, so that the
	// flights' balances stay theirs.
	_, sink, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return nil, "", err
	}
	var racers []racer
	for range 8 {
		cid, from, err := sv.verifiedCustomer(ctx, "", fund)
		if err != nil {
			return nil, "", err
		}
		racers = append(racers, racer{cid: cid, from: from, to: sink})
	}

	// Day D, before the close.
	if _, err := submit(flights["before"], ""); err != nil {
		return nil, "", err
	}
	if _, err := sv.waitState(ctx, flights["before"].id, paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false); err != nil {
		return nil, "", err
	}
	letBy, release := sv.railGate.close()
	defer release()
	if _, err := submit(flights["late-acsc"], ""); err != nil {
		return nil, "", err
	}
	if _, err := submit(flights["late-rjct"], rail.ModeFail); err != nil {
		return nil, "", err
	}
	for deadline := time.Now().Add(20 * time.Second); sv.railGate.waiting.Load() < 2; {
		if time.Now().After(deadline) || !sleepCtx(ctx, 10*time.Millisecond) {
			return nil, "", errors.New("the rail's two answers did not reach the gate")
		}
	}
	letBy()
	if _, err := submit(flights["unknown"], rail.ModeTimeout); err != nil {
		return nil, "", err
	}
	if _, err := submit(flights["dropped"], rail.ModeDrop); err != nil {
		return nil, "", err
	}
	// The rail's midnight comes first; the ledger's D is still open.
	if err := sv.Rail.SetBusinessDate(d1); err != nil {
		return nil, "", err
	}
	if _, err := submit(flights["rail-first"], ""); err != nil {
		return nil, "", err
	}
	if _, err := sv.waitState(ctx, flights["rail-first"].id, paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false); err != nil {
		return nil, "", err
	}
	// A hold with an expiry, which end of day does wait to see released.
	hctx, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	expiring, err := sv.ledgerMoney.CreateHold(hctx, &ledgerv1.CreateHoldRequest{
		IdempotencyKey: sv.prefix + "-midnight-expiring", Code: "payment_out", Description: "prove expiring hold",
		ExpiresAt: timestamppb.New(time.Now().Add(500 * time.Millisecond)),
		Entries: []*ledgerv1.Entry{
			{AccountId: racers[0].from, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 5_00, Currency: currency},
			{AccountId: sv.settlement.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 5_00, Currency: currency},
		}})
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("expiring hold: %w", err)
	}
	sleepCtx(ctx, time.Until(expiring.GetExpiresAt().AsTime()))

	inFlight := []string{"late-acsc", "late-rjct", "unknown", "dropped"}
	var heldTotal int64
	for _, n := range inFlight {
		heldTotal += flights[n].amount
	}
	states := func() (string, error) {
		var out []string
		for _, n := range inFlight {
			p, err := sv.getPayment(ctx, flights[n].id)
			if err != nil {
				return "", err
			}
			out = append(out, n+"="+strings.TrimPrefix(p.GetState().String(), "PAYMENT_STATE_"))
		}
		return strings.Join(out, " "), nil
	}
	before, err := states()
	if err != nil {
		return nil, "", err
	}
	s.check("four payments are accepted and held on "+day+" with no answer from the rail", "",
		before == "late-acsc=SENT late-rjct=SENT unknown=UNKNOWN dropped=SENT", "%s", before)

	// End of day for D, with the transfers racing its close.
	closer := &racingCloser{DayCloser: rpcCloser{env.eodClient}, first: make(chan struct{}), closing: make(chan struct{}), closed: make(chan struct{})}
	runEOD := func(date time.Time, c eod.DayCloser) (eod.Report, error) {
		cfg := eod.Config{Ledger: eod.PGLedgerView{Pool: env.reader}, Closer: c, Reconciler: rec, Poll: 100 * time.Millisecond}
		o, err := eod.New(eod.PGStore{Pool: env.eodApp}, cfg.Plan, eod.Options{Owner: "prove-midnight", Backoff: 50 * time.Millisecond,
			MaxBackoff: time.Second, MaxWait: time.Minute, AttemptTimeout: time.Minute, Logger: quietLogger(e.log)})
		if err != nil {
			return eod.Report{}, err
		}
		return o.Run(ctx, date)
	}
	checkRun := func(date time.Time, r eod.Report, err error) {
		out := map[string]string{}
		for _, x := range r.Steps {
			out[x.Step] = x.Outcome
		}
		s.check("end of day "+eod.DateString(date)+" completes; it closes, seals and reconciles", "",
			err == nil && r.Complete && fmt.Sprint(r.NotBuilt) == "["+eod.StepProduct+"]",
			"err %v; close: %s; seal: %s; reconcile: %s; not configured here: %v", err, out[eod.StepClose], out[eod.StepSeal], out[eod.StepReconcile], r.NotBuilt)
	}
	raceCtx, stopRace := context.WithCancel(ctx)
	defer stopRace()
	raced := sv.raceTransfers(raceCtx, racers, closer)
	rep, err := runEOD(d, closer)
	checkRun(d, rep, err)
	if err != nil {
		return nil, "", nil
	}
	ids, race := raced()
	if race, err = sv.observeRace(ctx, ids, race); err != nil {
		return nil, "", err
	}
	checkRace(s, race, day, next)

	// The close released nothing the rail may still settle.
	after, err := states()
	if err != nil {
		return nil, "", err
	}
	var open, withExpiry int
	var heldNow int64
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT count(*), count(t.expires_at), coalesce(sum(e.amount), 0)::bigint
		FROM ledger.transactions t JOIN ledger.entries e ON e.transaction_id = t.id AND e.account_id = $1
		WHERE t.kind = 'pending' AND t.effective_date = $2 AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)`,
		sv.settlement, d).Scan(&open, &withExpiry, &heldNow); err != nil {
		return nil, "", err
	}
	s.check("the close left the four holds and their payments as they were; none has an expiry", "I5",
		after == before && open == 4 && withExpiry == 0 && heldNow == heldTotal,
		"%s; %d holds open for %d, want 4 for %d; %d with an expiry", after, open, heldNow, heldTotal, withExpiry)
	var expiredOn string
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT coalesce(max(effective_date::text), 'never') FROM ledger.transactions
		WHERE pending_id = $1::uuid AND kind = 'void_pending' AND code = 'hold_expiry'`, expiring.GetId()).Scan(&expiredOn); err != nil {
		return nil, "", err
	}
	s.check("a hold that did expire was voided before the close, dated "+day, "I5", expiredOn == day, "voided: %s", expiredOn)
	atClose, err := sv.dayBooks(ctx, d)
	if err != nil {
		return nil, "", err
	}
	checkDayBooks(s, day, atClose, dayBooks{})

	// After the close the rail's answers arrive, and recovery asks for the
	// two that never will.
	release()
	for _, x := range []struct {
		name    string
		want    paymentsv1.PaymentState
		recover bool
	}{
		{"late-acsc", paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false},
		{"late-rjct", paymentsv1.PaymentState_PAYMENT_STATE_VOIDED, false},
		{"unknown", paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, true},
		{"dropped", paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, true},
	} {
		_, err := sv.waitState(ctx, flights[x.name].id, x.want, x.recover)
		how := "on the rail's late answer"
		if x.recover {
			how = "by recovery"
		}
		s.check(x.name+": "+strings.ToLower(strings.TrimPrefix(x.want.String(), "PAYMENT_STATE_"))+" after the close, "+how, "", err == nil, "%v", err)
	}
	for _, w := range []flightWant{
		{name: "before", d: day, resolved: day, settled: true},
		{name: "late-acsc", d: day, resolved: next, settled: true},
		{name: "late-rjct", d: day, resolved: next},
		{name: "unknown", d: day, resolved: next, settled: true},
		{name: "dropped", d: day, resolved: next, settled: true},
		{name: "rail-first", d: day, resolved: day, settled: true},
	} {
		w.fund, w.amount = fund, flights[w.name].amount
		o, err := sv.observeFlight(ctx, flights[w.name].acct, uetr(w.name), d)
		if err != nil {
			return nil, "", err
		}
		checkFlight(s, w, o)
	}

	// End of day for D+1, then both days' books.
	rep, err = runEOD(d1, rpcCloser{env.eodClient})
	checkRun(d1, rep, err)
	if err != nil {
		return nil, "", nil
	}
	now, err := sv.dayBooks(ctx, d)
	if err != nil {
		return nil, "", err
	}
	checkDayBooks(s, day, now, atClose)
	booksD1, err := sv.dayBooks(ctx, d1)
	if err != nil {
		return nil, "", err
	}
	checkDayBooks(s, next, booksD1, dayBooks{})
	seals, err := env.sealer.VerifyAll(ctx, sv.LedgerAuditor)
	checkSealsVerify(s, seals, err)

	// Reconciliation joins a date's camt.053 with the ledger's postings of
	// the same date and does not pair across days (reconciliation.md,
	// decision 2), so a payment the two dated differently is a break on both.
	wantD := map[string]string{
		uetr("before"):     recon.TypeMatched,
		uetr("late-acsc"):  recon.BreakMissingPosting,
		uetr("unknown"):    recon.BreakMissingPosting,
		uetr("rail-first"): recon.BreakMissingOnRail,
	}
	wantD1 := map[string]string{
		uetr("dropped"):    recon.TypeMatched,
		uetr("late-acsc"):  recon.BreakMissingOnRail,
		uetr("unknown"):    recon.BreakMissingOnRail,
		uetr("rail-first"): recon.BreakMissingPosting,
	}
	store := recon.PGStore{Pool: rec.Suspense.Pool}
	breakUETR := map[string]string{}
	reconDay := func(date time.Time, want map[string]string) error {
		body, _, err := store.Latest(ctx, date)
		if err != nil {
			return err
		}
		var r recon.Report
		if err := json.Unmarshal(body, &r); err != nil {
			return fmt.Errorf("report of %s: %w", eod.DateString(date), err)
		}
		checkReconDay(s, r, want, names)
		return nil
	}
	if err := reconDay(d, wantD); err != nil {
		return nil, "", err
	}
	if err := reconDay(d1, wantD1); err != nil {
		return nil, "", err
	}
	// Run again once the payments are final: the breaks do not clear.
	if _, err := rec.Reconcile(ctx, d); err != nil {
		return nil, "", fmt.Errorf("reconcile %s again: %w", day, err)
	}
	if err := reconDay(d, wantD); err != nil {
		return nil, "", err
	}
	notOpen := 0
	for _, date := range []time.Time{d, d1} {
		bs, err := store.Breaks(ctx, date)
		if err != nil {
			return nil, "", err
		}
		for _, b := range bs {
			breakUETR[b.ID] = b.UETR
			if b.Status != recon.StatusOpen {
				notOpen++
			}
		}
	}
	s.check("the skew's breaks stay open for staff on both days, also after "+day+" is reconciled again", "",
		len(breakUETR) == 6 && notOpen == 0, "%d breaks, %d not open", len(breakUETR), notOpen)
	items, err := rec.Suspense.Items(ctx, false)
	if err != nil {
		return nil, "", err
	}
	checkSkewSuspense(s, items, breakUETR, []string{uetr("late-acsc"), uetr("unknown"), uetr("rail-first")})

	// Negative control: an end of day that releases every hold still open at
	// the close, on D+2. The harness makes the void as payments; the rail has
	// settled the payment, and its ACSC finds no hold.
	c := flights["control"]
	_, release2 := sv.railGate.close()
	defer release2()
	if err := sv.Rail.SetBusinessDate(d2); err != nil {
		return nil, "", err
	}
	if _, err := submit(c, ""); err != nil {
		return nil, "", err
	}
	var holdID string
	if err := sv.PaymentsAuditor.QueryRow(ctx, `SELECT ledger_hold_id::text FROM payments.payments WHERE id = $1::uuid`, c.id).Scan(&holdID); err != nil {
		return nil, "", fmt.Errorf("control: find the hold: %w", err)
	}
	vctx, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	_, err = sv.ledgerMoney.VoidHold(vctx, &ledgerv1.VoidHoldRequest{IdempotencyKey: sv.prefix + "-midnight-control-void",
		Code: "payment_out", Description: "prove: released at end of day", PendingId: holdID})
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("control: release the hold: %w", err)
	}
	if err := (rpcCloser{env.eodClient}).CloseDay(ctx, d2); err != nil {
		return nil, "", fmt.Errorf("control: close %s: %w", eod.DateString(d2), err)
	}
	for deadline := time.Now().Add(20 * time.Second); sv.railGate.waiting.Load() < 1; {
		if time.Now().After(deadline) || !sleepCtx(ctx, 10*time.Millisecond) {
			return nil, "", errors.New("control: the rail's answer did not reach the gate")
		}
	}
	release2()
	for deadline := time.Now().Add(20 * time.Second); ; {
		p, err := sv.getPayment(ctx, c.id)
		if err != nil {
			return nil, "", err
		}
		if p.GetRailStatus() == paymentsv1.RailStatus_RAIL_STATUS_ACSC {
			break
		}
		if time.Now().After(deadline) || !sleepCtx(ctx, 20*time.Millisecond) {
			return nil, "", errors.New("control: the rail's ACSC was not recorded")
		}
	}
	bad, err := sv.observeFlight(ctx, c.acct, c.uetr, d2)
	if err != nil {
		return nil, "", err
	}
	d2s, d3s := eod.DateString(d2), eod.DateString(d2.AddDate(0, 0, 1))
	return control("an end of day that releases the holds still waiting on the rail: the same check over a payment whose hold it released on "+d2s+
		" and whose ACSC came after the close must fail", func(cs *sc) {
		checkFlight(cs, flightWant{name: "control", d: d2s, resolved: d3s, settled: true, fund: fund, amount: c.amount}, bad)
	}), "", nil
}
