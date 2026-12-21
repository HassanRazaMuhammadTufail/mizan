package prove

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/type/date"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	productledger "github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

// The phase 8 gate scenario (plan task P8.4): end of day for two business
// dates, the last two of a month, with the orchestrator killed after each
// step in turn, then rerun.
//
// Everything is the real thing on develop: the eod orchestrator and its
// PostgreSQL run log (migrations/eod, 07-eod-roles.sql), the standard plan
// (eod.Config.Plan), the ledger over mutual TLS as "eod" (CloseBusinessDay,
// #130), the product engine (internal/product, one Wakala contract) as
// "product", the statements generator as "statements", and the ledger's own
// day-close job signing seals (an in-memory signer in place of OpenBao
// transit). cmd/eod does not wire the CloseBusinessDay RPC or the product
// engine yet (its close step waits for the ledger's cut-off and its product
// step reports NOT BUILT); the harness wires both through eod.Config, the
// orchestrator's public seams.
//
// The ledger cannot close a day after today (Asia/Dubai), so the scenario
// moves the open business day back to the third-last day of the previous
// month (an UPDATE of ledger.business_days as the superuser, as the eod
// integration test does), sets the contract up there, and then runs end of
// day for the last two days of that month. It runs last: it changes the
// ledger's business date for good, and the ledger process (scenario 5),
// whose day-close job would otherwise catch up the "overdue" days at its own
// cut-off, is stopped first.

// hmacSigner stands in for OpenBao transit in the seal signer.
type hmacSigner struct{ key []byte }

func (h hmacSigner) Sign(_ context.Context, digest []byte) (string, int, error) {
	m := hmac.New(sha256.New, h.key)
	m.Write(digest)
	return seal.FormatSignature(1, m.Sum(nil)), 1, nil
}

func (h hmacSigner) Verify(ctx context.Context, digest []byte, sig string) (bool, error) {
	want, _, _ := h.Sign(ctx, digest)
	return hmac.Equal([]byte(want), []byte(sig)), nil
}

// rpcCloser is eod's DayCloser through the ledger's CloseBusinessDay RPC,
// which closes the named day only if it is the open one.
type rpcCloser struct{ ledger ledgerv1.LedgerServiceClient }

func gdate(d time.Time) *date.Date {
	return &date.Date{Year: int32(d.Year()), Month: int32(d.Month()), Day: int32(d.Day())} // #nosec G115 -- calendar dates
}

func (c rpcCloser) CloseDay(ctx context.Context, d time.Time) error {
	cctx, cancel := context.WithTimeout(withActor(ctx, "system:eod"), callTimeout)
	defer cancel()
	_, err := c.ledger.CloseBusinessDay(cctx, &ledgerv1.CloseBusinessDayRequest{BusinessDate: gdate(d)})
	return err
}

// engineRunner is eod's ProductRunner over the product engine.
type engineRunner struct{ eng *product.Engine }

func (r engineRunner) RunDay(ctx context.Context, d time.Time) (string, error) {
	rep, err := r.eng.RunDay(ctx, d)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d contracts, %d posted, %d replayed", rep.Contracts, rep.Posted, rep.Replayed), nil
}

// countingStatements counts statements written across every run.
type countingStatements struct {
	eod.StatementWriter
	written atomic.Int64
	calls   atomic.Int64
}

var writtenRE = regexp.MustCompile(`: (\d+) written, (\d+) already present$`)

func (c *countingStatements) Month(ctx context.Context, month string, accounts []string) (string, error) {
	out, err := c.StatementWriter.Month(ctx, month, accounts)
	if err == nil {
		c.calls.Add(1)
		if m := writtenRE.FindStringSubmatch(out); m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			c.written.Add(n)
		}
	}
	return out, err
}

// dyingStore is the run log of an orchestrator process that dies: once
// dead it writes nothing more (not even the lease release).
type dyingStore struct {
	eod.PGStore
	dead atomic.Bool
}

var errDead = errors.New("prove: orchestrator process is dead")

func (s *dyingStore) Acquire(ctx context.Context, d time.Time, o string, st []string, ttl time.Duration) (bool, error) {
	if s.dead.Load() {
		return false, errDead
	}
	return s.PGStore.Acquire(ctx, d, o, st, ttl)
}

