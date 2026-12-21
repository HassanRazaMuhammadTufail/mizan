package recon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// SuspenseCode is the ledger transaction code of a break's suspense posting
// and of its reversal. Its postings on the settlement account are not rail
// movements, so Match leaves them out of the items (see Report.Suspense).
const SuspenseCode = "recon_suspense"

// Suspense item statuses (recon.suspense_status).
const (
	SuspenseProposed  = "proposed"
	SuspenseApproved  = "approved"
	SuspensePosted    = "posted"
	SuspenseRejected  = "rejected"
	SuspenseWithdrawn = "withdrawn"
	SuspenseCleared   = "cleared"
)

// Suspense audit actions.
const (
	ActionSuspenseProposed  = "suspense.proposed"
	ActionSuspenseApproved  = "suspense.approved"
	ActionSuspenseRejected  = "suspense.rejected"
	ActionSuspensePosted    = "suspense.posted"
	ActionSuspenseWithdrawn = "suspense.withdrawn"
	ActionSuspenseCleared   = "suspense.cleared"
)

// ErrSelfApproval is a checker who is the item's maker.
var ErrSelfApproval = errors.New("recon: the proposer of a suspense posting cannot approve or reject it")

// SuspenseItem is a stored suspense item with its break's type and status.
type SuspenseItem struct {
	ID           string    `json:"id"`
	BreakID      string    `json:"break_id"`
	BreakType    string    `json:"break_type"`
	BreakStatus  string    `json:"break_status"`
	Seq          int       `json:"seq"`
	BusinessDate time.Time `json:"business_date"`
	Currency     string    `json:"currency"`
	// Rail net less ledger net: + debits settlement, credits suspense.
	AmountMinor    int64  `json:"amount_minor"`
	Status         string `json:"status"`
	ProposedBy     string `json:"proposed_by"`
	DecidedBy      string `json:"decided_by,omitempty"`
	DecisionReason string `json:"decision_reason,omitempty"`
	LedgerTxnID    string `json:"ledger_txn_id,omitempty"`
	ReversalTxnID  string `json:"reversal_txn_id,omitempty"`
	ClosedBy       string `json:"closed_by,omitempty"`
	ClosedReason   string `json:"closed_reason,omitempty"`
}

// PostKey is the ledger idempotency key of the item's posting: derived from
// the business date, the break id and the proposal's seq, so a retry, or a
// second process, can only ever post it once.
func (it SuspenseItem) PostKey() string {
	return fmt.Sprintf("recon-suspense:%s:%s:%d", it.BusinessDate.Format(time.DateOnly), it.BreakID, it.Seq)
}

// ClearKey is the ledger idempotency key of the item's reversal.
func (it SuspenseItem) ClearKey() string {
	return fmt.Sprintf("recon-suspense-clear:%s:%s:%d", it.BusinessDate.Format(time.DateOnly), it.BreakID, it.Seq)
}

// SuspenseLedger is the part of the ledger API the suspense postings need.
type SuspenseLedger interface {
	Post(ctx context.Context, in *ledgerv1.PostRequest, opts ...grpc.CallOption) (*ledgerv1.Transaction, error)
	Reverse(ctx context.Context, in *ledgerv1.ReverseRequest, opts ...grpc.CallOption) (*ledgerv1.Transaction, error)
}

// Suspense posts breaks' money differences to the suspense account, with a
// maker-checker gate, and reverses them when the breaks are resolved.
type Suspense struct {
	Pool                *pgxpool.Pool // recon's database, a member of mizan_recon_app
	Ledger              SuspenseLedger
	SettlementAccountID string
	SuspenseAccountID   string
	// Currency of both accounts. Breaks in another currency are left to
	// staff: nothing is proposed for them.
	Currency string
	Logger   *slog.Logger
}

// SyncResult counts what Sync did.
type SyncResult struct {
	Proposed, Posted, Withdrawn, Cleared int
}

func (r SyncResult) String() string {
	return fmt.Sprintf("suspense: %d proposed, %d posted, %d withdrawn, %d cleared", r.Proposed, r.Posted, r.Withdrawn, r.Cleared)
}

func (s *Suspense) log() *slog.Logger {
	if s.Logger == nil {
		return slog.Default()
	}
	return s.Logger
}

