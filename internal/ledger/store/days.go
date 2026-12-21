package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The calls below use objects from migration 00003 (close_business_date,
// cancel_account_change, account_change_cancellations, expires_at). sqlc
// reads only 00001 (sqlc.yaml), so they are written out here rather than in
// queries/*.sql.

// runTx is run for hand-written SQL: the same identity-carrying transaction
// and error mapping, with the raw transaction.
func (s *Store) runTx(ctx context.Context, id db.Identity, fn func(tx pgx.Tx) error) error {
	return mapErr(db.WithIdentity(ctx, s.pool, id, fn))
}

// BusinessDay is one business day with its seal and expired-hold count.
type BusinessDay = sqlcgen.GetBusinessDayRow

// GetBusinessDay returns the business day with this date, or the open day
// when date is nil. ErrNotFound if the ledger never opened that date.
func (s *Store) GetBusinessDay(ctx context.Context, id db.Identity, date *time.Time) (BusinessDay, error) {
	var out BusinessDay
	arg := pgtype.Date{}
	if date != nil {
		arg = pgtype.Date{Time: *date, Valid: true}
	}
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.GetBusinessDay(ctx, arg)
		return err
	})
	return out, err
}

// CloseBusinessDate closes day in tx if it is the open day, through
// ledger.close_business_date(), which decides under the exclusive
// business-day lock. It reports whether this call closed it: false means day
// was already closed. A day after the open day is refused (ML018) and one
// that was never opened too (ML019), so it never closes any other day. The
// day-close worker and CloseBusinessDay both use it. When it closes the day
// it writes BusinessDayClosed to the outbox in tx.
func CloseBusinessDate(ctx context.Context, tx pgx.Tx, day time.Time) (bool, error) {
	var closed bool
	err := tx.QueryRow(ctx, `SELECT ledger.close_business_date($1)`,
		pgtype.Date{Time: day, Valid: true}).Scan(&closed)
	if err != nil || !closed {
		return closed, err
	}
	return true, businessDayClosed(ctx, tx, day)
}

// CloseBusinessDay is CloseBusinessDate in its own transaction as id, with
// the database's refusals mapped to API statuses.
func (s *Store) CloseBusinessDay(ctx context.Context, id db.Identity, day time.Time) (bool, error) {
	var closed bool
	err := s.runTx(ctx, id, func(tx pgx.Tx) (err error) {
		closed, err = CloseBusinessDate(ctx, tx, day)
		return err
	})
	return closed, err
}

// AccountFilter narrows ListAccounts. Zero values mean no filter.
type AccountFilter struct {
	Class         sqlcgen.NullLedgerAccountClass
	ActiveThrough pgtype.Date
}

// AccountsPage is one page of ListAccounts.
type AccountsPage struct {
	Items []sqlcgen.ListAccountsRow
	// NextAfter is the cursor for the next page; uuid.Nil on the last page.
	NextAfter uuid.UUID
}

// ListAccounts returns up to limit accounts in id order after the id after
// (uuid.Nil for the first page).
func (s *Store) ListAccounts(ctx context.Context, id db.Identity, f AccountFilter, after uuid.UUID, limit int32) (AccountsPage, error) {
	var page AccountsPage
	err := s.run(ctx, id, func(q *sqlcgen.Queries) error {
		rows, err := q.ListAccounts(ctx, sqlcgen.ListAccountsParams{
			AfterID: after, AccountClass: f.Class, ActiveThrough: f.ActiveThrough, PageLimit: limit + 1,
		})
		if err != nil {
			return err
		}
		if int32(len(rows)) > limit { //nolint:gosec // len is bounded by limit+1
			rows = rows[:limit]
			page.NextAfter = rows[len(rows)-1].ID
		}
		page.Items = rows
		return nil
	})
	return page, err
}

// AccountChange is a change request with its approval, cancellation and
// expiry.
type AccountChange struct {
	sqlcgen.GetAccountChangeRow
	ExpiresAt        time.Time
	Expired          bool // expires_at has passed by the database clock
	CancelledService pgtype.Text
	CancelledBy      pgtype.Text
	CancelledAt      pgtype.Timestamptz
	CancelReason     pgtype.Text
}

// GetAccountChange returns a change request with its approval, cancellation
// and expiry, or ErrNotFound.
func (s *Store) GetAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID) (AccountChange, error) {
	var out AccountChange
	err := s.runTx(ctx, id, func(tx pgx.Tx) (err error) {
		if out.GetAccountChangeRow, err = sqlcgen.New(tx).GetAccountChange(ctx, requestID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT r.expires_at, r.expires_at <= ledger.clock_now(),
			       c.cancelled_service, c.cancelled_by, c.cancelled_at, c.reason
			FROM ledger.account_change_requests r
			LEFT JOIN ledger.account_change_cancellations c ON c.request_id = r.id
			WHERE r.id = $1`, requestID).
			Scan(&out.ExpiresAt, &out.Expired, &out.CancelledService, &out.CancelledBy, &out.CancelledAt, &out.CancelReason)
	})
	return out, err
}

// CancelAccountChange cancels a waiting change so that it can never be
// approved. Only the requesting service may (ML022). It reports whether this
// call cancelled it: false means it was cancelled already.
func (s *Store) CancelAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID, reason string) (bool, error) {
	var cancelled bool
	err := s.runTx(ctx, id, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT ledger.cancel_account_change($1, $2)`, requestID, reason).Scan(&cancelled)
	})
	return cancelled, err
}
