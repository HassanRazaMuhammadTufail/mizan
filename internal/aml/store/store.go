// Package store is the AML service's data access, as the app role:
//
//   - the consumer's side: movements (one per Mizan side of a settled
//     payment) and the per-partition watermark, written in the inbox's
//     transaction (InsertMovements);
//   - the rules engine's side: the cursor, pending and evaluated movements
//     and alert upserts, in the engine's transaction (Engine);
//   - the staff side: listing, reading, assigning, closing and escalating
//     alerts, each in one transaction carrying the analyst's identity and
//     its audit row (audit.Recorder, schema "aml");
//   - STR cases (strs.go): draft, approve, reject, withdraw and export,
//     with the state machine and their audit rows in the database's
//     triggers.
//   - the triage worker's side (P5.4): alerts awaiting a draft, their
//     evidence, advisory drafts and the daily model budget (triage.go).
//
// Everything stored is ids, amounts, codes and rule numbers; nothing here
// can hold a name (ADR-007), except an STR's narrative (strs.go), which
// is never logged or audited. Postgres errors come back as the sentinel
// errors below; anything else is returned as is.
//
// The queries live in queries/*.sql and are compiled by sqlc into sqlcgen.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Schema is the AML database schema, and the audit log's and the inbox's.
const Schema = "aml"

// Audit actions the store records. Ids and codes only in details.
const (
	ActionAlertViewed    = "alert.viewed"
	ActionAlertAssigned  = "alert.assigned"
	ActionAlertClosed    = "alert.closed"
	ActionAlertEscalated = "alert.escalated"
)

var (
	// ErrNotFound is returned when an alert does not exist.
	ErrNotFound = errors.New("store: not found")
	// ErrStatus is returned when the alert's status does not allow the
	// change (MA001). The error wraps a StatusError naming the status.
	ErrStatus = errors.New("store: alert status does not allow this change")
	// ErrImmutable is raised by the database (MA002, MA004, MA005, MA011): a write
	// the schema never allows. A bug, not a client error.
	ErrImmutable = errors.New("store: change not allowed by the schema")
	// ErrInvalid is a CHECK or foreign key violation: a bug in the caller's
	// validation. The constraint is named; no row data is.
	ErrInvalid = errors.New("store: invalid row")
)

// StatusError says which status refused a change. errors.Is(err,
// ErrStatus) holds.
type StatusError struct{ Status AlertStatus }

func (e StatusError) Error() string { return fmt.Sprintf("%v (alert is %s)", ErrStatus, e.Status) }

// Unwrap makes errors.Is(err, ErrStatus) true.
func (e StatusError) Unwrap() error { return ErrStatus }

// Row types and enums, as sqlc generates them.
type (
	// Alert is an alert row.
	Alert = sqlcgen.AmlAlert
	// HistoryEntry is one row of an alert's history.
	HistoryEntry = sqlcgen.AmlAlertHistory
	// AlertStatus is the review status enum.
	AlertStatus = sqlcgen.AmlAlertStatus
	// CloseReason is the close reason enum.
	CloseReason = sqlcgen.AmlCloseReason
	// Direction is in or out, relative to the customer's account.
	Direction = sqlcgen.AmlDirection
	// Channel is transfer, payroll or card.
	Channel = sqlcgen.AmlChannel
)

// Enum values, re-exported for callers.
const (
	StatusOpen           = sqlcgen.AmlAlertStatusOpen
	StatusUnderReview    = sqlcgen.AmlAlertStatusUnderReview
	StatusClosedNoAction = sqlcgen.AmlAlertStatusClosedNoAction
	StatusEscalated      = sqlcgen.AmlAlertStatusEscalated

	In  = sqlcgen.AmlDirectionIn
	Out = sqlcgen.AmlDirectionOut

	ChannelTransfer = sqlcgen.AmlChannelTransfer
	ChannelPayroll  = sqlcgen.AmlChannelPayroll
	ChannelCard     = sqlcgen.AmlChannelCard
)

