// Package store is the cards service's access to its database: the sqlc
// queries over migrations/cards (cards, authorisations, messages, disputes),
// short write transactions, the per-authorisation lock that serialises
// every message about one authorisation (docs/design/card-processing.md),
// and the outbox (migration 00002, docs/design/events.md).
//
// The card_tokens table is not read here: internal/cards/tokens owns it.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Schema is the cards schema, the one its outbox lives in.
const Schema = "cards"

// Topic is where the cards service's events are published.
const Topic = "cards.events.v1"

// Identity is what card processing writes events as: the outbox records
// mizan.service as each event's producer.
var Identity = db.Identity{Service: "cards", Actor: "system:card-processing"}

// Emit writes one event to the outbox in the transaction it was handed
// with; the topic is filled in.
type Emit func(outbox.Event) error

// ErrNotFound means no row matched.
var ErrNotFound = errors.New("cards store: not found")

// Store wraps a pool of a mizan_cards_app login.
type Store struct {
	pool *pgxpool.Pool
	// Q runs single statements outside any transaction.
	Q *sqlcgen.Queries
}

// New returns a Store.
func New(pool *pgxpool.Pool) (*Store, error) {
	if pool == nil {
		return nil, errors.New("cards store: no pool")
	}
	return &Store{pool: pool, Q: sqlcgen.New(pool)}, nil
}

// Pool is the underlying pool, for readiness checks.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Tx runs fn in one transaction, committed if fn returns nil.
func (s *Store) Tx(ctx context.Context, fn func(q *sqlcgen.Queries) error) error {
	return Err(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return fn(sqlcgen.New(tx)) }))
}

// TxEvents runs fn in one transaction that carries Identity, committed if
// fn returns nil. Events fn emits commit or roll back with its writes.
func (s *Store) TxEvents(ctx context.Context, fn func(q *sqlcgen.Queries, emit Emit) error) error {
	return Err(db.WithIdentity(ctx, s.pool, Identity, func(tx pgx.Tx) error {
		return fn(sqlcgen.New(tx), func(ev outbox.Event) error {
			ev.Topic = Topic
			_, err := outbox.Write(ctx, tx, Schema, ev)
			return err
		})
	}))
}

// Lock takes a transaction-scoped advisory lock on key on a connection of
// its own and keeps it until release is called (or the connection dies with
// the process, which releases it too). Work done while holding it uses
// other connections, so its writes commit independently of the lock.
func (s *Store) Lock(ctx context.Context, key string) (release func(), err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, Err(err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, Err(err)
	}
	return func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }, nil
}

// Err maps "no rows" to ErrNotFound and reports a Postgres error by its
// SQLSTATE and constraint only: a Postgres message can quote a row.
func Err(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if pe, ok := db.AsPgError(err); ok {
		return fmt.Errorf("cards store: postgres %s %s", pe.Code, pe.Constraint)
	}
	return err
}
