package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	_ "time/tzdata" // the image may have no zoneinfo; Asia/Dubai must load anyway

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// businessDayLock is the schema's advisory lock key for the business day:
// postings take it shared, ledger.close_business_day() exclusive (R15).
const businessDayLock = 7243001

// Schedule decides when the open business day is due to close.
type Schedule interface {
	// Due reports whether the day with this business date, opened at
	// openedAt, should be closed at now. businessDate is a calendar date
	// (its clock and zone are ignored).
	Due(businessDate, openedAt, now time.Time) bool
}

// Cutoff closes business date D at a wall-clock time on D in Location:
// "18:00" in Asia/Dubai closes D at 18:00 Dubai time, and anything posted
// after that is dated D+1. "24:00" closes D at midnight. If the service was
// down past several cut-offs, each tick closes the overdue days one by one.
type Cutoff struct {
	Hour, Minute int
	Location     *time.Location
}

// Dubai is the bank's time zone. It has no daylight saving time.
func Dubai() (*time.Location, error) { return time.LoadLocation("Asia/Dubai") }

// ParseCutoff parses "HH:MM" (00:01 to 24:00) in loc.
func ParseCutoff(s string, loc *time.Location) (Cutoff, error) {
	if loc == nil {
		return Cutoff{}, errors.New("worker: cut-off needs a location")
	}
	h, m, ok := strings.Cut(s, ":")
	hour, err1 := strconv.Atoi(h)
	minute, err2 := strconv.Atoi(m)
	if !ok || len(h) != 2 || len(m) != 2 || err1 != nil || err2 != nil ||
		hour < 0 || hour > 24 || minute < 0 || minute > 59 ||
		(hour == 24 && minute != 0) || (hour == 0 && minute == 0) {
		return Cutoff{}, fmt.Errorf("worker: invalid cut-off %q, want HH:MM from 00:01 to 24:00", s)
	}
	return Cutoff{Hour: hour, Minute: minute, Location: loc}, nil
}

// At returns the instant business date d is cut off.
func (c Cutoff) At(d time.Time) time.Time {
	y, mo, day := d.Date()
	return time.Date(y, mo, day, c.Hour, c.Minute, 0, 0, c.Location)
}

// Due implements Schedule.
func (c Cutoff) Due(businessDate, _ time.Time, now time.Time) bool {
	return !now.Before(c.At(businessDate))
}

// Every closes the open day once it has been open this long. For local and
// demo use, where a day should pass in minutes.
type Every time.Duration

// Due implements Schedule.
func (e Every) Due(_, openedAt, now time.Time) bool {
	return now.Sub(openedAt) >= time.Duration(e)
}

// Manual never closes on its own; only CloseBusinessDay.Trigger does.
type Manual struct{}

// Due implements Schedule.
func (Manual) Due(_, _, _ time.Time) bool { return false }

// SealSigner signs day seals after a close. *seal.Sealer satisfies it.
type SealSigner interface {
	SignPending(ctx context.Context, pool *pgxpool.Pool) (int, error)
}

// CloseBusinessDay closes the open business day when its Schedule says so,
// through ledger.close_business_day(), then signs the new seal.
//
// Concurrency: close_business_day() closes whatever day is open, so two
// processes that both decided "due" would close two days. The job therefore
// decides again inside the closing transaction: it takes the business-day
// advisory lock exclusively first (the lock the function takes anyway; it is
// re-entrant), re-reads the open day, and closes only if it is still the day
// it decided to close. Closers are serialised by that lock, so the second
// sees the next day and leaves it. The exclusive lock waits for postings in
// flight and holds new ones back only for the close itself; the cheap "is it
// due?" check runs first without it.
type CloseBusinessDay struct {
	Schedule Schedule
	// Every is how often to check the schedule. Default 30s.
	Every time.Duration
	// Now is the clock the schedule is checked against. Default time.Now.
	Now func() time.Time
	// Sealer, if set, signs new day seals after each close and retries
	// unsigned ones on every tick.
	Sealer SealSigner
	// MaxCatchUp bounds the days closed in one tick. Default 31.
	MaxCatchUp int

	forced atomic.Bool
	wakeup chan struct{}
}

