// Package service is the ledger's gRPC API (proto/mizan/ledger/v1,
// docs/design/ledger-api.md). It validates requests, works out what to
// record, and hands the write to the store; the database enforces the
// ledger's rules, and their errors come back as the statuses the contract
// lists. Money-moving calls are idempotent per (calling service, key).
package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Store is the part of *store.Store the service uses.
type Store interface {
	OpenAccount(ctx context.Context, id db.Identity, p store.OpenAccountParams) (uuid.UUID, error)
	GetAccount(ctx context.Context, id db.Identity, accountID uuid.UUID) (sqlcgen.GetAccountRow, error)
	GetAccountByCode(ctx context.Context, id db.Identity, code string) (uuid.UUID, error)
	GetAccountsByIDs(ctx context.Context, id db.Identity, ids []uuid.UUID) ([]sqlcgen.GetAccountsByIDsRow, error)
	ListEntries(ctx context.Context, id db.Identity, accountID uuid.UUID, before int64, limit int32) (store.EntriesPage, error)
	Post(ctx context.Context, id db.Identity, p store.PostParams) (store.Posted, error)
	GetTransaction(ctx context.Context, id db.Identity, txnID uuid.UUID) (store.Transaction, error)
	GetTransactionByKey(ctx context.Context, id db.Identity, service, key string) (store.Transaction, error)
	GetHold(ctx context.Context, id db.Identity, txnID uuid.UUID) (store.Hold, error)
	RequestAccountChange(ctx context.Context, id db.Identity, p store.ChangeParams) (uuid.UUID, error)
	ApproveAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID) error
	GetAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID) (store.AccountChange, error)
	CancelAccountChange(ctx context.Context, id db.Identity, requestID uuid.UUID, reason string) (bool, error)
	GetBusinessDay(ctx context.Context, id db.Identity, date *time.Time) (store.BusinessDay, error)
	CloseBusinessDay(ctx context.Context, id db.Identity, day time.Time) (bool, error)
	ListAccounts(ctx context.Context, id db.Identity, f store.AccountFilter, after uuid.UUID, limit int32) (store.AccountsPage, error)
}

var _ Store = (*store.Store)(nil)

// Service implements ledgerv1.LedgerServiceServer.
type Service struct {
	ledgerv1.UnimplementedLedgerServiceServer

	store    Store
	identity IdentityFromContext
	log      *slog.Logger
	now      func() time.Time
	newID    func() (uuid.UUID, error)
	seal     SealFunc
	// closeAhead lets CloseBusinessDay close a date after today in Asia/Dubai
	// (AllowCloseAhead).
	closeAhead bool
}

// New returns the ledger service over st, taking callers' identities from
// identity.
func New(st Store, identity IdentityFromContext, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{store: st, identity: identity, log: log, now: time.Now, newID: uuid.NewV7}
}

// id returns a new UUIDv7, which keeps inserts in index order.
func (s *Service) id() (uuid.UUID, error) {
	u, err := s.newID()
	if err != nil {
		s.log.Error("generate id", "error", err.Error())
		return uuid.Nil, errInternal()
	}
	return u, nil
}
