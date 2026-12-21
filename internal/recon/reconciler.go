package recon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
)

// Store keeps reports and breaks. PGStore implements it.
type Store interface {
	Save(ctx context.Context, rep Report, body []byte, sha string) (Saved, error)
}

// Reconciler runs one date's match and stores it. It implements
// eod.Reconciler, so the end-of-day orchestrator's reconcile step can call
// it after the close.
type Reconciler struct {
	Rail                StatementSource
	Ledger              LedgerSource
	Payments            PaymentSource
	Store               Store
	SettlementAccountID string
	Logger              *slog.Logger
	// Poll is how long eod waits before asking again while the ledger has
	// not closed the date. Default one minute.
	Poll time.Duration
	// Suspense, when set, runs after each successful reconciliation from
	// Reconcile (eod's step): it proposes the date's breaks for suspense,
	// posts approved items and clears items of resolved breaks. Nil: breaks
	// are only stored.
	Suspense *Suspense
}

var _ eod.Reconciler = (*Reconciler)(nil)

// Result is one run's outcome.
type Result struct {
	Report Report
	JSON   []byte
	SHA256 string
	Saved  Saved
}

// ErrDayOpen is returned while the ledger has not closed the date: its
// postings are not final, so neither is the match.
var ErrDayOpen = errors.New("recon: the ledger has not closed this business date")

// Run reconciles date. It reads the three sources, matches, and saves the
// report unless the latest one for the date is identical. Safe to repeat.
func (r *Reconciler) Run(ctx context.Context, date time.Time) (Result, error) {
	date = civil(date)
	closed, err := r.Ledger.DayClosed(ctx, date)
	if err != nil {
		return Result{}, err
	}
	if !closed {
		return Result{}, ErrDayOpen
	}
	sts, err := r.Rail.Statements(ctx, date)
	if err != nil {
		return Result{}, err
	}
	rail := RailEntries(sts)
	ledger, err := r.Ledger.SettlementPostings(ctx, date)
	if err != nil {
		return Result{}, err
	}
	uetrs := map[string]bool{}
	for _, e := range rail {
		uetrs[e.UETR] = true
	}
	refs := map[string]bool{}
	for _, l := range ledger {
		if l.ExternalRef != "" {
			refs[l.ExternalRef] = true
		}
	}
	pays, err := r.Payments.Lookup(ctx, sortedSet(uetrs), sortedSet(refs))
	if err != nil {
		return Result{}, err
	}
	rep := Match(Input{Date: date, SettlementAccountID: r.SettlementAccountID, Statements: len(sts),
		Rail: rail, Ledger: ledger, Payments: pays})
	body, sha, err := rep.JSON()
	if err != nil {
		return Result{}, err
	}
	saved, err := r.Store.Save(ctx, rep, body, sha)
	if err != nil {
		return Result{}, fmt.Errorf("recon: save report: %w", err)
	}
	r.log(ctx, rep, sha, saved)
	return Result{Report: rep, JSON: body, SHA256: sha, Saved: saved}, nil
}

func (r *Reconciler) log(ctx context.Context, rep Report, sha string, saved Saved) {
	l := r.Logger
	if l == nil {
		l = slog.Default()
	}
	l.InfoContext(ctx, "reconciled", "business_date", rep.BusinessDate, "breaks", rep.Breaks,
		"matched", rep.Counts[TypeMatched], "returned_pairs", rep.Counts[TypeReturnedPair],
		"report_version", saved.Version, "new_report", saved.New, "report_sha256", sha)
	for _, it := range rep.BreakItems() {
		l.WarnContext(ctx, "reconciliation break", "business_date", rep.BusinessDate, "type", it.Type,
			"uetr", it.UETR, "payment_id", it.PaymentID, "ledger_txn_ids", it.LedgerTxnIDs,
			"rail_net_minor", it.RailNetMinor, "ledger_net_minor", it.LedgerNetMinor, "currency", it.Currency)
	}
}

// Reconcile implements eod.Reconciler: the outcome is the summary line with
// the report's version and hash. Breaks are a result, not a failure: the
// step is done and the breaks wait for staff. A date the ledger has not
// closed is "not yet"; a date it never opened is permanent.
func (r *Reconciler) Reconcile(ctx context.Context, date time.Time) (string, error) {
	res, err := r.Run(ctx, date)
	switch {
	case errors.Is(err, ErrDayOpen):
		poll := r.Poll
		if poll <= 0 {
			poll = time.Minute
		}
		return "", eod.NotYet("the ledger has not closed "+civil(date).Format(time.DateOnly), poll)
	case errors.Is(err, ErrDayNotFound), errors.Is(err, ErrStatement):
		return "", eod.Permanent(err)
	case err != nil:
		return "", err
	}
	out := fmt.Sprintf("%s; report v%d sha256 %s", res.Report.Summary(), res.Saved.Version, res.SHA256[:16])
	if r.Suspense != nil {
		sr, err := r.Suspense.Sync(ctx, date)
		if err != nil {
			// Retried: Run writes nothing new and Sync is idempotent.
			return "", fmt.Errorf("recon: suspense: %w", err)
		}
		out += "; " + sr.String()
	}
	return out, nil
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
