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
	// ErrAlreadyApproved is returned when another worker approved the
	// payment first; read the approval with GetApproval.
	ErrAlreadyApproved = errors.New("store: payment already approved")
	// ErrInvalid is a CHECK or foreign key violation: a bug in the caller's
	// validation, never a client-visible detail.
	ErrInvalid = errors.New("store: invalid row")
	// ErrSingleLimit is raised by the database when approving a payment
	// above the single payment limit (MP009).
	ErrSingleLimit = errors.New("store: single payment limit exceeded")
	// ErrDailyLimit is raised when the day's approved total would pass the
	// daily outflow limit (MP010).
	ErrDailyLimit = errors.New("store: daily outflow limit exceeded")
	// ErrMonthlyLimit is raised when the month's approved total would pass
	// the monthly outflow limit (MP011).
	ErrMonthlyLimit = errors.New("store: monthly outflow limit exceeded")
	// ErrApprovalNotAllowed is raised by the database (MP012): the payment
	// is not a created internal or outbound payment, or an internal payment
	// would settle without an approval.
	ErrApprovalNotAllowed = errors.New("store: approval not allowed")
	// ErrRefusalRule is raised by the database (MP015): a payment whose
	// refusal is recorded can only be voided, and a held one is voided only
	// after that (or on the rail's RJCT).
	ErrRefusalRule = errors.New("store: a refused payment can only be voided, and only once its refusal is recorded")
	// ErrInboundRule is raised by the database (MP013): an inbound payment
	// credited without a clear screening, held without a potential match,
	// or a pacs.004 owed for a payment that is not a rejected inbound one.
	ErrInboundRule = errors.New("store: inbound decision not allowed")
)

// Store reads and writes the payments database as the app role.
type Store struct {
	pool  *pgxpool.Pool
	audit audit.Recorder
	// refKey makes the references events give accounts at other banks
	// (WithCounterpartyKey).
	refKey []byte
}

// New returns a Store over a pool connected as a member of
// mizan_payments_app. Without WithCounterpartyKey, internal transfers
// settle and publish as usual, but settling a payment with an account at
// another bank fails with ErrNoCounterpartyKey.
func New(pool *pgxpool.Pool, opts ...Option) (*Store, error) {
	rec, err := audit.NewRecorder(Schema)
	if err != nil {
		return nil, err
	}
	s := &Store{pool: pool, audit: rec}
	for _, o := range opts {
		if err := o(s); err != nil {
			return nil, err
		}
	}
	return s, nil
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
		case "payment_approvals_pkey":
			return ErrAlreadyApproved
		case "fraud_decisions_step_up_payment_id_key":
			return ErrStepUpSpent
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
	case "MP009":
		return ErrSingleLimit
	case "MP010":
		return ErrDailyLimit
	case "MP011":
		return ErrMonthlyLimit
	case "MP012":
		return ErrApprovalNotAllowed
	case "MP013":
		return ErrInboundRule
	case "MP014":
		return ErrFraudRule
	case "MP015":
		return ErrRefusalRule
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
	// Approval records that a payment passed the debtor's limits.
	Approval = sqlcgen.PaymentsPaymentApproval
	// PaymentKind is the database enum of payment kinds.
	PaymentKind = sqlcgen.PaymentsPaymentKind
	// PaymentState is the database enum of payment states.
	PaymentState = sqlcgen.PaymentsPaymentState
	// InboundReturn is a pacs.004 Mizan owes the rail for an inbound
	// payment it did not credit.
	InboundReturn = sqlcgen.PaymentsInboundReturn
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

// ListStaleKeys returns up to limit keys of any service still in progress
// whose attempt has held them since before staleBefore, oldest first: for
// recovery, which finishes them as the service that claimed them.
func (s *Store) ListStaleKeys(ctx context.Context, id db.Identity, staleBefore time.Time, limit int32) ([]IdempotencyKey, error) {
	var out []IdempotencyKey
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListStaleKeys(ctx, sqlcgen.ListStaleKeysParams{
			StaleBefore: pgtype.Timestamptz{Time: staleBefore, Valid: true}, MaxRows: limit,
		})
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
// transition table and the set-once fields. A move to settled writes its
// payment.settled event to the outbox in the same transaction (events.go).
func (s *Store) TransitionPayment(ctx context.Context, id db.Identity, t Transition, f *Finish) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.TransitionPayment(ctx, t)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		if err != nil {
			return err
		}
		if err := s.afterTransition(ctx, tx, q, out); err != nil || f == nil {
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

// RailStatusUpdate is what SetRailStatus records.
type RailStatusUpdate = sqlcgen.SetRailStatusParams

// RailStatus is the database enum of pacs.002 statuses.
type RailStatus = sqlcgen.PaymentsRailStatus

// pacs.002 statuses, re-exported for callers.
const (
	RailACCP = sqlcgen.PaymentsRailStatusACCP
	RailPDNG = sqlcgen.PaymentsRailStatusPDNG
	RailACSC = sqlcgen.PaymentsRailStatusACSC
	RailRJCT = sqlcgen.PaymentsRailStatusRJCT
)

// RecordRefusal records that a held outbound payment was refused, and why,
// before its hold is released. From then on the database lets it only be
// voided. ErrStaleState if it is no longer held, is refused already, or has
// a rail status: read it again.
func (s *Store) RecordRefusal(ctx context.Context, id db.Identity, paymentID uuid.UUID, reason string) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.RecordRefusal(ctx, sqlcgen.RecordRefusalParams{ID: paymentID, RefusedReason: reason})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		return err
	})
	return out, err
}

