// Package store is the ledger's data access. Every method runs in one
// transaction that carries the caller's identity (db.WithIdentity), follows
// the schema's write sequence, and turns Postgres errors into the API's
// statuses (ledgererr). It holds no business rules: the service (P1.6)
// decides what to post, and the database enforces the invariants.
//
// The queries live in queries/*.sql and are compiled by sqlc into sqlcgen.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// ErrIdempotencyKeyExists is returned by Post when the (service, key) pair is
// already recorded, including when a concurrent request won the race. The
// caller reads the stored transaction with GetTransactionByKey and compares
// request hashes: equal means a replay, different means IDEMPOTENCY_KEY_REUSED.
var ErrIdempotencyKeyExists = errors.New("store: idempotency key already used")

// ErrNotFound is returned when a single-row lookup finds nothing.
var ErrNotFound = errors.New("store: not found")

const idempotencyConstraint = "idempotency_per_service"

// Store reads and writes the ledger database as the app role.
type Store struct {
	pool *pgxpool.Pool
}

// New returns a Store over a pool connected as a member of mizan_ledger_app.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// run executes fn in an identity-carrying transaction and maps Postgres
// errors. Errors that are already plain Go errors pass through unchanged.
func (s *Store) run(ctx context.Context, id db.Identity, fn func(q *sqlcgen.Queries) error) error {
	err := db.WithIdentity(ctx, s.pool, id, func(tx pgx.Tx) error {
		return fn(sqlcgen.New(tx))
	})
	return mapErr(err)
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	pe, ok := db.AsPgError(err)
	if !ok {
		return err
	}
	if pe.Constraint == idempotencyConstraint && pe.Code == "23505" {
		return ErrIdempotencyKeyExists
	}
	return ledgererr.FromPg(pe)
}

// OpenAccountParams are the columns the app role may insert. Status and
// balances start at their defaults.
type OpenAccountParams = sqlcgen.OpenAccountParams

// OpenAccount creates an account and returns its id.
func (s *Store) OpenAccount(ctx context.Context, id db.Identity, p OpenAccountParams) (uuid.UUID, error) {
	var out uuid.UUID
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.OpenAccount(ctx, p)
		return err
	})
	return out, err
}

// GetAccount returns an account with its balances, or ErrNotFound.
func (s *Store) GetAccount(ctx context.Context, id db.Identity, accountID uuid.UUID) (sqlcgen.GetAccountRow, error) {
	var out sqlcgen.GetAccountRow
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.GetAccount(ctx, accountID)
		return err
	})
	return out, err
}

// GetAccountByCode returns the id of the account with code, or ErrNotFound.
func (s *Store) GetAccountByCode(ctx context.Context, id db.Identity, code string) (uuid.UUID, error) {
	var out uuid.UUID
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.GetAccountByCode(ctx, code)
		return err
	})
	return out, err
}

// ListAccountsByCustomer lists a customer's accounts with balances.
func (s *Store) ListAccountsByCustomer(ctx context.Context, id db.Identity, customerID uuid.UUID) ([]sqlcgen.ListAccountsByCustomerRow, error) {
	var out []sqlcgen.ListAccountsByCustomerRow
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.ListAccountsByCustomer(ctx, pgUUID(customerID))
		return err
	})
	return out, err
}

// GetAccountsByIDs returns existence, currency and status for the accounts a
// posting will touch. Missing ids are simply absent from the result.
func (s *Store) GetAccountsByIDs(ctx context.Context, id db.Identity, ids []uuid.UUID) ([]sqlcgen.GetAccountsByIDsRow, error) {
	var out []sqlcgen.GetAccountsByIDsRow
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.GetAccountsByIDs(ctx, ids)
		return err
	})
	return out, err
}

// EntriesPage is one page of an account's entries, newest first.
type EntriesPage struct {
	Items []sqlcgen.ListAccountEntriesRow
	// NextBefore is the cursor for the next page (pass as before); zero on
	// the last page.
	NextBefore int64
}

// ListEntries returns up to limit entries of an account, newest first.
// before is 0 for the first page, then EntriesPage.NextBefore.
func (s *Store) ListEntries(ctx context.Context, id db.Identity, accountID uuid.UUID, before int64, limit int32) (EntriesPage, error) {
	var page EntriesPage
	err := s.run(ctx, id, func(q *sqlcgen.Queries) error {
		// One extra row tells whether another page exists.
		rows, err := q.ListAccountEntries(ctx, sqlcgen.ListAccountEntriesParams{
			AccountID: accountID, BeforeID: before, PageLimit: limit + 1,
		})
		if err != nil {
			return err
		}
		if int32(len(rows)) > limit { //nolint:gosec // len is bounded by limit+1
			rows = rows[:limit]
			page.NextBefore = rows[len(rows)-1].EntryID
		}
		page.Items = rows
		return nil
	})
	return page, err
}

// Leg is one entry to insert.
type Leg = sqlcgen.InsertEntryParams