// Store reads and writes the AML database as the app role.
type Store struct {
	pool  *pgxpool.Pool
	audit audit.Recorder
}

// New returns a Store over a pool connected as a member of mizan_aml_app.
func New(pool *pgxpool.Pool) (*Store, error) {
	rec, err := audit.NewRecorder(Schema)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool, audit: rec}, nil
}

// Pool is the store's pool, for the inbox consumer.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

func (s *Store) run(ctx context.Context, id db.Identity, fn func(tx pgx.Tx, q *sqlcgen.Queries) error) error {
	err := db.WithIdentity(ctx, s.pool, id, func(tx pgx.Tx) error {
		return fn(tx, sqlcgen.New(tx))
	})
	return MapErr(err)
}

// MapErr turns Postgres errors into the store's sentinel errors.
func MapErr(err error) error {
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
	switch pe.Code {
	case "23514", "23503", "23502":
		return fmt.Errorf("%w (%s)", ErrInvalid, pe.Constraint)
	case "MA001":
		return ErrStatus
	case "MA006":
		return fmt.Errorf("%w: %s", ErrStrState, pe.Message)
	case "MA007":
		return ErrLiveStr
	case "MA008":
		return ErrSeparation
	case "MA009":
		return ErrNotOfficer
	case "MA010":
		return ErrExportDiffers
	case "23505":
		if pe.Constraint == "strs_one_live_per_alert" {
			return ErrLiveStr
		}
	case "MA002", "MA004", "MA005", "MA011":
		return fmt.Errorf("%w: %s", ErrImmutable, pe.Message)
	}
	return err
}

// ---------------------------------------------------------------------------
// Consumer side
// ---------------------------------------------------------------------------

// Movement is one Mizan side of a settled payment, as the rules see it.
type Movement struct {
	ID              string // "<payment_id>:in" or "<payment_id>:out"
	PaymentID       string
	CustomerID      string
	AccountRef      string // the customer's ledger account id
	Direction       Direction
	Channel         Channel
	AmountMinor     int64
	Currency        string
	OccurredAt      time.Time
	CounterpartyRef string    // the other side's account id or external reference; "" if unknown
	PayeeID         string    // outbound to a saved payee; "" otherwise
	PayeeCreatedAt  time.Time // zero when unknown
}

// Source is where the movements of one event came from.
type Source struct {
	Group     string
	EventID   uuid.UUID
	Topic     string
	Partition int32
}

// InsertMovements stores the movements of one event and moves the
// partition's watermark, in tx (the inbox's transaction). It returns how
// many were new; a movement id seen before is skipped.
func (s *Store) InsertMovements(ctx context.Context, tx pgx.Tx, src Source, ms []Movement) (int, error) {
	q := sqlcgen.New(tx)
	n := 0
	var latest time.Time
	for _, m := range ms {
		rows, err := q.InsertMovement(ctx, sqlcgen.InsertMovementParams{
			ID: m.ID, PaymentID: m.PaymentID, CustomerID: m.CustomerID, AccountRef: m.AccountRef,
			Direction: m.Direction, Channel: m.Channel, AmountMinor: m.AmountMinor, Currency: m.Currency,
			OccurredAt: m.OccurredAt, CounterpartyRef: text(m.CounterpartyRef), PayeeID: text(m.PayeeID),
			PayeeCreatedAt: tstz(m.PayeeCreatedAt), SourceEventID: src.EventID, KafkaTopic: src.Topic,
			KafkaPartition: src.Partition,
		})
		if err != nil {
			return n, MapErr(err)
		}
		n += int(rows)
		if m.OccurredAt.After(latest) {
			latest = m.OccurredAt
		}
	}
	if len(ms) == 0 {
		return 0, nil
	}
	err := q.TouchProgress(ctx, sqlcgen.TouchProgressParams{ConsumerGroup: src.Group, KafkaTopic: src.Topic,
		KafkaPartition: src.Partition, MaxOccurredAt: latest})
	return n, MapErr(err)
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func tstz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: !t.IsZero()} }
