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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
// otherwise the transaction commits.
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