// RecordHoldRefusal records that a created outbound payment is refused, and
// why, together with the hold that was placed for it, before that hold is
// released (00008): the database refused created -> held because the payee
// changed after the check. From then on the database lets it only be
// rejected, for that reason. ErrStaleState if it is no longer created or is
// refused already: read it again.
func (s *Store) RecordHoldRefusal(ctx context.Context, id db.Identity, paymentID, holdID uuid.UUID, reason string) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.RecordHoldRefusal(ctx, sqlcgen.RecordHoldRefusalParams{ID: paymentID, LedgerHoldID: holdID, RefusedReason: reason})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		return err
	})
	return out, err
}

// SetRailStatus records a pacs.002 status on an outbound payment that is
// in state and not refused (ErrStaleState otherwise), without changing
// state. Recording the status a payment already
// has is a no-op; replacing a final one (ACSC, RJCT) is ErrImmutable.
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

// KeyForPayment returns the idempotency key a payment was created with,
// whichever service claimed it, or ErrNotFound.
func (s *Store) KeyForPayment(ctx context.Context, id db.Identity, paymentID uuid.UUID) (IdempotencyKey, error) {
	var out IdempotencyKey
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetIdempotencyKeyForPayment(ctx, pgtype.UUID{Bytes: paymentID, Valid: true})
		return err
	})
	return out, err
}

// PageCursor is where a page of ListCustomerPayments starts: after the
// payment with this creation time and id. The zero value is the first page.
type PageCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// ListCustomerPayments returns up to limit payments the customer made, or
// received into one of accountIDs, newest first, after the cursor.
func (s *Store) ListCustomerPayments(ctx context.Context, id db.Identity, customerID uuid.UUID, accountIDs []uuid.UUID,
	after PageCursor, limit int32,
) ([]Payment, error) {
	if accountIDs == nil {
		accountIDs = []uuid.UUID{}
	}
	var out []Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListCustomerPayments(ctx, sqlcgen.ListCustomerPaymentsParams{
			CustomerID: pgtype.UUID{Bytes: customerID, Valid: true}, AccountIds: accountIDs,
			After:           after.ID != uuid.Nil,
			BeforeCreatedAt: pgtype.Timestamptz{Time: after.CreatedAt, Valid: true},
			BeforeID:        after.ID, MaxRows: limit,
		})
		return err
	})
	return out, err
}

