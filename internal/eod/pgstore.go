package eod

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Service is the identity the orchestrator's operator commands write as.
const Service = "eod"

// PGStore is the run log in the eod database (migrations/eod), over a pool
// logged in as a member of mizan_eod_app.
//
// The lease is a conditional update of the date's eod.runs row: taken when
// free, held by the same owner, or expired, by the database's clock. Every step
// write first takes a share lock on the run row while checking the lease
// (in one transaction), so a takeover, which updates that row, waits for a
// write in flight and the stale holder's next write is refused.
type PGStore struct {
	Pool *pgxpool.Pool
}

var auditRec = func() audit.Recorder {
	r, err := audit.NewRecorder("eod")
	if err != nil {
		panic(err)
	}
	return r
}()

// Acquire implements Store.
func (p PGStore) Acquire(ctx context.Context, date time.Time, owner string, steps []string, ttl time.Duration) (bool, error) {
	if !ownerRE.MatchString(owner) {
		return false, fmt.Errorf("%w: owner %q", ErrBadRequest, owner)
	}
	got := false
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO eod.runs (business_date) VALUES ($1) ON CONFLICT DO NOTHING`, civil(date)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE eod.runs SET lease_owner = $2, lease_until = now() + $3 * interval '1 millisecond'
			WHERE business_date = $1 AND (lease_owner IS NULL OR lease_owner = $2 OR lease_until <= now())`,
			civil(date), owner, ttl.Milliseconds())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		got = true
		_, err = tx.Exec(ctx, `INSERT INTO eod.steps (business_date, step) SELECT $1, unnest($2::text[]) ON CONFLICT DO NOTHING`,
			civil(date), steps)
		return err
	})
	return got && err == nil, err
}

// Release implements Store.
func (p PGStore) Release(ctx context.Context, date time.Time, owner string) error {
	_, err := p.Pool.Exec(ctx, `
		UPDATE eod.runs SET lease_owner = NULL, lease_until = NULL,
		  completed_at = CASE WHEN NOT EXISTS (SELECT 1 FROM eod.steps s WHERE s.business_date = $1 AND s.state <> 'done')
		                      THEN coalesce(completed_at, now()) END
		WHERE business_date = $1 AND lease_owner = $2`, civil(date), owner)
	return err
}

// Steps implements Store.
func (p PGStore) Steps(ctx context.Context, date time.Time) ([]StepRecord, error) {
	rows, err := p.Pool.Query(ctx, `
		SELECT step, state::text, attempts, started_at, ended_at, last_error, permanent, outcome, manual
		FROM eod.steps WHERE business_date = $1 ORDER BY step`, civil(date))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (StepRecord, error) {
		var s StepRecord
		var state string
		var started, ended *time.Time
		err := r.Scan(&s.Step, &state, &s.Attempts, &started, &ended, &s.Error, &s.Permanent, &s.Outcome, &s.Manual)
		s.State = State(state)
		if started != nil {
			s.StartedAt = *started
		}
		if ended != nil {
			s.EndedAt = *ended
		}
		return s, err
	})
}

// leased runs update (which must touch exactly the step's row and may
// return attempts) after checking, under a share lock on the run, that owner
// holds a live lease.
func (p PGStore) leased(ctx context.Context, date time.Time, owner, step, update string, args ...any) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		var live bool
		err := tx.QueryRow(ctx, `
			SELECT lease_owner = $2 AND lease_until > now() FROM eod.runs WHERE business_date = $1 FOR SHARE`,
			civil(date), owner).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		all := append([]any{civil(date), step}, args...)
		err = tx.QueryRow(ctx, update+` WHERE business_date = $1 AND step = $2 RETURNING attempts`, all...).Scan(&n)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrUnknownStep, subject(date, step))
		}
		return err
	})
	return n, err
}