func (s *dyingStore) Release(ctx context.Context, d time.Time, o string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Release(ctx, d, o)
}

func (s *dyingStore) Begin(ctx context.Context, d time.Time, o, step string) (int, error) {
	if s.dead.Load() {
		return 0, errDead
	}
	return s.PGStore.Begin(ctx, d, o, step)
}

func (s *dyingStore) Retrying(ctx context.Context, d time.Time, o, step, m string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Retrying(ctx, d, o, step, m)
}

func (s *dyingStore) Finish(ctx context.Context, d time.Time, o, step, out string) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Finish(ctx, d, o, step, out)
}

func (s *dyingStore) Fail(ctx context.Context, d time.Time, o, step, m string, p bool) error {
	if s.dead.Load() {
		return errDead
	}
	return s.PGStore.Fail(ctx, d, o, step, m, p)
}

// chained runs the plan's steps one at a time, in its topological order,
// so that "killed after step k" names one moment. The steps themselves are
// the plan's own.
func chained(plan eod.Planner) eod.Planner {
	return func(d time.Time) []eod.Step {
		steps := plan(d)
		order, err := eod.Validate(steps)
		if err != nil {
			return steps // Run reports the error
		}
		byName := map[string]eod.Step{}
		for _, s := range steps {
			byName[s.Name] = s
		}
		out := make([]eod.Step, 0, len(order))
		for i, n := range order {
			s := byName[n]
			if i > 0 {
				s.After = append(append([]string(nil), s.After...), order[i-1])
			}
			out = append(out, s)
		}
		return out
	}
}

// killAfter makes the orchestrator die right after step's work is done and
// before the run log records it: the strongest crash for a rerun, which
// must redo the step without doing its effect twice.
func killAfter(plan eod.Planner, step string, die func()) eod.Planner {
	return func(d time.Time) []eod.Step {
		steps := plan(d)
		for i := range steps {
			if steps[i].Name != step {
				continue
			}
			inner := steps[i].Run
			steps[i].Run = func(ctx context.Context, in eod.Input) (string, error) {
				out, err := inner(ctx, in)
				if err != nil {
					return out, err
				}
				die()
				return "", errors.New("prove: orchestrator killed after the step's work, before the run log recorded it")
			}
		}
		return steps
	}
}

// eodObs is what the once-per-date check looks at.
type eodObs struct {
	dates           []time.Time
	closes          map[string]int // business_day.closed audit rows, by date
	signed          map[string]bool
	openDay         time.Time
	wantOpen        time.Time
	accruals        map[string]int // the contract's daily accrual postings, by effective date
	productKeys     int            // product transactions on the contract
	productKeysDist int            // distinct effects (each posting's description names its kind and day or month)
	statementAccts  int
	written         int64
}

// checkEODOnce: each date closed once and sealed, the ledger's open day
// right after the last, the product's accrual posted once per date and no
// product posting repeated, and each statement written once.
func checkEODOnce(s *sc, o eodObs) {
	for _, d := range o.dates {
		k := eod.DateString(d)
		s.check("closed exactly once: "+k, "", o.closes[k] == 1, "%d closes", o.closes[k])
		s.check("seal signed: "+k, "", o.signed[k], "no signature")
		s.check("profit accrued exactly once: "+k, "", o.accruals[k] == 1, "%d accruals", o.accruals[k])
	}
	extra := 0
	for k, n := range o.accruals {
		found := false
		for _, d := range o.dates {
			found = found || eod.DateString(d) == k
		}
		if !found {
			extra += n
		}
	}
	s.check("no accrual on any other date", "", extra == 0, "%d accruals on other dates: %v", extra, o.accruals)
	s.check("no product posting repeated (same effect, any key)", "", o.productKeys == o.productKeysDist,
		"%d product postings, %d distinct", o.productKeys, o.productKeysDist)
	s.check("the ledger's open day is the day after the last date run (no extra close)", "", o.openDay.Equal(o.wantOpen),
		"open day %s, want %s", eod.DateString(o.openDay), eod.DateString(o.wantOpen))
	s.check("each month-end statement written exactly once across all runs", "", o.statementAccts > 0 && o.written == int64(o.statementAccts),
		"%d written for %d accounts", o.written, o.statementAccts)
}