// ReconPayment is a payment as reconciliation reads it: no counterparty,
// customer, account or reference columns.
type ReconPayment = sqlcgen.ListPaymentsForReconciliationRow

// ListPaymentsForReconciliation returns up to limit payments with one of
// uetrs or ids, the payments those return and their returns, in id order
// after afterID (uuid.Nil for the first page).
func (s *Store) ListPaymentsForReconciliation(ctx context.Context, id db.Identity, uetrs []string, ids []uuid.UUID,
	afterID uuid.UUID, limit int32,
) ([]ReconPayment, error) {
	if uetrs == nil {
		uetrs = []string{}
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	var out []ReconPayment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListPaymentsForReconciliation(ctx, sqlcgen.ListPaymentsForReconciliationParams{
			Uetrs: uetrs, Ids: ids, AfterID: afterID, MaxRows: limit,
		})
		return err
	})
	return out, err
}

// Limits are the debtor's limits in the payment's currency, in minor units.
type Limits struct {
	Single, Daily, Monthly int64
}

// Approve records that a created internal or outbound payment is within
// the customer's limits, counting every approved payment of theirs today
// and this month (Asia/Dubai, database clock) that was not rejected or
// voided. Approvals of one customer are serialised by the database, so
// concurrent payments cannot together pass a limit. It returns
// ErrSingleLimit, ErrDailyLimit or ErrMonthlyLimit, and nothing is
// written. If the payment is already approved it returns that approval:
// the decision is never taken twice.
func (s *Store) Approve(ctx context.Context, id db.Identity, paymentID uuid.UUID, l Limits) (Approval, error) {
	if a, err := s.GetApproval(ctx, id, paymentID); !errors.Is(err, ErrNotFound) {
		return a, err
	}
	var out Approval
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.InsertApproval(ctx, sqlcgen.InsertApprovalParams{
			PaymentID: paymentID, SingleLimitMinor: l.Single, DailyLimitMinor: l.Daily, MonthlyLimitMinor: l.Monthly,
		})
		return err
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		// Another worker may have approved it (and even settled it) first;
		// its insert then counts towards this one's limits or trips the
		// primary key. Its decision is the answer.
		if a, gerr := s.GetApproval(ctx, id, paymentID); gerr == nil {
			return a, nil
		}
	}
	return out, err
}

// GetApproval returns a payment's approval or ErrNotFound.
func (s *Store) GetApproval(ctx context.Context, id db.Identity, paymentID uuid.UUID) (Approval, error) {
	var out Approval
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetApproval(ctx, paymentID)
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

// ---------------------------------------------------------------------------
// Inbound payments and returns (P3.6)
// ---------------------------------------------------------------------------

// Screening is a screening result and the list version that produced it.
type Screening struct {
	Status      ScreeningStatus
	ListVersion string
}

func (sc *Screening) null() (sqlcgen.NullPaymentsScreeningStatus, pgtype.Text) {
	if sc == nil {
		return sqlcgen.NullPaymentsScreeningStatus{}, pgtype.Text{}
	}
	return sqlcgen.NullPaymentsScreeningStatus{PaymentsScreeningStatus: sc.Status, Valid: true},
		pgtype.Text{String: sc.ListVersion, Valid: true}
}

// InboundDecision is what is recorded on a created inbound payment before
// the ledger is called: the debtor's screening and the Mizan customer and
// account to credit.
type InboundDecision struct {
	CustomerID, AccountID uuid.UUID
	Screening             Screening
}

// RecordInboundDecision records d on a created, undecided inbound payment.
// ErrStaleState if the payment is not one (decided, or moved on).
func (s *Store) RecordInboundDecision(ctx context.Context, id db.Identity, paymentID uuid.UUID, d InboundDecision) (Payment, error) {
	var out Payment
	st, lv := d.Screening.null()
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.RecordInboundDecision(ctx, sqlcgen.RecordInboundDecisionParams{
			ID: paymentID, CustomerID: pgtype.UUID{Bytes: d.CustomerID, Valid: true},
			CreditorAccountID: pgtype.UUID{Bytes: d.AccountID, Valid: true},
			ScreeningStatus:   st, ScreeningListVersion: lv,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		return err
	})
	return out, err
}

// RejectInbound moves a created inbound payment to rejected with reason
// (recording sc if not nil) and records the pacs.004 it owes the rail with
// returnCode, in one transaction. ErrStaleState if it is not created.
func (s *Store) RejectInbound(ctx context.Context, id db.Identity, paymentID uuid.UUID, reason, returnCode string, sc *Screening) (Payment, InboundReturn, error) {
	var (
		out Payment
		ret InboundReturn
	)
	st, lv := sc.null()
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.RejectInbound(ctx, sqlcgen.RejectInboundParams{ID: paymentID,
			Reason: pgtype.Text{String: reason, Valid: true}, ScreeningStatus: st, ScreeningListVersion: lv})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		if err != nil {
			return err
		}
		ret, err = q.InsertInboundReturn(ctx, sqlcgen.InsertInboundReturnParams{PaymentID: paymentID, ReasonCode: returnCode})
		return err
	})
	return out, ret, err
}