// NewCloseBusinessDay returns the day-close job. sealer may be nil.
func NewCloseBusinessDay(s Schedule, every time.Duration, sealer SealSigner) (*CloseBusinessDay, error) {
	if s == nil {
		return nil, errors.New("worker: day close needs a schedule")
	}
	return &CloseBusinessDay{Schedule: s, Every: every, Sealer: sealer, wakeup: make(chan struct{}, 1)}, nil
}

// Name implements Job.
func (*CloseBusinessDay) Name() string { return "day-close" }

// Interval implements Job.
func (j *CloseBusinessDay) Interval() time.Duration { return orDuration(j.Every, 30*time.Second) }

// Trigger asks the job to close the day that is open at its next tick,
// whatever the schedule says, and wakes it. Repeated triggers before that
// tick close one day.
func (j *CloseBusinessDay) Trigger() {
	j.forced.Store(true)
	select {
	case j.wakeup <- struct{}{}:
	default:
	}
}

func (j *CloseBusinessDay) wake() <-chan struct{} { return j.wakeup }

func (j *CloseBusinessDay) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

type openDay struct {
	date     time.Time
	openedAt time.Time
}

func readOpenDay(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (openDay, error) {
	var d openDay
	err := q.QueryRow(ctx, `SELECT business_date, opened_at FROM ledger.business_days WHERE status = 'open'`).
		Scan(&d.date, &d.openedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, errors.New("no open business day")
	}
	return d, err
}

// Tick implements Job.
func (j *CloseBusinessDay) Tick(ctx context.Context, env Env) error {
	forced := j.forced.Swap(false)
	for i := 0; i < orInt(j.MaxCatchUp, 31) && !env.Stopping(); i++ {
		day, err := readOpenDay(ctx, env.Pool)
		if err != nil {
			return fmt.Errorf("day close: read open day: %w", err)
		}
		env.Metrics.set(j.Name(), "open_business_date", dateNumber(day.date))
		if !forced && !j.Schedule.Due(day.date, day.openedAt, j.now()) {
			break
		}
		forced = false
		closed, err := j.closeIfStillOpen(ctx, env, day.date)
		if err != nil {
			return fmt.Errorf("day close %s: %w", day.date.Format(time.DateOnly), err)
		}
		if closed {
			env.Metrics.add(j.Name(), "days_closed", 1)
			env.Log.InfoContext(ctx, "business day closed", "business_date", day.date.Format(time.DateOnly))
		}
	}
	if j.Sealer != nil {
		n, err := j.Sealer.SignPending(ctx, env.Pool)
		env.Metrics.add(j.Name(), "seals_signed", int64(n))
		if err != nil {
			return fmt.Errorf("day close: sign seals: %w", err)
		}
	}
	return nil
}

// closeIfStillOpen closes want if, under the exclusive business-day lock, it
// is still the open day. It reports whether this call closed it.
func (j *CloseBusinessDay) closeIfStillOpen(ctx context.Context, env Env, want time.Time) (bool, error) {
	closed := false
	err := env.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(businessDayLock)); err != nil {
			return err
		}
		day, err := readOpenDay(ctx, tx)
		if err != nil {
			return err
		}
		if !sameDate(day.date, want) {
			return nil // another process closed it first
		}
		var got time.Time
		if err := tx.QueryRow(ctx, `SELECT ledger.close_business_day()`).Scan(&got); err != nil {
			return err
		}
		if !sameDate(got, want) {
			return fmt.Errorf("closed %s, expected %s", got.Format(time.DateOnly), want.Format(time.DateOnly))
		}
		closed = true
		return nil
	})
	return closed, err
}

func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func dateNumber(d time.Time) int64 {
	y, m, day := d.Date()
	return int64(y*10000 + int(m)*100 + day)
}
