package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Cursor is how far the engine has evaluated: the number of movements and
// the last one in (occurred_at, id) order. LastID is "" before the first.
type Cursor struct {
	Evaluated int64
	LastAt    time.Time
	LastID    string
}

// Before reports whether a movement at (at, id) sorts at or before the
// cursor, the order the database uses (ids compare byte-wise).
func (c Cursor) Before(at time.Time, id string) bool {
	if c.LastID == "" {
		return false
	}
	return at.Before(c.LastAt) || (at.Equal(c.LastAt) && id <= c.LastID)
}

// Progress is one partition's watermark input.
type Progress struct {
	Group, Topic  string
	Partition     int32
	MaxOccurredAt time.Time
	UpdatedAt     time.Time
}

// NewAlert is an alert as the engine raises or extends it.
type NewAlert = sqlcgen.UpsertAlertParams

// Late and evaluated, the two ends of a pending movement.
const (
	MovementEvaluated = sqlcgen.AmlMovementStateEvaluated
	MovementLate      = sqlcgen.AmlMovementStateLate
)

// EngineTx is the rules engine's access inside its transaction.
type EngineTx struct {
	tx pgx.Tx
	q  *sqlcgen.Queries
}

// Engine runs fn in one transaction carrying id. fn's error rolls back.
func (s *Store) Engine(ctx context.Context, id db.Identity, fn func(et *EngineTx) error) error {
	return s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		return fn(&EngineTx{tx: tx, q: q})
	})
}

// LockCursor reads the cursor and locks it until the transaction ends, so
// only one engine evaluates at a time.
func (et *EngineTx) LockCursor(ctx context.Context) (Cursor, error) {
	r, err := et.q.LockCursor(ctx)
	if err != nil {
		return Cursor{}, MapErr(err)
	}
	return Cursor{Evaluated: r.Evaluated, LastAt: r.LastOccurredAt.Time, LastID: r.LastMovementID.String}, nil
}

// AdvanceCursor moves the cursor forward.
func (et *EngineTx) AdvanceCursor(ctx context.Context, c Cursor) error {
	return MapErr(et.q.AdvanceCursor(ctx, sqlcgen.AdvanceCursorParams{
		Evaluated:      c.Evaluated,
		LastOccurredAt: pgtype.Timestamptz{Time: c.LastAt, Valid: c.LastID != ""},
		LastMovementID: text(c.LastID),
	}))
}

// Progress returns every partition's watermark input and the database's
// clock.
func (et *EngineTx) Progress(ctx context.Context) ([]Progress, time.Time, error) {
	rows, err := et.q.Progress(ctx)
	if err != nil {
		return nil, time.Time{}, MapErr(err)
	}
	out := make([]Progress, len(rows))
	var now time.Time
	for i, r := range rows {
		out[i] = Progress{Group: r.ConsumerGroup, Topic: r.KafkaTopic, Partition: r.KafkaPartition,
			MaxOccurredAt: r.MaxOccurredAt, UpdatedAt: r.UpdatedAt}
		now = r.DbNow
	}
	if now.IsZero() {
		if err := et.tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return nil, time.Time{}, MapErr(err)
		}
	}
	return out, now, nil
}

// Pending returns up to limit pending movements at or before watermark, in
// evaluation order.
func (et *EngineTx) Pending(ctx context.Context, watermark time.Time, limit int) ([]Movement, error) {
	rows, err := et.q.PendingMovements(ctx, sqlcgen.PendingMovementsParams{Watermark: watermark, MaxRows: int32(limit)}) // #nosec G115 -- callers bound limit
	if err != nil {
		return nil, MapErr(err)
	}
	out := make([]Movement, len(rows))
	for i, r := range rows {
		out[i] = movement(r.ID, r.CustomerID, r.AccountRef, r.Direction, r.Channel, r.AmountMinor, r.OccurredAt,
			r.CounterpartyRef, r.PayeeID, r.PayeeCreatedAt)
	}
	return out, nil
}

// Replay calls fn with every evaluated movement in evaluation order, page
// rows at a time, and returns how many there were.
func (et *EngineTx) Replay(ctx context.Context, page int, fn func(Movement) error) (int64, error) {
	var n int64
	after := sqlcgen.EvaluatedMovementsParams{AfterAt: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), MaxRows: int32(page)} // #nosec G115 -- callers bound page
	for {
		rows, err := et.q.EvaluatedMovements(ctx, after)
		if err != nil {
			return n, MapErr(err)
		}
		for _, r := range rows {
			if err := fn(movement(r.ID, r.CustomerID, r.AccountRef, r.Direction, r.Channel, r.AmountMinor,
				r.OccurredAt, r.CounterpartyRef, r.PayeeID, r.PayeeCreatedAt)); err != nil {
				return n, err
			}
			n++
		}
		if len(rows) < page {
			return n, nil
		}
		last := rows[len(rows)-1]
		after.AfterAt, after.AfterID = last.OccurredAt, last.ID
	}
}

// SetState marks pending movements evaluated or late. Every id must have
// been pending.
func (et *EngineTx) SetState(ctx context.Context, ids []string, state sqlcgen.AmlMovementState) error {
	if len(ids) == 0 {
		return nil
	}
	n, err := et.q.SetMovementsState(ctx, sqlcgen.SetMovementsStateParams{State: state, Ids: ids})
	if err != nil {
		return MapErr(err)
	}
	if n != int64(len(ids)) {
		return fmt.Errorf("store: %d of %d movements were not pending", int64(len(ids))-n, len(ids))
	}
	return nil
}

// UpsertAlert raises an alert or extends the stored one, never dropping
// evidence it has, and reports whether anything changed.
func (et *EngineTx) UpsertAlert(ctx context.Context, a NewAlert) (bool, error) {
	n, err := et.q.UpsertAlert(ctx, a)
	return n > 0, MapErr(err)
}

func movement(id, customer, account string, dir Direction, ch Channel, amount int64, at time.Time,
	cp, payee pgtype.Text, payeeAt pgtype.Timestamptz) Movement {
	m := Movement{ID: id, CustomerID: customer, AccountRef: account, Direction: dir, Channel: ch,
		AmountMinor: amount, OccurredAt: at, CounterpartyRef: cp.String, PayeeID: payee.String}
	if payeeAt.Valid {
		m.PayeeCreatedAt = payeeAt.Time
	}
	return m
}