// Event is one outbox row to insert with the transaction.
type Event = sqlcgen.InsertOutboxEventParams

// PostParams describe one transaction to record.
type PostParams struct {
	Txn sqlcgen.InsertTransactionParams
	// Legs of the transaction. Empty for a void.
	Legs []Leg
	// Events go to the outbox in the same database transaction.
	Events []Event
}

// Posted is what the database set on the new transaction.
type Posted = sqlcgen.InsertTransactionRow

// Post records a transaction in the order the schema requires: lock the
// accounts, insert the transaction, insert its entries, queue its events.
// The balance, status and funds rules fire as the rows go in and at commit;
// their errors come back as ledgererr statuses. A used idempotency key
// returns ErrIdempotencyKeyExists.
func (s *Store) Post(ctx context.Context, id db.Identity, p PostParams) (Posted, error) {
	var out Posted
	err := s.run(ctx, id, func(q *sqlcgen.Queries) error {
		ids := make([]uuid.UUID, 0, len(p.Legs))
		for _, l := range p.Legs {
			ids = append(ids, l.AccountID)
		}
		if err := q.LockAccounts(ctx, sqlcgen.LockAccountsParams{Ids: ids, PendingID: p.Txn.PendingID}); err != nil {
			return fmt.Errorf("lock accounts: %w", err)
		}
		var err error
		if out, err = q.InsertTransaction(ctx, p.Txn); err != nil {
			return err
		}
		for _, l := range p.Legs {
			l.TransactionID = p.Txn.ID
			if err := q.InsertEntry(ctx, l); err != nil {
				return err
			}
		}
		for _, e := range p.Events {
			if err := q.InsertOutboxEvent(ctx, e); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Transaction is a transaction header with its entries.
type Transaction struct {
	sqlcgen.GetTransactionRow
	Entries []sqlcgen.ListTransactionEntriesRow
}

// GetTransaction returns a transaction and its entries, or ErrNotFound.
func (s *Store) GetTransaction(ctx context.Context, id db.Identity, txnID uuid.UUID) (Transaction, error) {
	var out Transaction
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		if out.GetTransactionRow, err = q.GetTransaction(ctx, txnID); err != nil {
			return err
		}
		out.Entries, err = q.ListTransactionEntries(ctx, txnID)
		return err
	})
	return out, err
}

// GetTransactionByKey is the replay lookup: the transaction a service already
// recorded under key, with its request hash and entries, or ErrNotFound.
func (s *Store) GetTransactionByKey(ctx context.Context, id db.Identity, service, key string) (Transaction, error) {
	var out Transaction
	err := s.run(ctx, id, func(q *sqlcgen.Queries) error {
		row, err := q.GetTransactionByKey(ctx, sqlcgen.GetTransactionByKeyParams{
			InitiatedService: service, IdempotencyKey: key,
		})
		if err != nil {
			return err
		}
		out.GetTransactionRow = sqlcgen.GetTransactionRow(row)
		out.Entries, err = q.ListTransactionEntries(ctx, row.ID)
		return err
	})
	return out, err
}

// Hold is a hold, how it was resolved (zero ResolutionID while open) and the
// legs it holds.
type Hold struct {
	sqlcgen.GetHoldRow
	Entries []sqlcgen.ListTransactionEntriesRow
}

// GetHold returns a pending transaction with its resolution and entries, for
// settling or voiding. It returns ErrNotFound if txnID does not exist; the
// caller checks Kind and the resolution.
func (s *Store) GetHold(ctx context.Context, id db.Identity, txnID uuid.UUID) (Hold, error) {
	var out Hold
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		if out.GetHoldRow, err = q.GetHold(ctx, txnID); err != nil {
			return err
		}
		out.Entries, err = q.ListTransactionEntries(ctx, txnID)
		return err
	})
	return out, err
}

// ChangeParams describe an account change. Nil fields are left alone.
type ChangeParams = sqlcgen.RequestAccountChangeParams

// RequestAccountChange files a change. A change that only restricts the
// account takes effect at once; anything else waits for ApproveAccountChange.
func (s *Store) RequestAccountChange(ctx context.Context, id db.Identity, p ChangeParams) (uuid.UUID, error) {
	var out uuid.UUID
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.RequestAccountChange(ctx, p)
		return err
	})
	return out, err
}

// ApproveAccountChange approves and applies a waiting change. The approver
// must differ from the requester (enforced by the database).
func (s *Store) ApproveAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID) error {
	return s.run(ctx, id, func(q *sqlcgen.Queries) error {
		return q.ApproveAccountChange(ctx, requestID)
	})
}

// GetAccountChange returns a change request with its approval, or ErrNotFound.
func (s *Store) GetAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID) (sqlcgen.GetAccountChangeRow, error) {
	var out sqlcgen.GetAccountChangeRow
	err := s.run(ctx, id, func(q *sqlcgen.Queries) (err error) {
		out, err = q.GetAccountChange(ctx, requestID)
		return err
	})
	return out, err
}

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }
