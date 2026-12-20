// Package store is the payments service's data access: idempotency keys
// (ADR-002), payments and their state machine, and payees. Every method runs
// in one transaction that carries the caller's identity (db.WithIdentity);
// payee changes record their audit row (audit.Recorder, schema "payments")
// in that same transaction. Payment state changes are recorded by the
// database itself in payment_events.
//
// Postgres errors come back as the sentinel errors below; anything else is
// returned as is. Errors never carry IBANs or names.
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

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Schema is the payments database schema, and the audit log's.
const Schema = "payments"

// Audit actions the store records. Ids and codes only in details.
const (
	ActionPayeeAdded    = "payee.added"
	ActionPayeeScreened = "payee.screened"
	ActionPayeeDeleted  = "payee.deleted"
)

var (
	// ErrNotFound is returned when a single-row lookup finds nothing.
	ErrNotFound = errors.New("store: not found")
	// ErrIdempotencyKeyReused is returned by Begin when the key exists for
	// another request (different hash or operation): a client bug, 422.
	ErrIdempotencyKeyReused = errors.New("store: idempotency key reused for a different request")
	// ErrIdempotencyKeyNotInProgress is returned when finishing or
	// reclaiming a key that is final, fresh, or not there.
	ErrIdempotencyKeyNotInProgress = errors.New("store: idempotency key is not in progress")
	// ErrIdempotencyKeyFinal is raised by the database (MP002, MP005).
	ErrIdempotencyKeyFinal = errors.New("store: idempotency key change not allowed")
	// ErrStaleState is returned by Transition and SetRailStatus when the
	// payment is no longer in the expected state: another worker moved it.
	ErrStaleState = errors.New("store: payment is not in the expected state")
	// ErrTransitionNotAllowed is raised by the database (MP001).
	ErrTransitionNotAllowed = errors.New("store: payment state change not allowed")
	// ErrImmutable is raised by the database (MP008): a ledger reference
	// or final rail status would change.
	ErrImmutable = errors.New("store: set-once payment field cannot change")
	// ErrPayeeNotUsable is raised by the database (MP006).
	ErrPayeeNotUsable = errors.New("store: payee not usable")
	// ErrReturnNotAllowed is raised by the database (MP007).
	ErrReturnNotAllowed = errors.New("store: return not allowed")
	// ErrDuplicateUETR is returned when a payment with the UETR exists: for
	// an inbound pacs.008, the duplicate delivery to answer from the record.
	ErrDuplicateUETR = errors.New("store: UETR already recorded")
	// ErrReturnExists is returned when the payment already has a live return.
	ErrReturnExists = errors.New("store: payment already has a return")
	// ErrDuplicatePayee is returned when the customer has a live payee with
	// the IBAN.
	ErrDuplicatePayee = errors.New("store: payee already exists")
	// ErrInvalid is a CHECK or foreign key violation: a bug in the caller's
	// validation, never a client-visible detail.
	ErrInvalid = errors.New("store: invalid row")
)

// Store reads and writes the payments database as the app role.
type Store struct {
	pool  *pgxpool.Pool
	audit audit.Recorder
}

// New returns a Store over a pool connected as a member of
// mizan_payments_app.
func New(pool *pgxpool.Pool) (*Store, error) {
	rec, err := audit.NewRecorder(Schema)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool, audit: rec}, nil
}

func (s *Store) run(ctx context.Context, id db.Identity, fn func(tx pgx.Tx, q *sqlcgen.Queries) error) error {
	err := db.WithIdentity(ctx, s.pool, id, func(tx pgx.Tx) error {
		return fn(tx, sqlcgen.New(tx))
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
	switch pe.Code {
	case "23505":
		switch pe.Constraint {
		case "payments_uetr_key":
			return ErrDuplicateUETR
		case "payments_one_return_per_original":
			return ErrReturnExists
		case "payees_one_live_per_iban":
			return ErrDuplicatePayee
		}
	case "23514", "23503", "23502":
		// The constraint name says which rule; it never carries row data.
		return fmt.Errorf("%w (%s)", ErrInvalid, pe.Constraint)
	case "MP001":
		return ErrTransitionNotAllowed
	case "MP002", "MP005":
		return ErrIdempotencyKeyFinal
	case "MP006":
		return ErrPayeeNotUsable
	case "MP007":
		return ErrReturnNotAllowed
	case "MP008":
		return ErrImmutable
	}
	return err
}

// Row types, as sqlc generates them.
type (
	// IdempotencyKey is a stored key with its state and response.
	IdempotencyKey = sqlcgen.PaymentsIdempotencyKey
	// Payment is a payment row. CounterpartyIban, CounterpartyName and
	// RemittanceInfo are personal data: use the masked columns for logs,
	// events and ledger counterparty references.
	Payment = sqlcgen.PaymentsPayment
	// PaymentEvent is one row of a payment's history.
	PaymentEvent = sqlcgen.PaymentsPaymentEvent
	// Payee is a saved beneficiary. Iban and Name are personal data.
	Payee = sqlcgen.PaymentsPayee
	// NewPayment is what CreatePayment and Begin insert.
	NewPayment = sqlcgen.InsertPaymentParams
	// NewPayee is what AddPayee inserts.
	NewPayee = sqlcgen.InsertPayeeParams
)

// Kinds, states and statuses, re-exported for callers.
const (
	KindInternal = sqlcgen.PaymentsPaymentKindInternal
	KindOutbound = sqlcgen.PaymentsPaymentKindOutbound
	KindInbound  = sqlcgen.PaymentsPaymentKindInbound
	KindReturn   = sqlcgen.PaymentsPaymentKindReturn

	StateCreated  = sqlcgen.PaymentsPaymentStateCreated
	StateHeld     = sqlcgen.PaymentsPaymentStateHeld
	StateSent     = sqlcgen.PaymentsPaymentStateSent
	StateUnknown  = sqlcgen.PaymentsPaymentStateUnknown
	StateSettled  = sqlcgen.PaymentsPaymentStateSettled
	StateRejected = sqlcgen.PaymentsPaymentStateRejected
	StateVoided   = sqlcgen.PaymentsPaymentStateVoided
	StateReturned = sqlcgen.PaymentsPaymentStateReturned

	KeyInProgress = sqlcgen.PaymentsIdempotencyStateInProgress
	KeyCompleted  = sqlcgen.PaymentsIdempotencyStateCompleted
	KeyFailed     = sqlcgen.PaymentsIdempotencyStateFailed
)

// ---------------------------------------------------------------------------
// Idempotency (ADR-002)
// ---------------------------------------------------------------------------

// KeyRef names a key. The calling service is not in it: the database takes
// it from mizan.service.
type KeyRef struct {
	ClientID string // the authenticated API client, never a body field
	Key      string
}

// Claim is a request to claim a key.
type Claim struct {
	KeyRef
	Operation   string // create_transfer, create_payment, add_payee, ...
	RequestHash []byte // SHA-256 of the canonical request
}

// Outcome is what Begin found.
type Outcome int

const (
	// Claimed means this call holds the key; run the operation, then Finish.
	Claimed Outcome = iota + 1
	// Replay means the key is final; return its stored response verbatim.
	Replay
	// InProgress means another attempt holds the key; answer 409 / ABORTED and
	// let the client retry.
	InProgress
)

// Begun is the result of Begin.
type Begun struct {
	Outcome Outcome
	Key     IdempotencyKey
	// Payment is the payment created with the claim (Claimed with a
	// payment only).
	Payment Payment
}

// Begin claims a key, and creates p (state created) with it if p is not
// nil, in one transaction that commits before Begin returns, so the claim
// is visible to every concurrent retry before anything leaves the service.
// If the key exists, Begin returns it as Replay or InProgress, or
// ErrIdempotencyKeyReused if it was claimed for a different request.
func (s *Store) Begin(ctx context.Context, id db.Identity, c Claim, p *NewPayment) (Begun, error) {
	var out Begun
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		var pid pgtype.UUID
		if p != nil {
			pid = pgtype.UUID{Bytes: p.ID, Valid: true}
		}
		k, err := q.ClaimIdempotencyKey(ctx, sqlcgen.ClaimIdempotencyKeyParams{
			ClientID: c.ClientID, Key: c.Key, Operation: c.Operation,
			RequestHash: c.RequestHash, PaymentID: pid,
		})
		if err == nil {
			out = Begun{Outcome: Claimed, Key: k}
			if p != nil {
				// The key's foreign key to the payment is deferred to commit.
				out.Payment, err = q.InsertPayment(ctx, *p)
			}
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The key exists and its claim has committed (ON CONFLICT waited for
		// it); this statement's snapshot sees it.
		k, err = q.GetIdempotencyKey(ctx, sqlcgen.GetIdempotencyKeyParams{ClientID: c.ClientID, Key: c.Key})
		if err != nil {
			return err
		}
		if k.Operation != c.Operation || !hashEqual(k.RequestHash, c.RequestHash) {
			return ErrIdempotencyKeyReused
		}
		out = Begun{Outcome: Replay, Key: k}
		if k.State == KeyInProgress {
			out.Outcome = InProgress
		}
		return nil
	})
	return out, err
}

func hashEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var d byte
	for i := range a {
		d |= a[i] ^ b[i]
	}
	return d == 0
}

// Response is the answer stored on a final key: a gRPC status code (0 for
// OK) and the serialised response or status. It must be what the API
// returned, which is masked.
type Response struct {
	Code int32
	Body []byte
}

func (s *Store) finish(ctx context.Context, q *sqlcgen.Queries, ref KeyRef, state sqlcgen.PaymentsIdempotencyState, r Response) (IdempotencyKey, error) {
	k, err := q.FinishIdempotencyKey(ctx, sqlcgen.FinishIdempotencyKeyParams{
		State: state, ResponseCode: pgtype.Int4{Int32: r.Code, Valid: true}, ResponseBody: r.Body,
		ClientID: ref.ClientID, Key: ref.Key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return k, ErrIdempotencyKeyNotInProgress
	}
	return k, err
}

// Complete marks a key completed with an OK response (Code must be 0).
func (s *Store) Complete(ctx context.Context, id db.Identity, ref KeyRef, r Response) (IdempotencyKey, error) {
	var out IdempotencyKey
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = s.finish(ctx, q, ref, KeyCompleted, r)
		return err
	})
	return out, err
}

