package eod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Step names of the standard plan.
const (
	StepOpenDay    = "open-day"
	StepProduct    = "product"
	StepHolds      = "holds"
	StepClose      = "close"
	StepSeal       = "seal"
	StepReconcile  = "reconcile"
	StepStatements = "statements"
	StepReport     = "report"
)

// DayStatus is what the ledger says about one business date.
type DayStatus struct {
	Exists   bool // the ledger has opened this date
	Closed   bool
	ClosedAt time.Time
	Sealed   bool // the day's seal is signed
}

// LedgerView is what the orchestrator reads from the ledger. The ledger API
// has no RPC for any of it yet (docs/design/end-of-day.md lists the ones it
// needs); PGLedgerView reads it from the ledger database as a member of
// mizan_ledger_reader in the meantime.
type LedgerView interface {
	// OpenBusinessDate is the ledger's open business day.
	OpenBusinessDate(ctx context.Context) (time.Time, error)
	// DayStatus reports on one date.
	DayStatus(ctx context.Context, date time.Time) (DayStatus, error)
	// ExpiredHolds counts holds that expired at or before asOf and are not
	// yet resolved (the ledger's hold-expiry worker voids them).
	ExpiredHolds(ctx context.Context, asOf time.Time) (int, error)
	// CustomerAccounts lists the ids of customer accounts with any entry
	// dated on or before through, in id order.
	CustomerAccounts(ctx context.Context, through time.Time) ([]string, error)
}

// DayCloser asks the ledger to close date. It must close date only if date
// is the open day, and do nothing if date is already closed: the ledger
// closes "whatever day is open", so a closer that cannot name the day would
// close the next one if the ledger's own cut-off got there first.
type DayCloser interface {
	CloseDay(ctx context.Context, date time.Time) error
}

// ProductRunner runs the product engine for a business date, while that
// date is open (P9.2: Engine.RunDay). Idempotent by the ledger's keys.
type ProductRunner interface {
	RunDay(ctx context.Context, date time.Time) (string, error)
}

// InertProductRunner is a ProductRunner that never posts, such as cmd/eod's
// runner when products are not configured. The product step runs it whatever
// the ledger's open day: the open-day check exists so postings are not dated
// on the wrong day, and an inert runner makes none.
type InertProductRunner interface {
	ProductRunner
	PostsNothing()
}

// Reconciler reconciles the bank's settlement accounts for a closed date
// against the rail's camt.053 statement (P3.9).
type Reconciler interface {
	Reconcile(ctx context.Context, date time.Time) (string, error)
}

// StatementWriter produces the month's statements for these accounts.
// StatementsJob implements it.
type StatementWriter interface {
	Month(ctx context.Context, month string, accounts []string) (string, error)
}

// Calendar says which business dates end a month.
type Calendar interface {
	LastBusinessDayOfMonth(date time.Time) bool
}

// EveryDay is the ledger's calendar: it opens D+1 when it closes D, so every
// calendar day is a business day and the last of the month is the last
// calendar day.
type EveryDay struct{}

// LastBusinessDayOfMonth implements Calendar.
func (EveryDay) LastBusinessDayOfMonth(d time.Time) bool {
	return civil(d).AddDate(0, 0, 1).Day() == 1
}

// Config wires the standard plan.
type Config struct {
	Ledger LedgerView // required
	// Closer closes the day. Nil: the close step waits for the ledger's
	// own cut-off (DAY_CLOSE_CUTOFF), polling.
	Closer DayCloser
	// Product, nil: a NOT BUILT placeholder (cmd/eod passes one that says
	// products are not configured).
	Product ProductRunner
	// Reconciler, nil: a NOT BUILT placeholder (cmd/eod passes one that says
	// reconciliation is not configured).
	Reconciler Reconciler
	// Statements, nil: a NOT BUILT placeholder at month end.
	Statements StatementWriter
	// Calendar, default EveryDay.
	Calendar Calendar
	// SkipSeal lets the seal step pass on an unsigned seal (a ledger
	// without OpenBao). The outcome says so. Default: wait for the signature.
	SkipSeal bool
	// Poll is how often a waiting step checks again. Default 30s.
	Poll time.Duration
	// Now is the clock, default time.Now.
	Now func() time.Time
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Config) poll() time.Duration {
	if c.Poll > 0 {
		return c.Poll
	}
	return 30 * time.Second
}

