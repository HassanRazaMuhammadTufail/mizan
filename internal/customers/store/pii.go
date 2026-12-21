package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Audit actions for personal data (P2.8).
const (
	// ActionPiiRevealed is one RevealCustomerPii read: subject the customer,
	// details the purpose and case reference. Never the data itself.
	ActionPiiRevealed = "pii.revealed"
	// ActionContactAnonymised is written by customers.anonymise_contact().
	ActionContactAnonymised = "customer.contact_anonymised"
)

var (
	// ErrSubjectBound is returned by CreateCustomer when another customer is
	// already bound to the identity subject.
	ErrSubjectBound = errors.New("store: identity subject already bound to a customer")
	// ErrRevealCapReached is returned by RevealCustomer when the person has
	// used today's allowance. Nothing is read or recorded.
	ErrRevealCapReached = errors.New("store: daily reveal allowance used")
)

// CustomerIDBySubject returns the customer bound to a customer identity
// subject, or ErrNotFound. It reads only that customer's id.
func (s *Store) CustomerIDBySubject(ctx context.Context, id db.Identity, subject string) (uuid.UUID, error) {
	var out uuid.UUID
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetCustomerIDBySubject(ctx, pgtype.Text{String: subject, Valid: true})
		return err
	})
	return out, err
}

// CustomerPii is a customer's full personal data with the Emirates ID still
// sealed.
type CustomerPii = sqlcgen.GetCustomerPiiRow

// Reveal is one RevealCustomerPii read.
type Reveal struct {
	CustomerID uuid.UUID
	Purpose    string // a purpose code, e.g. "sanctions_review"
	CaseRef    string
	// Since is the start of the person's current day; Cap is how many reveals
	// they may make from then on.
	Since time.Time
	Cap   int
}

// RevealCustomer reads a customer's personal data and records the read, in
// one transaction: under the audit chain lock it counts the person's
// reveals since r.Since, refuses with ErrRevealCapReached at r.Cap, reads
// the row (ErrNotFound: nothing recorded) and writes the pii.revealed audit
// row. It returns the row and how many reveals are left today.
func (s *Store) RevealCustomer(ctx context.Context, id db.Identity, r Reveal) (CustomerPii, int, error) {
	var out CustomerPii
	left := 0
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		if err := q.LockPiiReveals(ctx); err != nil {
			return err
		}
		n, err := q.CountPiiReveals(ctx, sqlcgen.CountPiiRevealsParams{Actor: id.Actor,
			Since: pgtype.Timestamptz{Time: r.Since, Valid: true}})
		if err != nil {
			return err
		}
		if n >= int64(r.Cap) {
			return ErrRevealCapReached
		}
		if out, err = q.GetCustomerPii(ctx, r.CustomerID); err != nil {
			return err
		}
		left = r.Cap - int(n) - 1
		// Ids and codes only.
		return s.audit.Record(ctx, tx, ActionPiiRevealed, r.CustomerID.String(), map[string]any{
			"purpose":  r.Purpose,
			"case_ref": r.CaseRef,
		})
	})
	return out, left, err
}

// AnonymiseContact replaces a closed customer's mobile and email with
// placeholders (customers.anonymise_contact()). It returns ErrNotFound for
// no such customer; a customer who is not closed is refused by the database
// (CHANGE_NOT_ALLOWED). Repeating it changes nothing.
func (s *Store) AnonymiseContact(ctx context.Context, id db.Identity, customerID uuid.UUID) error {
	return s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		found, err := q.AnonymiseContact(ctx, customerID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return nil
	})
}