type p84 struct {
	sv                *Services
	e                 *Embedded
	super             *pgxpool.Pool // ledger database, superuser
	reader            *pgxpool.Pool
	eodApp            *pgxpool.Pool
	eodClient         ledgerv1.LedgerServiceClient
	cfg               eod.Config
	stmts             *countingStatements
	dir               string
	contract          product.Contract
	savings, payable  string
	leaseHeld         int
	runs              int
	productClient     ledgerv1.LedgerServiceClient
	statementAccounts int
}

func (p *p84) obs(ctx context.Context, dates []time.Time) (eodObs, error) {
	o := eodObs{dates: dates, closes: map[string]int{}, signed: map[string]bool{}, accruals: map[string]int{},
		wantOpen: dates[len(dates)-1].AddDate(0, 0, 1), written: p.stmts.written.Load(), statementAccts: p.statementAccounts}
	db := p.sv.LedgerAuditor
	for _, d := range dates {
		k := eod.DateString(d)
		var n int
		var signed bool
		if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM ledger.audit_log WHERE action = 'business_day.closed' AND subject = $1),
			EXISTS (SELECT 1 FROM ledger.seal_signatures WHERE business_date = $2)`, k, d).Scan(&n, &signed); err != nil {
			return o, err
		}
		o.closes[k], o.signed[k] = n, signed
	}
	if err := db.QueryRow(ctx, `SELECT business_date FROM ledger.business_days WHERE status = 'open'`).Scan(&o.openDay); err != nil {
		return o, err
	}
	o.openDay = time.Date(o.openDay.Year(), o.openDay.Month(), o.openDay.Day(), 0, 0, 0, 0, time.UTC)
	rows, err := db.Query(ctx, `SELECT t.effective_date::text, count(DISTINCT t.id) FROM ledger.transactions t
		JOIN ledger.entries e ON e.transaction_id = t.id
		WHERE t.initiated_service = 'product' AND t.description LIKE 'Wakala expected profit accrual %'
		  AND e.account_id = $1::uuid GROUP BY 1`, p.payable)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return o, err
		}
		o.accruals[k] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return o, err
	}
	err = db.QueryRow(ctx, `SELECT count(*), count(DISTINCT description) FROM ledger.transactions t
		WHERE t.initiated_service = 'product' AND EXISTS (SELECT 1 FROM ledger.entries e
		  WHERE e.transaction_id = t.id AND e.account_id IN ($1::uuid, $2::uuid))`, p.savings, p.payable).
		Scan(&o.productKeys, &o.productKeysDist)
	return o, err
}

func (p *p84) orchestrator(st eod.Store, plan eod.Planner) (*eod.Orchestrator, error) {
	p.runs++
	return eod.New(st, plan, eod.Options{Owner: fmt.Sprintf("prove-orch-%d", p.runs), LeaseTTL: 1500 * time.Millisecond,
		RenewEvery: 300 * time.Millisecond, Backoff: 50 * time.Millisecond, MaxBackoff: time.Second, MaxWait: time.Minute,
		AttemptTimeout: time.Minute, Logger: quietLogger(p.e.log)})
}

// runUntilLeased runs o for d, waiting while a dead orchestrator's lease is
// still live.
func (p *p84) runUntilLeased(ctx context.Context, st eod.Store, plan eod.Planner, d time.Time) (eod.Report, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		o, err := p.orchestrator(st, plan)
		if err != nil {
			return eod.Report{}, err
		}
		rep, err := o.Run(ctx, d)
		if !errors.Is(err, eod.ErrLeaseHeld) || time.Now().After(deadline) {
			return rep, err
		}
		p.leaseHeld++
		if !sleepCtx(ctx, 200*time.Millisecond) {
			return rep, ctx.Err()
		}
	}
}

// crashAndRerun runs end of day for d, killed after each step in turn,
// and finally to completion. It returns the steps it killed after.
func (p *p84) crashAndRerun(ctx context.Context, d time.Time) ([]string, error) {
	order, err := eod.Validate(p.cfg.Plan(d))
	if err != nil {
		return nil, err
	}
	pg := eod.PGStore{Pool: p.eodApp}
	var killed []string
	for _, step := range order {
		dying := &dyingStore{PGStore: pg}
		runCtx, kill := context.WithCancel(ctx)
		var once sync.Once
		fired := false
		plan := killAfter(chained(p.cfg.Plan), step, func() {
			once.Do(func() { fired = true; dying.dead.Store(true); kill() })
		})
		_, err := p.runUntilLeased(runCtx, dying, plan, d)
		kill()
		if ctx.Err() != nil {
			return killed, ctx.Err()
		}
		if !fired {
			return killed, fmt.Errorf("%s: the run did not reach step %s to be killed after it: %w", eod.DateString(d), step, err)
		}
		killed = append(killed, step)
	}
	rep, err := p.runUntilLeased(ctx, pg, chained(p.cfg.Plan), d)
	if err != nil || !rep.Complete {
		return killed, fmt.Errorf("%s: final rerun: %w (complete %v)", eod.DateString(d), err, rep.Complete)
	}
	return killed, nil
}

func scenarioEODCrashRerun(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, "", errors.New("needs the embedded Postgres")
	}
	if e.Target.Proc != nil {
		// Its day-close job (cut-off 24:00 Dubai) would close the moved-back
		// days on its own.
		if err := e.Target.Proc.Control.Kill(); err != nil {
			return nil, "", fmt.Errorf("stop the ledger process: %w", err)
		}
	}
	p := &p84{sv: sv, e: e}
	var err error
	if p.super, err = e.superPool(ctx, "ledger"); err != nil {
		return nil, "", err
	}
	if err := e.login(ctx, p.super, "prove_eod_reader", "mizan_ledger_reader"); err != nil {
		return nil, "", err
	}
	if err := e.login(ctx, p.super, "prove_ledger_seal", "mizan_ledger_app"); err != nil {
		return nil, "", err
	}
	if p.reader, err = e.openAs(ctx, "prove_eod_reader", "ledger", 4); err != nil {
		return nil, "", err
	}
	sealPool, err := e.openAs(ctx, "prove_ledger_seal", "ledger", 2)
	if err != nil {
		return nil, "", err
	}
	eodDB, err := e.serviceDB(ctx, "eod", "07-eod-roles.sql")
	if err != nil {
		return nil, "", err
	}
	p.eodApp = eodDB.app
	client := func(name string) (ledgerv1.LedgerServiceClient, error) {
		cc, err := e.dialTLS(e.ledgerAddr, name)
		if err != nil {
			return nil, err
		}
		return ledgerv1.NewLedgerServiceClient(cc), nil
	}
	if p.eodClient, err = client("eod"); err != nil {
		return nil, "", err
	}
	if p.productClient, err = client("product"); err != nil {
		return nil, "", err
	}
	stmtClient, err := client("statements")
	if err != nil {
		return nil, "", err
	}

	// The ledger's day-close job, never closing on its own (Manual), signing
	// the seals of the days eod closes, as cmd/ledger's does with OpenBao.
	sealer, err := seal.NewSealer(hmacSigner{key: []byte(e.pgPassword)}, seal.DefaultKey, quietLogger(e.log))
	if err != nil {
		return nil, "", err
	}
	closeJob, err := worker.NewCloseBusinessDay(worker.Manual{}, 200*time.Millisecond, sealer)
	if err != nil {
		return nil, "", err
	}
	runner, err := worker.NewRunner(sealPool, worker.Options{Logger: quietLogger(e.log)}, closeJob)
	if err != nil {
		return nil, "", err
	}
	wctx, stopSeals := context.WithCancel(context.WithoutCancel(ctx))
	sealsDone := make(chan struct{})
	go func() { defer close(sealsDone); _ = runner.Run(wctx) }()
	defer func() { stopSeals(); <-sealsDone }()

	// Dates: the last three days of the previous month in Asia/Dubai.
	dubai, err := time.LoadLocation("Asia/Dubai")
	if err != nil {
		return nil, "", err
	}
	y, m, _ := time.Now().In(dubai).Date()
	last := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	d0, d1, d2 := last.AddDate(0, 0, -2), last.AddDate(0, 0, -1), last
	var laterClosed int
	if err := p.super.QueryRow(ctx, `SELECT count(*) FROM ledger.business_days WHERE status = 'closed' AND business_date >= $1`, d0).
		Scan(&laterClosed); err != nil {
		return nil, "", err
	}
	if laterClosed > 0 {
		return nil, "", fmt.Errorf("the ledger already closed %d days on or after %s; this scenario needs them untouched", laterClosed, eod.DateString(d0))
	}
	if _, err := p.super.Exec(ctx, `UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'`, d0); err != nil {
		return nil, "", fmt.Errorf("move the open day back: %w", err)
	}

	// D0: the product engine sets up one Wakala contract, which is funded;
	// the harness closes D0 (outside eod's two dates).
	book := &product.MemoryBook{}
	p.contract = product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.New(), Currency: money.Currency(currency)}
	book.Add(p.contract)
	if err := book.SetWakalaMonth(product.WakalaMonth{Month: last.Format("2006-01"), ExpectedRate: "0.0325",
		PublishedOn: time.Date(last.Year(), last.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -5).Format(time.DateOnly),
		PoolReturn:  "0.0325"}); err != nil {
		return nil, "", err
	}
	eng, err := product.NewEngine(product.Config{Ledger: productledger.New(p.productClient), Book: book,
		Products: []product.Product{product.WakalaSavingsV1(book)}, Logger: quietLogger(e.log)})
	if err != nil {
		return nil, "", err
	}
	if _, err := eng.RunDay(ctx, d0); err != nil {
		return nil, "", fmt.Errorf("product set-up on %s: %w", eod.DateString(d0), err)
	}
	savCode, payCode := product.WakalaAccountCodes(p.contract)
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT (SELECT id::text FROM ledger.accounts WHERE code = $1),
		(SELECT id::text FROM ledger.accounts WHERE code = $2)`, savCode, payCode).Scan(&p.savings, &p.payable); err != nil {
		return nil, "", fmt.Errorf("find the contract's accounts: %w", err)
	}
	var aani string
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT id::text FROM ledger.accounts WHERE code = 'settlement:aani:AED'`).Scan(&aani); err != nil {
		return nil, "", err
	}
	fctx, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	_, err = sv.ledgerMoney.Post(fctx, &ledgerv1.PostRequest{IdempotencyKey: "p84-fund-" + p.contract.ID.String(), Code: "payment_in",
		Entries: []*ledgerv1.Entry{
			{AccountId: aani, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 1_000_000, Currency: currency},
			{AccountId: p.savings, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 1_000_000, Currency: currency},
		}})
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("fund the Wakala deposit: %w", err)
	}
	if err := (rpcCloser{p.eodClient}).CloseDay(ctx, d0); err != nil {
		return nil, "", fmt.Errorf("close %s: %w", eod.DateString(d0), err)
	}

	p.dir, err = os.MkdirTemp("", "mizan-prove-statements-")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.RemoveAll(p.dir) }()
	p.stmts = &countingStatements{StatementWriter: &eod.StatementsJob{Generator: &statements.Generator{Ledger: stmtClient}, Dir: p.dir}}
	view := eod.PGLedgerView{Pool: p.reader}
	p.cfg = eod.Config{Ledger: view, Closer: rpcCloser{p.eodClient}, Product: engineRunner{eng}, Statements: p.stmts,
		Poll: 100 * time.Millisecond}

	dates := []time.Time{d1, d2}
	for _, d := range dates {
		killed, err := p.crashAndRerun(ctx, d)
		s.check("end of day "+eod.DateString(d)+": killed after each step in turn, then completed", "", err == nil,
			"killed after %v: %v", killed, err)
		if err != nil {
			return nil, "", nil
		}
		// Every step ran twice: once in the run killed after it, once in the
		// rerun that redid it.
		recs, err := (eod.PGStore{Pool: p.eodApp}).Steps(ctx, d)
		if err != nil {
			return nil, "", err
		}
		var notTwice []string
		for _, r := range recs {
			if r.State != eod.Done || r.Attempts < 2 {
				notTwice = append(notTwice, fmt.Sprintf("%s=%s/%d", r.Step, r.State, r.Attempts))
			}
		}
		s.check("end of day "+eod.DateString(d)+": every step done, each redone after its crash", "",
			len(notTwice) == 0 && len(recs) == len(killed), "%d steps, %d kills; not done or not redone: %v", len(recs), len(killed), notTwice)
	}
	s.check("a second orchestrator was kept out while the dead one's lease was live", "", p.leaseHeld > 0,
		"%d refusals (ErrLeaseHeld)", p.leaseHeld)
	accts, err := view.CustomerAccounts(ctx, d2)
	if err != nil {
		return nil, "", err
	}
	p.statementAccounts = len(accts)
	var badFiles []string
	for _, a := range accts {
		b, err := os.ReadFile(filepath.Join(p.dir, d2.Format("2006-01")+"-"+a+".json")) //nolint:gosec // the harness's own temporary directory
		if err != nil {
			badFiles = append(badFiles, a+": "+err.Error())
			continue
		}
		st, err := statements.Decode(b)
		if err == nil {
			err = statements.Verify(st)
		}
		if err != nil {
			badFiles = append(badFiles, a+": "+err.Error())
		}
	}
	s.check("the month's statements are on disk and verify", "", len(accts) > 0 && len(badFiles) == 0,
		"%d accounts; problems: %v", len(accts), badFiles)

	o, err := p.obs(ctx, dates)
	if err != nil {
		return nil, "", err
	}
	checkEODOnce(s, o)

	// A rerun that has lost its run log entirely (a fresh in-memory log)
	// changes nothing: every step is idempotent where its effect lives. It
	// cannot complete either: the product step refuses once the day is
	// closed, which needs an operator, as designed.
	beforeWritten := p.stmts.written.Load()
	rep, rerr := p.runUntilLeased(ctx, eod.NewMemStore(), p.cfg.Plan, d2)
	again, err := p.obs(ctx, dates)
	if err != nil {
		return nil, "", err
	}
	s.check("a rerun of "+eod.DateString(d2)+" with an empty run log closes, posts and writes nothing again", "",
		fmt.Sprint(again) == fmt.Sprint(o) && p.stmts.written.Load() == beforeWritten,
		"run: %v (complete %v); before %+v after %+v", rerr, rep.Complete, o, again)

	// Negative control: a rerun that ignores the run log and the ledger's
	// day status, closing whatever day is open and posting the day's
	// accrual again under a fresh key. The once-per-date check must fail.
	open := again.openDay
	if err := (rpcCloser{p.eodClient}).CloseDay(ctx, open); err != nil {
		return nil, "", fmt.Errorf("control: close the open day: %w", err)
	}
	var expense string
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT id::text FROM ledger.accounts WHERE code = 'expense:profit:wakala:AED'`).Scan(&expense); err != nil {
		return nil, "", fmt.Errorf("control: find the profit expense account: %w", err)
	}
	pctx, cancel := context.WithTimeout(withActor(ctx, "system:product"), callTimeout)
	_, err = p.productClient.Post(pctx, &ledgerv1.PostRequest{
		IdempotencyKey: "wakala_savings:" + p.contract.ID.String() + ":accrual:" + eod.DateString(d2) + ":rerun-" + uuid.NewString(),
		Code:           "profit_accrual", Description: "Wakala expected profit accrual " + eod.DateString(d2),
		Entries: []*ledgerv1.Entry{
			{AccountId: expense, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 89, Currency: currency},
			{AccountId: p.payable, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 89, Currency: currency},
		}})
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("control: post the accrual again: %w", err)
	}
	bad, err := p.obs(ctx, dates)
	if err != nil {
		return nil, "", err
	}
	ctl := control("a rerun that ignores the run log and the ledger's status closes whatever day is open ("+eod.DateString(open)+
		") and posts the accrual again under a fresh key; the once-per-date check must fail", func(cs *sc) { checkEODOnce(cs, bad) })
	return ctl, "", nil
}