// GetInboundReturn returns the pacs.004 owed for an inbound payment, or
// ErrNotFound.
func (s *Store) GetInboundReturn(ctx context.Context, id db.Identity, paymentID uuid.UUID) (InboundReturn, error) {
	var out InboundReturn
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetInboundReturn(ctx, paymentID)
		return err
	})
	return out, err
}

// ListDueInboundReturns returns up to limit pacs.004 messages the rail has
// not answered, recorded before before, oldest first.
func (s *Store) ListDueInboundReturns(ctx context.Context, id db.Identity, before time.Time, limit int32) ([]InboundReturn, error) {
	var out []InboundReturn
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListDueInboundReturns(ctx, sqlcgen.ListDueInboundReturnsParams{
			CreatedBefore: pgtype.Timestamptz{Time: before, Valid: true}, MaxRows: limit})
		return err
	})
	return out, err
}

// MarkInboundReturn records the rail's answer to a pacs.004: accepted
// (refusedStatus 0) or refused with that HTTP status. Final; ErrStaleState
// if it was already answered.
func (s *Store) MarkInboundReturn(ctx context.Context, id db.Identity, paymentID uuid.UUID, refusedStatus int32) (InboundReturn, error) {
	var out InboundReturn
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		if refusedStatus == 0 {
			out, err = q.MarkInboundReturnSent(ctx, paymentID)
		} else {
			out, err = q.MarkInboundReturnRefused(ctx, sqlcgen.MarkInboundReturnRefusedParams{PaymentID: paymentID,
				RailRefusedStatus: pgtype.Int4{Int32: refusedStatus, Valid: true}})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		return err
	})
	return out, err
}

// GetLiveReturn returns the return of a payment that is not rejected, or
// ErrNotFound.
func (s *Store) GetLiveReturn(ctx context.Context, id db.Identity, originalID uuid.UUID) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetLiveReturn(ctx, pgtype.UUID{Bytes: originalID, Valid: true})
		return err
	})
	return out, err
}

// SettleReturn records a posted return (created -> settled with its
// ledger transaction) and moves the payment it returns from settled to
// returned, in one transaction, with the return's payment.settled event.
func (s *Store) SettleReturn(ctx context.Context, id db.Identity, ret Payment, ledgerTxnID uuid.UUID) (Payment, error) {
	var out Payment
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.TransitionPayment(ctx, Transition{ID: ret.ID, FromState: StateCreated, ToState: StateSettled,
			LedgerTxnID: pgtype.UUID{Bytes: ledgerTxnID, Valid: true}})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		if err != nil {
			return err
		}
		_, err = q.TransitionPayment(ctx, Transition{ID: ret.OriginalPaymentID.Bytes, FromState: StateSettled,
			ToState: StateReturned})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStaleState
		}
		if err != nil {
			return err
		}
		return s.afterTransition(ctx, tx, q, out)
	})
	return out, err
}

// ---------------------------------------------------------------------------
// Payees (P3.7)
// ---------------------------------------------------------------------------

// GetLivePayeeByIBAN returns the customer's live payee with the IBAN, or
// ErrNotFound.
func (s *Store) GetLivePayeeByIBAN(ctx context.Context, id db.Identity, customerID uuid.UUID, ibanStr string) (Payee, error) {
	var out Payee
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetLivePayeeByIBAN(ctx, sqlcgen.GetLivePayeeByIBANParams{CustomerID: customerID, Iban: ibanStr})
		return err
	})
	return out, err
}

// PayeeAnswer turns the payee AddPayeeOnce stored into the answer to store
// on the key: OK, or a refusal (Code not 0) that is itself the answer.
type PayeeAnswer func(Payee) (Response, error)

// AddPayeeOnce adds a screened payee under an idempotency key, in ONE
// transaction: it claims the key, inserts the payee, records its screening
// (a confirmed match is soft-deleted at once, so it can never be paid),
// writes the audit rows and finishes the key with answer's response. There
// is no external call, so nothing is ever left in progress. If the key
// exists the transaction does nothing and Begun says Replay (or
// InProgress, or ErrIdempotencyKeyReused). ErrDuplicatePayee if the
// customer already has a live payee with the IBAN; nothing is written.
func (s *Store) AddPayeeOnce(ctx context.Context, id db.Identity, c Claim, p NewPayee, sc Screening, answer PayeeAnswer) (Begun, Payee, error) {
	var (
		out   Begun
		payee Payee
	)
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		_, err := q.ClaimIdempotencyKey(ctx, sqlcgen.ClaimIdempotencyKeyParams{
			ClientID: c.ClientID, Key: c.Key, Operation: c.Operation, RequestHash: c.RequestHash,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			k, err := q.GetIdempotencyKey(ctx, sqlcgen.GetIdempotencyKeyParams{ClientID: c.ClientID, Key: c.Key})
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
		}
		if err != nil {
			return err
		}
		if payee, err = q.InsertPayee(ctx, p); err != nil {
			return err
		}
		if err := s.audit.Record(ctx, tx, ActionPayeeAdded, p.ID.String(), map[string]any{
			"customer_id": p.CustomerID.String(),
		}); err != nil {
			return err
		}
		if payee, err = q.RecordPayeeScreening(ctx, sqlcgen.RecordPayeeScreeningParams{
			ID: p.ID, ScreeningStatus: sc.Status, ScreeningListVersion: pgtype.Text{String: sc.ListVersion, Valid: true},
		}); err != nil {
			return err
		}
		if err := s.audit.Record(ctx, tx, ActionPayeeScreened, p.ID.String(), map[string]any{
			"status": string(sc.Status), "list_version": sc.ListVersion,
		}); err != nil {
			return err
		}
		if sc.Status == sqlcgen.PaymentsScreeningStatusConfirmedMatch {
			if payee, err = q.DeletePayee(ctx, sqlcgen.DeletePayeeParams{ID: p.ID, CustomerID: p.CustomerID}); err != nil {
				return err
			}
			if err := s.audit.Record(ctx, tx, ActionPayeeDeleted, p.ID.String(), map[string]any{
				"customer_id": p.CustomerID.String(), "reason": "sanctions_match",
			}); err != nil {
				return err
			}
		}
		r, err := answer(payee)
		if err != nil {
			return err
		}
		state := KeyCompleted
		if r.Code != 0 {
			state = KeyFailed
		}
		k, err := s.finish(ctx, q, c.KeyRef, state, r)
		out = Begun{Outcome: Claimed, Key: k}
		return err
	})
	return out, payee, err
}