// Fail marks a key failed with an error response (Code must not be 0). A
// retry gets the same error; the operation never runs again.
func (s *Store) Fail(ctx context.Context, id db.Identity, ref KeyRef, r Response) (IdempotencyKey, error) {
	var out IdempotencyKey
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = s.finish(ctx, q, ref, KeyFailed, r)
		return err
	})
	return out, err
}

// Reclaim takes over a key held in progress since before staleBefore, for
// recovery after a crash. ErrIdempotencyKeyNotInProgress if it is final or
// still fresh.
func (s *Store) Reclaim(ctx context.Context, id db.Identity, ref KeyRef, staleBefore time.Time) (IdempotencyKey, error) {
	var out IdempotencyKey
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ReclaimIdempotencyKey(ctx, sqlcgen.ReclaimIdempotencyKeyParams{
			ClientID: ref.ClientID, Key: ref.Key,
			StaleBefore: pgtype.Timestamptz{Time: staleBefore, Valid: true},
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrIdempotencyKeyNotInProgress
		}
		return err
	})
	return out, err
}

// ReapKeys deletes final keys completed before completedBefore, which must
// be at least 24 hours ago, and returns how many.
func (s *Store) ReapKeys(ctx context.Context, id db.Identity, completedBefore time.Time) (int64, error) {
	var n int64
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		n, err = q.ReapIdempotencyKeys(ctx, pgtype.Timestamptz{Time: completedBefore, Valid: true})
		return err
	})
	return n, err
}

// ---------------------------------------------------------------------------
// Payments
// ---------------------------------------------------------------------------

// CreatePayment inserts a payment that has no client key of its own: an
// inbound pacs.008 (the UETR is its idempotency, ErrDuplicateUETR) or a
// return (ErrReturnExists).
func (s *Store) CreatePayment(ctx context.Context, id db.Identity, p NewPayment) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.InsertPayment(ctx, p)
		return err
	})
	return out, err
}

// GetPayment returns a payment or ErrNotFound.
func (s *Store) GetPayment(ctx context.Context, id db.Identity, paymentID uuid.UUID) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetPayment(ctx, paymentID)
		return err
	})
	return out, err
}

// GetPaymentByUETR returns the payment with uetr or ErrNotFound.
func (s *Store) GetPaymentByUETR(ctx context.Context, id db.Identity, uetr string) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetPaymentByUETR(ctx, pgtype.Text{String: uetr, Valid: true})
		return err
	})
	return out, err
}

