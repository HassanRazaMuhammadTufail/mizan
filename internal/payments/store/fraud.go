package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The fraud rules' records (migration 00005, P3.8).

var (
	// ErrStepUpSpent is returned by RecordFraudDecision when the step-up it
	// names has already answered another payment.
	ErrStepUpSpent = errors.New("store: step-up already used")
	// ErrFraudRule is raised by the database (MP014): a decision for a
	// payment that is not a created internal or outbound one, a step-up
	// that does not answer a step-up refusal of the same customer, or an
	// approval without an 'allow' decision.
	ErrFraudRule = errors.New("store: fraud decision rule")
)

// FraudDecision is a payment's recorded fraud decision.
type FraudDecision = sqlcgen.PaymentsFraudDecision

// Fraud outcomes as recorded (fraud.Outcome.String()).
const (
	FraudAllow  = "allow"
	FraudStepUp = "step_up"
	FraudReview = "review"
	FraudBlock  = "block"
)

// NewFraudDecision is what RecordFraudDecision inserts. Reasons is the JSON
// array of the decision's reasons: rule ids, codes and numbers only.
type NewFraudDecision struct {
	PaymentID     uuid.UUID
	Outcome       string
	ReasonCodes   []string
	Reasons       []byte
	Escalated     bool
	ConfigVersion string
	// StepUpPaymentID is the payment whose step-up refusal this payment's
	// step-up answered; uuid.Nil if none.
	StepUpPaymentID uuid.UUID
}

// RecordFraudDecision records a payment's decision once and returns the
// recorded one: if the payment already has a decision (another attempt, or
// one before a crash), that decision is returned and d is dropped, so a
// payment is decided once.
func (s *Store) RecordFraudDecision(ctx context.Context, id db.Identity, d NewFraudDecision) (FraudDecision, error) {
	var out FraudDecision
	codes := d.ReasonCodes
	if codes == nil {
		codes = []string{}
	}
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		p := sqlcgen.InsertFraudDecisionParams{PaymentID: d.PaymentID, Outcome: d.Outcome, ReasonCodes: codes,
			Reasons: d.Reasons, Escalated: d.Escalated, ConfigVersion: d.ConfigVersion}
		if d.StepUpPaymentID != uuid.Nil {
			p.StepUpPaymentID = pgtype.UUID{Bytes: d.StepUpPaymentID, Valid: true}
		}
		out, err = q.InsertFraudDecision(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			out, err = q.GetFraudDecision(ctx, d.PaymentID)
		}
		return err
	})
	return out, err
}

// GetFraudDecision returns a payment's fraud decision or ErrNotFound.
func (s *Store) GetFraudDecision(ctx context.Context, id db.Identity, paymentID uuid.UUID) (FraudDecision, error) {
	var out FraudDecision
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetFraudDecision(ctx, paymentID)
		return err
	})
	return out, err
}

// FraudActivity is one earlier payment of a customer, as the fraud rules
// read it.
type FraudActivity struct {
	At          time.Time
	AmountMinor int64
	// Outbound is true for what the customer paid (internal, outbound).
	Outbound       bool
	PayeeID        uuid.UUID // uuid.Nil if none
	PayeeCreatedAt time.Time
}

// ListFraudActivity returns the customer's payments created in [since,
// before) that were not rejected or voided, oldest first, at most maxRows.
func (s *Store) ListFraudActivity(ctx context.Context, id db.Identity, customerID uuid.UUID, since, before time.Time, maxRows int32) ([]FraudActivity, error) {
	var out []FraudActivity
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListFraudActivity(ctx, sqlcgen.ListFraudActivityParams{
			CustomerID: pgtype.UUID{Bytes: customerID, Valid: true},
			Since:      pgtype.Timestamptz{Time: since, Valid: true}, Before: pgtype.Timestamptz{Time: before, Valid: true},
			MaxRows: maxRows,
		})
		if err != nil {
			return err
		}
		out = make([]FraudActivity, 0, len(rows))
		for _, r := range rows {
			a := FraudActivity{At: r.CreatedAt.Time, AmountMinor: r.AmountMinor,
				Outbound: r.Kind == KindInternal || r.Kind == KindOutbound}
			if r.PayeeID.Valid {
				a.PayeeID, a.PayeeCreatedAt = r.PayeeID.Bytes, r.PayeeCreatedAt.Time
			}
			out = append(out, a)
		}
		return nil
	})
	return out, err
}

// LastFraudActivity returns when the customer's latest payment created
// before t was made (not rejected or voided), and false if there is none.
func (s *Store) LastFraudActivity(ctx context.Context, id db.Identity, customerID uuid.UUID, before time.Time) (time.Time, bool, error) {
	var last pgtype.Timestamptz
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		last, err = q.LastFraudActivity(ctx, sqlcgen.LastFraudActivityParams{
			CustomerID: pgtype.UUID{Bytes: customerID, Valid: true}, Before: pgtype.Timestamptz{Time: before, Valid: true}})
		return err
	})
	return last.Time, last.Valid, err
}

// PayeePaidBefore reports whether the payee has a payment other than
// paymentID that was not rejected or voided.
func (s *Store) PayeePaidBefore(ctx context.Context, id db.Identity, payeeID, paymentID uuid.UUID) (bool, error) {
	var paid bool
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		paid, err = q.PayeePaidBefore(ctx, sqlcgen.PayeePaidBeforeParams{
			PayeeID: pgtype.UUID{Bytes: payeeID, Valid: true}, PaymentID: paymentID})
		return err
	})
	return paid, err
}