const itemCols = `i.id::text, i.break_id::text, b.break_type::text, b.status::text, i.seq, i.business_date, i.currency,
	i.amount_minor, i.status::text, i.proposed_by, coalesce(i.decided_by, ''), coalesce(i.decision_reason, ''),
	coalesce(i.ledger_txn_id::text, ''), coalesce(i.reversal_txn_id::text, ''), coalesce(i.closed_by, ''),
	coalesce(i.closed_reason, '')`

func scanItem(r pgx.Row) (SuspenseItem, error) {
	var it SuspenseItem
	err := r.Scan(&it.ID, &it.BreakID, &it.BreakType, &it.BreakStatus, &it.Seq, &it.BusinessDate, &it.Currency,
		&it.AmountMinor, &it.Status, &it.ProposedBy, &it.DecidedBy, &it.DecisionReason, &it.LedgerTxnID,
		&it.ReversalTxnID, &it.ClosedBy, &it.ClosedReason)
	return it, err
}

func (s *Suspense) item(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string, lock bool) (SuspenseItem, error) {
	sql := `SELECT ` + itemCols + ` FROM recon.suspense_items i JOIN recon.breaks b ON b.id = i.break_id WHERE i.id = $1`
	if lock {
		sql += ` FOR UPDATE OF i`
	}
	it, err := scanItem(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return it, ErrNotFound
	}
	return it, err
}

// Item reads one suspense item.
func (s *Suspense) Item(ctx context.Context, id string) (SuspenseItem, error) {
	if _, err := uuid.Parse(id); err != nil {
		return SuspenseItem{}, fmt.Errorf("%w: suspense item id", ErrBadRequest)
	}
	return s.item(ctx, s.Pool, id, false)
}

// Items lists suspense items, live ones only (proposed, approved, posted)
// unless all is set, oldest business date first.
func (s *Suspense) Items(ctx context.Context, all bool) ([]SuspenseItem, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+itemCols+` FROM recon.suspense_items i JOIN recon.breaks b ON b.id = i.break_id
		WHERE $1 OR i.status IN ('proposed', 'approved', 'posted') ORDER BY i.business_date, i.break_id, i.seq`, all)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SuspenseItem, error) { return scanItem(r) })
}

var actorOK = func(a string) bool { return staffRE.MatchString(a) || a == Actor }

// Propose proposes posting a break's money difference to suspense, as the
// reconciler (system:recon) or a staff user. The break must be open or
// explained, have a non-zero difference in the configured currency, and no
// live item. Audited.
func (s *Suspense) Propose(ctx context.Context, breakID, actor string) (SuspenseItem, error) {
	if !actorOK(actor) {
		return SuspenseItem{}, fmt.Errorf("%w: actor must be user:<staff id> or %s", ErrBadRequest, Actor)
	}
	if _, err := uuid.Parse(breakID); err != nil {
		return SuspenseItem{}, fmt.Errorf("%w: break id", ErrBadRequest)
	}
	var out SuspenseItem
	err := db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: actor}, func(tx pgx.Tx) error {
		var err error
		out, err = s.propose(ctx, tx, breakID, actor)
		return err
	})
	return out, err
}

func (s *Suspense) propose(ctx context.Context, tx pgx.Tx, breakID, actor string) (SuspenseItem, error) {
	var status, ccy string
	var amount int64
	err := tx.QueryRow(ctx, `SELECT status::text, currency, rail_net_minor - ledger_net_minor FROM recon.breaks
		WHERE id = $1 FOR UPDATE`, breakID).Scan(&status, &ccy, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return SuspenseItem{}, ErrNotFound
	}
	if err != nil {
		return SuspenseItem{}, err
	}
	switch {
	case status != StatusOpen && status != StatusExplained:
		return SuspenseItem{}, fmt.Errorf("%w: break is %s", ErrTransition, status)
	case amount == 0:
		return SuspenseItem{}, fmt.Errorf("%w: the break moves no money between the rail and the ledger", ErrTransition)
	case ccy != s.Currency:
		return SuspenseItem{}, fmt.Errorf("%w: break in %s, suspense account in %s", ErrTransition, ccy, s.Currency)
	}
	var live int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM recon.suspense_items WHERE break_id = $1
		AND status IN ('proposed', 'approved', 'posted')`, breakID).Scan(&live); err != nil {
		return SuspenseItem{}, err
	}
	if live > 0 {
		return SuspenseItem{}, fmt.Errorf("%w: the break already has a live suspense item", ErrTransition)
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO recon.suspense_items (break_id, seq, business_date, currency, amount_minor,
		  settlement_account_id, suspense_account_id, proposed_by)
		SELECT b.id, coalesce((SELECT max(seq) FROM recon.suspense_items WHERE break_id = b.id), 0) + 1,
		  b.business_date, b.currency, b.rail_net_minor - b.ledger_net_minor, $2, $3, $4
		FROM recon.breaks b WHERE b.id = $1
		RETURNING id::text`, breakID, s.SettlementAccountID, s.SuspenseAccountID, actor).Scan(&id)
	if err != nil {
		return SuspenseItem{}, err
	}
	it, err := s.item(ctx, tx, id, false)
	if err != nil {
		return it, err
	}
	return it, auditRec.Record(ctx, tx, ActionSuspenseProposed, subject(it.BusinessDate, it.ID), map[string]any{
		"break_id": it.BreakID, "break_type": it.BreakType, "seq": it.Seq, "amount_minor": it.AmountMinor, "currency": it.Currency})
}