// Plan returns the standard DAG for date:
//
//	open-day ─┬─ product ─┐
//	          └─ holds ───┴─ close ─┬─ seal ──────┐
//	                                ├─ reconcile ─┼─ report
//	                                └─ statements ┘   (month end only)
//
// The product engine runs for D while D is open, before the close: its
// postings are dated D, and its inputs (everything before D) are final once
// D-1 closed. Statements wait for the close so the month's last postings,
// the Wakala payout among them, are in.
func (c Config) Plan(date time.Time) []Step {
	date = civil(date)
	cal := c.Calendar
	if cal == nil {
		cal = EveryDay{}
	}
	steps := []Step{
		{Name: StepOpenDay, Run: c.openDay},
		{Name: StepProduct, After: []string{StepOpenDay}, Run: c.product},
		{Name: StepHolds, After: []string{StepOpenDay}, Run: c.holds},
		{Name: StepClose, After: []string{StepProduct, StepHolds}, Run: c.closeDay},
		{Name: StepSeal, After: []string{StepClose}, Run: c.seal},
		{Name: StepReconcile, After: []string{StepClose}, Run: c.reconcile},
	}
	last := []string{StepSeal, StepReconcile}
	if cal.LastBusinessDayOfMonth(date) {
		steps = append(steps, Step{Name: StepStatements, After: []string{StepClose, StepProduct}, Run: c.statements})
		last = append(last, StepStatements)
	}
	return append(steps, Step{Name: StepReport, After: last, Run: report})
}

// openDay checks that D is open or already closed: the DAG for a date the
// ledger has not reached yet must not start (the product engine would post
// on the wrong day).
func (c Config) openDay(ctx context.Context, in Input) (string, error) {
	open, err := c.Ledger.OpenBusinessDate(ctx)
	if err != nil {
		return "", fmt.Errorf("read open business date: %w", err)
	}
	open = civil(open)
	switch {
	case open.Before(in.Date):
		return "", Permanent(fmt.Errorf("business date %s is not open: the ledger's open day is %s; run end of day for that date first",
			DateString(in.Date), DateString(open)))
	case open.Equal(in.Date):
		return "business date " + DateString(in.Date) + " is open", nil
	}
	return fmt.Sprintf("business date %s already closed; the ledger's open day is %s", DateString(in.Date), DateString(open)), nil
}

func (c Config) product(ctx context.Context, in Input) (string, error) {
	if c.Product == nil {
		return NotBuilt("product engine is not wired in; no profit accrual, payout or Murabaha posting was made for " +
			DateString(in.Date)), nil
	}
	if _, inert := c.Product.(InertProductRunner); inert {
		return c.Product.RunDay(ctx, in.Date)
	}
	open, err := c.Ledger.OpenBusinessDate(ctx)
	if err != nil {
		return "", fmt.Errorf("read open business date: %w", err)
	}
	if !civil(open).Equal(in.Date) {
		// The ledger dates postings with its open day; once D is closed the
		// engine can no longer post for D. Not retried: someone must decide.
		return "", Permanent(fmt.Errorf("the product engine must run while %s is open, and the ledger's open day is %s",
			DateString(in.Date), DateString(civil(open))))
	}
	return c.Product.RunDay(ctx, in.Date)
}