// Begin implements Store.
func (p PGStore) Begin(ctx context.Context, date time.Time, owner, step string) (int, error) {
	return p.leased(ctx, date, owner, step, `
		UPDATE eod.steps SET state = 'running', attempts = attempts + 1, started_at = now(), ended_at = NULL, permanent = false`)
}

// Retrying implements Store.
func (p PGStore) Retrying(ctx context.Context, date time.Time, owner, step, msg string) error {
	_, err := p.leased(ctx, date, owner, step, `UPDATE eod.steps SET last_error = $3`, truncate(msg, 2000))
	return err
}

// Finish implements Store.
func (p PGStore) Finish(ctx context.Context, date time.Time, owner, step, outcome string) error {
	_, err := p.leased(ctx, date, owner, step, `
		UPDATE eod.steps SET state = 'done', ended_at = now(), last_error = '', permanent = false, outcome = $3, manual = false`,
		truncate(outcome, 8000))
	return err
}

// Fail implements Store.
func (p PGStore) Fail(ctx context.Context, date time.Time, owner, step, msg string, permanent bool) error {
	_, err := p.leased(ctx, date, owner, step, `
		UPDATE eod.steps SET state = 'failed', ended_at = now(), last_error = $3, permanent = $4`,
		truncate(msg, 2000), permanent)
	return err
}

// override changes a step as an operator, with an audit row in the same
// transaction. It locks the run row, so no orchestrator can take the lease
// meanwhile, and refuses while one holds it.
func (p PGStore) override(ctx context.Context, date time.Time, step, actor, reason, action, update string, args ...any) error {
	if err := checkOverride(actor, reason); err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	return db.WithIdentity(ctx, p.Pool, db.Identity{Service: Service, Actor: actor}, func(tx pgx.Tx) error {
		var live bool
		err := tx.QueryRow(ctx, `
			SELECT coalesce(lease_until > now(), false) FROM eod.runs WHERE business_date = $1 FOR UPDATE`, civil(date)).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrUnknownStep, subject(date, step))
		}
		if err != nil {
			return err
		}
		if live {
			return ErrRunInProgress
		}
		var from string
		err = tx.QueryRow(ctx, `SELECT state::text FROM eod.steps WHERE business_date = $1 AND step = $2 FOR UPDATE`,
			civil(date), step).Scan(&from)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrUnknownStep, subject(date, step))
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, update+` WHERE business_date = $1 AND step = $2`, append([]any{civil(date), step}, args...)...); err != nil {
			return err
		}
		return auditRec.Record(ctx, tx, action, subject(date, step), map[string]string{"reason": reason, "from_state": from})
	})
}

// MarkDone implements Store.
func (p PGStore) MarkDone(ctx context.Context, date time.Time, step, actor, reason string) error {
	return p.override(ctx, date, step, actor, reason, ActionMarkDone, `
		UPDATE eod.steps SET state = 'done', ended_at = now(), permanent = false, manual = true, outcome = $3`,
		truncate("marked done by "+actor+": "+strings.TrimSpace(reason), 8000))
}

// Rerun implements Store.
func (p PGStore) Rerun(ctx context.Context, date time.Time, step, actor, reason string) error {
	return p.override(ctx, date, step, actor, reason, ActionRerun, `
		UPDATE eod.steps SET state = 'pending', ended_at = NULL, permanent = false, manual = false,
		  last_error = '', outcome = ''`)
}

// Audit returns the operator overrides recorded for date, oldest first.
func (p PGStore) Audit(ctx context.Context, date time.Time) ([]AuditEntry, error) {
	rows, err := p.Pool.Query(ctx, `
		SELECT action, subject, actor, coalesce(details->>'reason', ''), coalesce(details->>'from_state', '')
		FROM eod.audit_log WHERE subject LIKE $1 || '/%' ORDER BY seq`, DateString(date))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditEntry, error) {
		var a AuditEntry
		var from string
		err := r.Scan(&a.Action, &a.Subject, &a.Actor, &a.Reason, &from)
		a.From = State(from)
		return a, err
	})
}