// Transition moves a payment from one state to another, setting any
// reference given. Unset (invalid) fields are left as they are.
type Transition = sqlcgen.TransitionPaymentParams

// Finish completes or fails an idempotency key in the same transaction as a
// payment's final state (ADR-002 step 3).
type Finish struct {
	KeyRef
	Failed   bool
	Response Response
}

// TransitionPayment applies t as a compare-and-set on t.FromState
// (ErrStaleState if the payment has moved on) and, if f is not nil,
// finishes the key in the same transaction. The database enforces the
// transition table and the set-once fields.
func (s *Store) TransitionPayment(ctx context.Context, id db.Identity, t Transition, f *Finish) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.TransitionPayment(ctx, t)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		if err != nil || f == nil {
			return err
		}
		state := KeyCompleted
		if f.Failed {
			state = KeyFailed
		}
		_, err = s.finish(ctx, q, f.KeyRef, state, f.Response)
		return err
	})
	return out, err
}

// SetRailStatus records a pacs.002 status on an outbound payment that is
// in state, without changing state.
func (s *Store) SetRailStatus(ctx context.Context, id db.Identity, p sqlcgen.SetRailStatusParams) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.SetRailStatus(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		return err
	})
	return out, err
}

// ListOpenPayments returns up to limit payments in created, held, sent or
// unknown that have not changed since before, oldest first: the saga
// recovery's work list.
func (s *Store) ListOpenPayments(ctx context.Context, id db.Identity, before time.Time, limit int32) ([]Payment, error) {
	var out []Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListOpenPayments(ctx, sqlcgen.ListOpenPaymentsParams{
			UpdatedBefore: pgtype.Timestamptz{Time: before, Valid: true}, MaxRows: limit,
		})
		return err
	})
	return out, err
}

// PaymentEvents returns a payment's history, oldest first.
func (s *Store) PaymentEvents(ctx context.Context, id db.Identity, paymentID uuid.UUID) ([]PaymentEvent, error) {
	var out []PaymentEvent
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListPaymentEvents(ctx, paymentID)
		return err
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Payees
// ---------------------------------------------------------------------------

// AddPayee inserts a payee (unscreened) and its audit row.
func (s *Store) AddPayee(ctx context.Context, id db.Identity, p NewPayee) (Payee, error) {
	var out Payee
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) (err error) {
		if out, err = q.InsertPayee(ctx, p); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionPayeeAdded, p.ID.String(), map[string]any{
			"customer_id": p.CustomerID.String(),
		})
	})
	return out, err
}

// GetPayee returns a payee, deleted or not, or ErrNotFound.
func (s *Store) GetPayee(ctx context.Context, id db.Identity, payeeID uuid.UUID) (Payee, error) {
	var out Payee
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetPayee(ctx, payeeID)
		return err
	})
	return out, err
}

// ListPayees returns a customer's live payees, newest first.
func (s *Store) ListPayees(ctx context.Context, id db.Identity, customerID uuid.UUID) ([]Payee, error) {
	var out []Payee
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListPayees(ctx, customerID)
		return err
	})
	return out, err
}

// ScreeningStatus is a payee's sanctions screening result.
type ScreeningStatus = sqlcgen.PaymentsScreeningStatus

// RecordPayeeScreening stores a screening result for a live payee and its
// audit row.
func (s *Store) RecordPayeeScreening(ctx context.Context, id db.Identity, payeeID uuid.UUID, status ScreeningStatus, listVersion string) (Payee, error) {
	var out Payee
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.RecordPayeeScreening(ctx, sqlcgen.RecordPayeeScreeningParams{
			ID: payeeID, ScreeningStatus: status,
			ScreeningListVersion: pgtype.Text{String: listVersion, Valid: true},
		})
		if err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionPayeeScreened, payeeID.String(), map[string]any{
			"status": string(status), "list_version": listVersion,
		})
	})
	return out, err
}

// DeletePayee soft-deletes the customer's live payee and records its audit
// row. ErrNotFound if there is none.
func (s *Store) DeletePayee(ctx context.Context, id db.Identity, customerID, payeeID uuid.UUID) (Payee, error) {
	var out Payee
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.DeletePayee(ctx, sqlcgen.DeletePayeeParams{ID: payeeID, CustomerID: customerID})
		if err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionPayeeDeleted, payeeID.String(), map[string]any{
			"customer_id": customerID.String(),
		})
	})
	return out, err
}