// ProposeDate proposes, as the reconciler, every open or explained break of
// date with a money difference in the configured currency that has no live
// item and was never rejected. Safe to repeat.
func (s *Suspense) ProposeDate(ctx context.Context, date time.Time) (int, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT b.id::text FROM recon.breaks b
		WHERE b.business_date = $1 AND b.status IN ('open', 'explained') AND b.currency = $2
		  AND b.rail_net_minor <> b.ledger_net_minor
		  AND NOT EXISTS (SELECT 1 FROM recon.suspense_items i WHERE i.break_id = b.id
		                  AND i.status IN ('proposed', 'approved', 'posted', 'rejected'))
		ORDER BY b.break_key`, civil(date), s.Currency)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		_, err := s.Propose(ctx, id, Actor)
		switch {
		case errors.Is(err, ErrTransition):
			continue // moved, or proposed by someone else meanwhile
		case err != nil:
			return n, err
		}
		n++
	}
	return n, nil
}

// decide is the checker's step: approve or reject, as a staff user other
// than the maker, while the break is still open or explained.
func (s *Suspense) decide(ctx context.Context, id, actor, reason string, approve bool) (SuspenseItem, error) {
	reason, err := checkStaff(actor, reason)
	if err != nil {
		return SuspenseItem{}, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return SuspenseItem{}, fmt.Errorf("%w: suspense item id", ErrBadRequest)
	}
	to, action := SuspenseRejected, ActionSuspenseRejected
	if approve {
		to, action = SuspenseApproved, ActionSuspenseApproved
	}
	var out SuspenseItem
	err = db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: actor}, func(tx pgx.Tx) error {
		it, err := s.item(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if it.ProposedBy == actor {
			return ErrSelfApproval
		}
		if it.Status != SuspenseProposed {
			// A retried approval by the same checker is not an error.
			if approve && it.DecidedBy == actor && (it.Status == SuspenseApproved || it.Status == SuspensePosted) {
				out = it
				return nil
			}
			return fmt.Errorf("%w: suspense item is %s", ErrTransition, it.Status)
		}
		var bs string
		if err := tx.QueryRow(ctx, `SELECT status::text FROM recon.breaks WHERE id = $1 FOR SHARE`, it.BreakID).Scan(&bs); err != nil {
			return err
		}
		if approve && bs != StatusOpen && bs != StatusExplained {
			return fmt.Errorf("%w: break is %s", ErrTransition, bs)
		}
		if _, err := tx.Exec(ctx, `UPDATE recon.suspense_items SET status = $2::recon.suspense_status, decided_by = $3,
			decided_at = now(), decision_reason = $4 WHERE id = $1`, id, to, actor, reason); err != nil {
			return err
		}
		it.Status, it.DecidedBy, it.DecisionReason = to, actor, reason
		out = it
		return auditRec.Record(ctx, tx, action, subject(it.BusinessDate, it.ID), map[string]any{
			"break_id": it.BreakID, "amount_minor": it.AmountMinor, "currency": it.Currency, "proposed_by": it.ProposedBy,
			"reason": reason, "from_status": SuspenseProposed})
	})
	return out, err
}

// Approve approves a proposal as the checker and posts it to the ledger.
// Retrying, by the same checker, posts nothing twice.
func (s *Suspense) Approve(ctx context.Context, id, actor, reason string) (SuspenseItem, error) {
	it, err := s.decide(ctx, id, actor, reason, true)
	if err != nil {
		return it, err
	}
	return s.Post(ctx, it.ID)
}

// Reject rejects a proposal as the checker. Nothing is posted.
func (s *Suspense) Reject(ctx context.Context, id, actor, reason string) (SuspenseItem, error) {
	return s.decide(ctx, id, actor, reason, false)
}

func (s *Suspense) ledgerCtx(ctx context.Context, actor string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", actor)
}

// Post posts an approved item to the ledger under its PostKey and marks it
// posted. A posted item is returned as is. The ledger answers a repeated key
// with the original transaction, so a crash between the ledger and recon's
// database, or two callers at once, posts once.
func (s *Suspense) Post(ctx context.Context, id string) (SuspenseItem, error) {
	it, err := s.item(ctx, s.Pool, id, false)
	if err != nil || it.Status != SuspenseApproved {
		if err == nil && it.Status != SuspensePosted && it.Status != SuspenseCleared {
			err = fmt.Errorf("%w: suspense item is %s", ErrTransition, it.Status)
		}
		return it, err
	}
	amt, settle, susp := it.AmountMinor, ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, ledgerv1.EntrySide_ENTRY_SIDE_CREDIT
	if amt < 0 {
		amt, settle, susp = -amt, susp, settle
	}
	tx, err := s.Ledger.Post(s.ledgerCtx(ctx, it.DecidedBy), &ledgerv1.PostRequest{
		IdempotencyKey: it.PostKey(), Code: SuspenseCode, ExternalRef: it.BreakID,
		Description: "Reconciliation break " + it.BusinessDate.Format(time.DateOnly) + " to suspense",
		Entries: []*ledgerv1.Entry{
			{AccountId: s.SettlementAccountID, Side: settle, AmountMinor: amt, Currency: it.Currency},
			{AccountId: s.SuspenseAccountID, Side: susp, AmountMinor: amt, Currency: it.Currency},
		},
	})
	if err != nil {
		return it, fmt.Errorf("recon: ledger post of suspense item %s: %w", it.ID, err)
	}
	err = db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: it.DecidedBy}, func(dtx pgx.Tx) error {
		ct, err := dtx.Exec(ctx, `UPDATE recon.suspense_items SET status = 'posted', ledger_txn_id = $2, posted_at = now()
			WHERE id = $1 AND status = 'approved'`, it.ID, tx.GetId())
		if err != nil || ct.RowsAffected() == 0 {
			return err // posted by a concurrent caller: same key, same transaction
		}
		return auditRec.Record(ctx, dtx, ActionSuspensePosted, subject(it.BusinessDate, it.ID), map[string]any{
			"break_id": it.BreakID, "amount_minor": it.AmountMinor, "currency": it.Currency, "ledger_txn_id": tx.GetId(),
			"replayed": tx.GetReplayed()})
	})
	if err != nil {
		return it, err
	}
	s.log().InfoContext(ctx, "suspense posted", "suspense_item_id", it.ID, "break_id", it.BreakID,
		"amount_minor", it.AmountMinor, "currency", it.Currency, "ledger_txn_id", tx.GetId())
	return s.item(ctx, s.Pool, id, false)
}

// Close ends a live item whose break is resolved or cleared: a proposal is
// withdrawn; an approved item is posted first; a posted item is reversed in
// the ledger under its ClearKey and marked cleared. Safe to repeat. actor is
// who closes it: the staff user who resolved the break, or system:recon.
func (s *Suspense) Close(ctx context.Context, id, actor string) (SuspenseItem, error) {
	if !actorOK(actor) {
		return SuspenseItem{}, fmt.Errorf("%w: actor must be user:<staff id> or %s", ErrBadRequest, Actor)
	}
	it, err := s.item(ctx, s.Pool, id, false)
	if err != nil {
		return it, err
	}
	if it.BreakStatus != StatusResolved && it.BreakStatus != StatusCleared {
		return it, fmt.Errorf("%w: break is %s; a suspense item clears when its break is resolved or cleared", ErrTransition, it.BreakStatus)
	}
	reason := "break " + it.BreakStatus
	switch it.Status {
	case SuspenseProposed:
		err := db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: actor}, func(tx pgx.Tx) error {
			ct, err := tx.Exec(ctx, `UPDATE recon.suspense_items SET status = 'withdrawn', closed_by = $2, closed_at = now(),
				closed_reason = $3 WHERE id = $1 AND status = 'proposed'`, it.ID, actor, reason)
			if err != nil || ct.RowsAffected() == 0 {
				return err
			}
			return auditRec.Record(ctx, tx, ActionSuspenseWithdrawn, subject(it.BusinessDate, it.ID),
				map[string]any{"break_id": it.BreakID, "reason": reason})
		})
		if err != nil {
			return it, err
		}
		return s.item(ctx, s.Pool, id, false)
	case SuspenseApproved:
		if it, err = s.Post(ctx, id); err != nil {
			return it, err
		}
	case SuspensePosted:
	default:
		return it, nil // rejected, withdrawn or cleared: nothing to do
	}
	tx, err := s.Ledger.Reverse(s.ledgerCtx(ctx, actor), &ledgerv1.ReverseRequest{
		IdempotencyKey: it.ClearKey(), Code: SuspenseCode, ReversesId: it.LedgerTxnID, ExternalRef: it.BreakID,
		Description: "Reconciliation break " + it.BusinessDate.Format(time.DateOnly) + " suspense cleared",
	})
	if err != nil {
		return it, fmt.Errorf("recon: ledger reversal of suspense item %s: %w", it.ID, err)
	}
	err = db.WithIdentity(ctx, s.Pool, db.Identity{Service: Service, Actor: actor}, func(dtx pgx.Tx) error {
		ct, err := dtx.Exec(ctx, `UPDATE recon.suspense_items SET status = 'cleared', reversal_txn_id = $2, closed_by = $3,
			closed_at = now(), closed_reason = $4 WHERE id = $1 AND status = 'posted'`, it.ID, tx.GetId(), actor, reason)
		if err != nil || ct.RowsAffected() == 0 {
			return err
		}
		return auditRec.Record(ctx, dtx, ActionSuspenseCleared, subject(it.BusinessDate, it.ID), map[string]any{
			"break_id": it.BreakID, "amount_minor": it.AmountMinor, "currency": it.Currency, "reversal_txn_id": tx.GetId(),
			"reason": reason, "replayed": tx.GetReplayed()})
	})
	if err != nil {
		return it, err
	}
	s.log().InfoContext(ctx, "suspense cleared", "suspense_item_id", it.ID, "break_id", it.BreakID,
		"reversal_txn_id", tx.GetId())
	return s.item(ctx, s.Pool, id, false)
}

// CloseBreak closes the live item of a break, if it has one (after staff
// resolve it). Returns ErrNotFound when it has none.
func (s *Suspense) CloseBreak(ctx context.Context, breakID, actor string) (SuspenseItem, error) {
	if _, err := uuid.Parse(breakID); err != nil {
		return SuspenseItem{}, fmt.Errorf("%w: break id", ErrBadRequest)
	}
	var id string
	err := s.Pool.QueryRow(ctx, `SELECT id::text FROM recon.suspense_items WHERE break_id = $1
		AND status IN ('proposed', 'approved', 'posted')`, breakID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return SuspenseItem{}, ErrNotFound
	}
	if err != nil {
		return SuspenseItem{}, err
	}
	return s.Close(ctx, id, actor)
}

// Sync is the step after a date's reconciliation: propose the date's new
// breaks, post approved items not yet posted (any date: a crash or a ledger
// outage after approval), and close live items whose breaks were resolved
// or cleared (any date). Safe to repeat.
func (s *Suspense) Sync(ctx context.Context, date time.Time) (SyncResult, error) {
	var res SyncResult
	n, err := s.ProposeDate(ctx, date)
	res.Proposed = n
	if err != nil {
		return res, err
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT i.id::text, i.status::text, b.status::text FROM recon.suspense_items i JOIN recon.breaks b ON b.id = i.break_id
		WHERE i.status = 'approved' OR (i.status IN ('proposed', 'posted') AND b.status IN ('resolved', 'cleared'))
		ORDER BY i.business_date, i.id`)
	if err != nil {
		return res, err
	}
	type todo struct{ id, status, breakStatus string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (todo, error) {
		var t todo
		return t, r.Scan(&t.id, &t.status, &t.breakStatus)
	})
	if err != nil {
		return res, err
	}
	for _, t := range list {
		closing := t.breakStatus == StatusResolved || t.breakStatus == StatusCleared
		if !closing {
			if _, err := s.Post(ctx, t.id); err != nil {
				return res, err
			}
			res.Posted++
			continue
		}
		it, err := s.Close(ctx, t.id, Actor)
		if err != nil {
			return res, err
		}
		if t.status == SuspenseApproved {
			res.Posted++
		}
		if it.Status == SuspenseWithdrawn {
			res.Withdrawn++
		} else {
			res.Cleared++
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Ageing
// ---------------------------------------------------------------------------

// AgeBuckets are the ageing buckets, in days since the break's business date.
var AgeBuckets = []string{"0-1", "2-7", "8-30", "31-90", "90+"}

// AgeBucket names the bucket of an age in days.
func AgeBucket(days int) string {
	switch {
	case days <= 1:
		return "0-1"
	case days <= 7:
		return "2-7"
	case days <= 30:
		return "8-30"
	case days <= 90:
		return "31-90"
	}
	return "90+"
}

// AgedItem is a live suspense item with its age.
type AgedItem struct {
	ID           string `json:"id"`
	BreakID      string `json:"break_id"`
	BreakType    string `json:"break_type"`
	BusinessDate string `json:"business_date"`
	Status       string `json:"status"`
	Currency     string `json:"currency"`
	AmountMinor  int64  `json:"amount_minor"`
	AgeDays      int    `json:"age_days"`
	Bucket       string `json:"bucket"`
	Overdue      bool   `json:"overdue"`
}

// BucketTotal sums one bucket in one currency.
type BucketTotal struct {
	Items    int   `json:"items"`
	NetMinor int64 `json:"net_minor"`
	// GrossMinor sums absolute amounts: a +100 and a -100 item still need
	// two explanations.
	GrossMinor int64 `json:"gross_minor"`
}

// AgeingReport is live suspense by age. Overdue items are older than
// FlagAfterDays.
type AgeingReport struct {
	AsOf          string                            `json:"as_of"`
	FlagAfterDays int                               `json:"flag_after_days"`
	Buckets       map[string]map[string]BucketTotal `json:"buckets"` // currency -> bucket
	Overdue       int                               `json:"overdue"`
	Items         []AgedItem                        `json:"items"`
}

// Age builds the ageing report of live items as of a date. Pure.
func Age(items []SuspenseItem, asOf time.Time, flagAfterDays int) AgeingReport {
	asOf = civil(asOf)
	rep := AgeingReport{AsOf: asOf.Format(time.DateOnly), FlagAfterDays: flagAfterDays,
		Buckets: map[string]map[string]BucketTotal{}, Items: []AgedItem{}}
	for _, it := range items {
		if it.Status != SuspenseProposed && it.Status != SuspenseApproved && it.Status != SuspensePosted {
			continue
		}
		days := int(asOf.Sub(civil(it.BusinessDate)).Hours() / 24)
		if days < 0 {
			days = 0
		}
		a := AgedItem{ID: it.ID, BreakID: it.BreakID, BreakType: it.BreakType, BusinessDate: it.BusinessDate.Format(time.DateOnly),
			Status: it.Status, Currency: it.Currency, AmountMinor: it.AmountMinor, AgeDays: days, Bucket: AgeBucket(days),
			Overdue: days > flagAfterDays}
		if a.Overdue {
			rep.Overdue++
		}
		if rep.Buckets[a.Currency] == nil {
			rep.Buckets[a.Currency] = map[string]BucketTotal{}
		}
		t := rep.Buckets[a.Currency][a.Bucket]
		t.Items++
		t.NetMinor += a.AmountMinor
		if a.AmountMinor < 0 {
			t.GrossMinor -= a.AmountMinor
		} else {
			t.GrossMinor += a.AmountMinor
		}
		rep.Buckets[a.Currency][a.Bucket] = t
		rep.Items = append(rep.Items, a)
	}
	return rep
}

// Ageing reads the live items and ages them.
func (s *Suspense) Ageing(ctx context.Context, asOf time.Time, flagAfterDays int) (AgeingReport, error) {
	items, err := s.Items(ctx, false)
	if err != nil {
		return AgeingReport{}, err
	}
	return Age(items, asOf, flagAfterDays), nil
}