// holds waits until the ledger's hold-expiry worker has voided every hold
// that has expired by now, so the day closes with none outstanding.
func (c Config) holds(ctx context.Context, _ Input) (string, error) {
	now := c.now()
	n, err := c.Ledger.ExpiredHolds(ctx, now)
	if err != nil {
		return "", fmt.Errorf("count expired holds: %w", err)
	}
	if n > 0 {
		return "", NotYet(fmt.Sprintf("%d expired holds not yet voided by the ledger's hold-expiry worker", n), c.poll())
	}
	return "no expired hold left unvoided as of " + now.UTC().Format(time.RFC3339), nil
}

func (c Config) closeDay(ctx context.Context, in Input) (string, error) {
	st, err := c.Ledger.DayStatus(ctx, in.Date)
	if err != nil {
		return "", fmt.Errorf("read day status: %w", err)
	}
	if !st.Exists {
		return "", Permanent(fmt.Errorf("the ledger has no business date %s", DateString(in.Date)))
	}
	if !st.Closed && c.Closer != nil {
		if err := c.Closer.CloseDay(ctx, in.Date); err != nil {
			return "", fmt.Errorf("close %s: %w", DateString(in.Date), err)
		}
		if st, err = c.Ledger.DayStatus(ctx, in.Date); err != nil {
			return "", fmt.Errorf("read day status: %w", err)
		}
	}
	if !st.Closed {
		return "", NotYet("waiting for the ledger to close "+DateString(in.Date)+" at its cut-off", c.poll())
	}
	return "closed at " + st.ClosedAt.UTC().Format(time.RFC3339), nil
}

func (c Config) seal(ctx context.Context, in Input) (string, error) {
	st, err := c.Ledger.DayStatus(ctx, in.Date)
	if err != nil {
		return "", fmt.Errorf("read day status: %w", err)
	}
	switch {
	case !st.Closed:
		return "", Permanent(fmt.Errorf("%s is not closed", DateString(in.Date)))
	case st.Sealed:
		return "seal of " + DateString(in.Date) + " is signed", nil
	case c.SkipSeal:
		return "seal of " + DateString(in.Date) + " is NOT signed (seal signing not required by configuration)", nil
	}
	return "", NotYet("waiting for the ledger to sign the seal of "+DateString(in.Date), c.poll())
}

func (c Config) reconcile(ctx context.Context, in Input) (string, error) {
	if c.Reconciler == nil {
		return NotBuilt("reconciliation against the rail's camt.053 is not wired in; nothing was reconciled for " +
			DateString(in.Date)), nil
	}
	return c.Reconciler.Reconcile(ctx, in.Date)
}

func (c Config) statements(ctx context.Context, in Input) (string, error) {
	month := in.Date.Format("2006-01")
	if c.Statements == nil {
		return NotBuilt("statements writer not configured; no statement was produced for " + month), nil
	}
	accts, err := c.Ledger.CustomerAccounts(ctx, in.Date)
	if err != nil {
		return "", fmt.Errorf("list customer accounts: %w", err)
	}
	return c.Statements.Month(ctx, month, accts)
}

// Summary is the report step's outcome, JSON.
type Summary struct {
	BusinessDate string            `json:"business_date"`
	Steps        map[string]string `json:"steps"`
	NotBuilt     []string          `json:"not_built"`
}

func report(_ context.Context, in Input) (string, error) {
	s := Summary{BusinessDate: DateString(in.Date), Steps: map[string]string{}, NotBuilt: []string{}}
	names := make([]string, 0, len(in.Results))
	for n := range in.Results {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		out := in.Results[n]
		s.Steps[n] = truncate(out, 600)
		if IsNotBuilt(out) {
			s.NotBuilt = append(s.NotBuilt, n)
		}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "", Permanent(err)
	}
	return string(b), nil
}

// ErrNoLedgerView is returned by Plan users that forgot the ledger view.
var ErrNoLedgerView = errors.New("eod: config needs a ledger view")

// Validate checks the config.
func (c Config) Validate() error {
	if c.Ledger == nil {
		return ErrNoLedgerView
	}
	return nil
}
