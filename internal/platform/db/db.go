// Package db opens the Postgres pool and runs write transactions with the
// caller's identity attached.
//
// The ledger schema refuses any write that does not say which service and
// which actor is writing (SQLSTATE ML017). WithIdentity is the one way
// services start a transaction, so that cannot be forgotten.
package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config describes the pool to open.
type Config struct {
	DSN      string
	MaxConns int32 // 0 keeps the pgx default

	// AllowInsecureForTests permits a DSN without sslmode=verify-full.
	// ADR-007 requires TLS to Postgres; only tests against a throwaway
	// local container may set this.
	AllowInsecureForTests bool
}

// Open builds a pool and verifies the database answers.
func Open(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		// Do not wrap: the DSN holds a password.
		return nil, errors.New("db: invalid database DSN")
	}
	if !cfg.AllowInsecureForTests && !verifiesServer(pc.ConnConfig) {
		return nil, errors.New("db: DSN must use sslmode=verify-full (ADR-007)")
	}
	if cfg.MaxConns > 0 {
		pc.MaxConns = cfg.MaxConns
	}
	configurePool(pc)
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("db: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	return pool, nil
}

// sqlstateQueryCanceled is Postgres's query_canceled.
const sqlstateQueryCanceled = "57014"

// Cancellation timings: see configurePool.
const (
	cancelRequestDelay = 100 * time.Millisecond
	cancelDeadline     = 3 * time.Second
)

// configurePool sets how connections behave when a caller gives up.
//
// pgx's default reaction to a cancelled context is to break the
// connection: it sets a past deadline on the socket, marks the connection
// closed and cleans up in the background, where it first opens a new TCP
// connection to send Postgres a cancel request and only then closes the old
// socket. Until that socket closes Postgres still sees a live client, so a
// transaction that was between statements stays open, "idle in
// transaction", holding every row lock it took, and every other posting to
// those accounts queues behind it. The pool then also has to open a new
// connection to replace the broken one. When opening connections is slow
// (through Docker Desktop's port forwarding it intermittently took 15 s or
// more; a busy or failing-over server can do the same), one cancelled call
// stalled the whole ledger and the pool ran out of usable connections
// (issue #85). Clients cancel routinely (timeouts, retries), so:
//
//   - A cancelled statement is given cancelRequestDelay to finish on its
//     own; most do, and the connection stays usable (the transaction then
//     rolls back on it as usual). Only a statement still running after that
//     gets a cancel request, and it then has until cancelDeadline to stop;
//     only after that is the connection broken.
//   - When a broken connection is destroyed, its socket is closed at once,
//     so Postgres sees the client go away and rolls the transaction back,
//     releasing its locks, whether or not a cancel request ever gets
//     through. A healthy connection being retired still closes normally.
func configurePool(pc *pgxpool.Config) {
	pc.ConnConfig.BuildContextWatcherHandler = func(c *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:               c,
			CancelRequestDelay: cancelRequestDelay,
			DeadlineDelay:      cancelDeadline,
		}
	}
	pc.BeforeClose = func(c *pgx.Conn) {
		if c.IsClosed() {
			_ = c.PgConn().Conn().Close()
		}
	}
}

// verifiesServer reports whether the parsed connection checks the server
// certificate and hostname, and never falls back to plaintext. That is what
// sslmode=verify-full produces. Checking the result rather than the DSN text
// also covers the PGSSLMODE environment variable and keyword-style DSNs.
func verifiesServer(c *pgx.ConnConfig) bool {
	return c.TLSConfig != nil && !c.TLSConfig.InsecureSkipVerify && c.TLSConfig.ServerName != "" && len(c.Fallbacks) == 0
}

// Identity says who is writing. Both fields are required.
type Identity struct {
	Service string // the calling service, from its mTLS certificate
	Actor   string // e.g. "customer:8812", from the verified token
}

// Validate rejects an empty identity before a transaction is opened.
func (i Identity) Validate() error {
	if strings.TrimSpace(i.Service) == "" {
		return errors.New("db: identity service is empty")
	}
	if strings.TrimSpace(i.Actor) == "" {
		return errors.New("db: identity actor is empty")
	}
	return nil
}

// WithIdentity runs fn in a transaction that carries id. The settings are
// transaction-local, so they vanish at commit or rollback and can never leak
// to the next user of the pooled connection. fn's error rolls back;
// otherwise the transaction commits. If ctx ends while a statement runs, the
// error wraps ctx's error.
func WithIdentity(ctx context.Context, pool *pgxpool.Pool, id Identity, fn func(pgx.Tx) error) (err error) {
	if err := id.Validate(); err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("db: begin: %w", err)
	}
	defer func() {
		if err != nil {
			// Roll back on a fresh context: ctx may be why we are failing.
			_ = tx.Rollback(context.WithoutCancel(ctx))
			// A statement stopped by the cancel request configurePool
			// sends fails with Postgres's query_canceled, not with a
			// context error. Report why, so the caller sees a cancelled
			// call rather than a database failure.
			if pe, ok := AsPgError(err); ok && pe.Code == sqlstateQueryCanceled && ctx.Err() != nil {
				err = fmt.Errorf("db: %w: %s", ctx.Err(), pe.Message)
			}
		}
	}()

	// Parameterised: values never go into SQL text. set_config(..., true)
	// is the parameter-friendly form of SET LOCAL.
	if _, err = tx.Exec(ctx,
		`SELECT set_config('mizan.service', $1, true), set_config('mizan.actor', $2, true)`,
		id.Service, id.Actor); err != nil {
		return fmt.Errorf("db: set identity: %w", err)
	}
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("db: commit: %w", err)
	}
	return nil
}

// PgError is the part of a Postgres error that callers map to domain errors.
type PgError struct {
	Code       string // SQLSTATE, e.g. "23505" or "ML003"
	Constraint string // constraint name, empty if none
	Message    string
}

// AsPgError extracts the SQLSTATE and constraint from err, if it came from
// Postgres. It looks through wrapping.
func AsPgError(err error) (PgError, bool) {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return PgError{}, false
	}
	return PgError{Code: pe.Code, Constraint: pe.ConstraintName, Message: pe.Message}, true
}
