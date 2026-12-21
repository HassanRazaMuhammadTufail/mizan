package eod

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGLedgerView reads what the orchestrator needs from the ledger database,
// over a pool logged in as a member of mizan_ledger_reader (read-only, every
// ledger table). It is the stand-in for ledger RPCs that do not exist yet
// (GetBusinessDay, ListAccounts; see docs/design/end-of-day.md). It writes
// nothing.
type PGLedgerView struct {
	Pool *pgxpool.Pool
}

// OpenBusinessDate implements LedgerView.
func (v PGLedgerView) OpenBusinessDate(ctx context.Context) (time.Time, error) {
	var d time.Time
	err := v.Pool.QueryRow(ctx, `SELECT business_date FROM ledger.business_days WHERE status = 'open'`).Scan(&d)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, errors.New("the ledger has no open business day")
	}
	return civil(d), err
}

// DayStatus implements LedgerView.
func (v PGLedgerView) DayStatus(ctx context.Context, date time.Time) (DayStatus, error) {
	var st DayStatus
	var closedAt *time.Time
	err := v.Pool.QueryRow(ctx, `
		SELECT d.status = 'closed', d.closed_at,
		       EXISTS (SELECT 1 FROM ledger.seal_signatures s WHERE s.business_date = d.business_date)
		FROM ledger.business_days d WHERE d.business_date = $1`, civil(date)).Scan(&st.Closed, &closedAt, &st.Sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Exists = true
	if closedAt != nil {
		st.ClosedAt = *closedAt
	}
	return st, nil
}

// ExpiredHolds implements LedgerView, with the condition expire_holds uses.
func (v PGLedgerView) ExpiredHolds(ctx context.Context, asOf time.Time) (int, error) {
	var n int
	err := v.Pool.QueryRow(ctx, `
		SELECT count(*) FROM ledger.transactions t
		WHERE t.kind = 'pending' AND t.expires_at <= $1
		  AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)`, asOf).Scan(&n)
	return n, err
}

// CustomerAccounts implements LedgerView.
func (v PGLedgerView) CustomerAccounts(ctx context.Context, through time.Time) ([]string, error) {
	rows, err := v.Pool.Query(ctx, `
		SELECT a.id::text FROM ledger.accounts a
		WHERE a.account_class = 'customer'
		  AND EXISTS (SELECT 1 FROM ledger.entries e WHERE e.account_id = a.id AND e.effective_date <= $1)
		ORDER BY a.id`, civil(through))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
