package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
)

// ExpireHolds voids holds whose expires_at has passed, through
// ledger.expire_holds(batch) (store.ExpireHolds, which also writes each
// void's HoldVoided event in the same transaction).
//
// Concurrency: the function picks a batch of unresolved expired holds, locks
// every non-hot account they touch in id order (the same order postings use),
// then inserts one void per hold, each in a subtransaction. A hold can be
// resolved only once (unique index one_resolution_per_pending), so when two
// runners, or a runner and a capture, race on a hold, the loser's insert
// waits for the winner's commit, fails with unique_violation and is skipped.
// The function counts only the voids it inserted, so the metric counts each
// hold once across all processes. A cancelled call rolls back whole.
type ExpireHolds struct {
	Every     time.Duration // tick interval, default 5s
	Batch     int           // holds per call, default 100
	MaxRounds int           // calls per tick while full batches come back, default 50
}

// Name implements Job.
func (ExpireHolds) Name() string { return "hold-expiry" }

// Interval implements Job.
func (j ExpireHolds) Interval() time.Duration { return orDuration(j.Every, 5*time.Second) }

// Tick implements Job. It calls expire_holds again while a call voided a
// full batch, so a backlog drains in one tick.
func (j ExpireHolds) Tick(ctx context.Context, env Env) error {
	batch := orInt(j.Batch, 100)
	for round := 0; round < orInt(j.MaxRounds, 50); round++ {
		var n int
		err := env.InTx(ctx, func(tx pgx.Tx) (err error) {
			n, err = store.ExpireHolds(ctx, tx, batch)
			return err
		})
		if err != nil {
			return fmt.Errorf("expire holds: %w", err)
		}
		env.Metrics.add(j.Name(), "holds_expired", int64(n))
		if n < batch || env.Stopping() {
			return nil
		}
	}
	return nil
}

// ApplyBalanceDeltas folds the queued balance changes of hot accounts into
// their stored counters, through ledger.apply_balance_deltas(batch), and
// reports the queue depth (ADR-006).
//
// Concurrency: the function takes advisory lock 7243003 with try-lock, so
// only one caller in the whole cluster applies deltas at a time; any other
// returns 0 at once, and this job then ends its tick. Claiming (DELETE) and
// applying (UPDATE) happen in one statement in one transaction, so a call
// that is cancelled or crashes rolls back with the deltas still queued.
// Reads stay exact meanwhile: ledger.account_balances adds the queued deltas.
type ApplyBalanceDeltas struct {
	Every     time.Duration // tick interval, default 1s
	Batch     int           // delta rows per call, default 1000
	MaxRounds int           // calls per tick while work comes back, default 50
}

// Name implements Job.
func (ApplyBalanceDeltas) Name() string { return "balance-deltas" }

// Interval implements Job.
func (j ApplyBalanceDeltas) Interval() time.Duration { return orDuration(j.Every, time.Second) }

// Tick implements Job. apply_balance_deltas returns the number of accounts
// it updated, not rows, and 0 both when the queue is empty and when another
// worker holds the lock, so the tick calls again until it gets 0.
func (j ApplyBalanceDeltas) Tick(ctx context.Context, env Env) error {
	batch := orInt(j.Batch, 1000)
	for round := 0; round < orInt(j.MaxRounds, 50); round++ {
		var n int
		err := env.InTx(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT ledger.apply_balance_deltas($1)`, batch).Scan(&n)
		})
		if err != nil {
			return fmt.Errorf("apply balance deltas: %w", err)
		}
		env.Metrics.add(j.Name(), "accounts_updated", int64(n))
		if n == 0 || env.Stopping() {
			break
		}
	}
	// The app role may SELECT every ledger table, balance_deltas included.
	var depth int64
	if err := env.Pool.QueryRow(ctx, `SELECT count(*) FROM ledger.balance_deltas`).Scan(&depth); err != nil {
		return fmt.Errorf("read balance delta queue depth: %w", err)
	}
	env.Metrics.set(j.Name(), "queue_depth", depth)
	return nil
}

func orInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func orDuration(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}
