// Package store is the customers service's data access. Every method runs in
// one transaction that carries the caller's identity (db.WithIdentity), and
// every write records its audit row (audit.Recorder, schema "customers") in
// that same transaction, so the change and its audit row commit or roll back
// together. Postgres errors come back as the API's statuses (customerserr).
//
// The store never sees an Emirates ID number: it takes and returns the
// envelope and the blind index the service computed.
//
// The queries live in queries/*.sql and are compiled by sqlc into sqlcgen.
package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Schema is the customers database schema, and the audit log's.
const Schema = "customers"

// Audit actions the store records.
const (
	ActionCustomerCreated = "customer.created"
	ActionKycSubmitted    = "kyc.submitted"
	ActionKycVerified     = "kyc.verified"
	ActionKycRejected     = "kyc.rejected"
	ActionKycExpired      = "kyc.expired"
	ActionCustomerActive  = "customer.activated"
	ActionCustomerSuspend = "customer.suspended"
	ActionAccountOpened   = "customer.account_opened"
)

var (
	// ErrNotFound is returned when a single-row lookup finds nothing.
	ErrNotFound = errors.New("store: not found")
	// ErrIdempotencyKeyExists is returned by CreateCustomer when the
	// (service, key) pair is already recorded, including when a concurrent
	// request won the race. The caller reads the stored customer and
	// compares request hashes.
	ErrIdempotencyKeyExists = errors.New("store: idempotency key already used")
	// ErrDuplicateEmiratesID is returned by CreateCustomer when another
	// customer has the same blind index under any version checked.
	ErrDuplicateEmiratesID = errors.New("store: Emirates ID number already registered")
)

// Store reads and writes the customers database as the app role.
type Store struct {
	pool  *pgxpool.Pool
	audit audit.Recorder
}

// New returns a Store over a pool connected as a member of
// mizan_customers_app.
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
	if pe.Code == "23505" {
		switch pe.Constraint {
		case "customers_idempotency_per_service":
			return ErrIdempotencyKeyExists
		case "customers_emirates_id_index_key":
			return ErrDuplicateEmiratesID
		case "customers_identity_subject_key":
			return ErrSubjectBound
		case "kyc_idempotency_per_service", "change_idempotency_per_service":
			return ErrIdempotencyKeyExists
		}
	}
	return customerserr.FromPg(pe)
}

// NewCustomer is what CreateCustomer inserts. CreateService is not in it:
// the database takes it from mizan.service.
type NewCustomer = sqlcgen.InsertCustomerParams

// Created is what the database filled in for a new customer.
type Created = sqlcgen.InsertCustomerRow

// Customer is a customer as GetCustomer reads it, without the Emirates ID
// envelope. KycState is "" when no KYC record exists.
type Customer = sqlcgen.GetCustomerRow

// IndexVersionsInUse returns the blind index key versions customers are
// indexed under, oldest first.
func (s *Store) IndexVersionsInUse(ctx context.Context, id db.Identity) ([]int32, error) {
	var out []int32
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.IndexVersionsInUse(ctx)
		return err
	})
	return out, err
}

// CustomerIDByIdempotencyKey returns the customer the calling service
// created with key, or ErrNotFound.
func (s *Store) CustomerIDByIdempotencyKey(ctx context.Context, id db.Identity, key string) (uuid.UUID, error) {
	var out uuid.UUID
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetCustomerIDByIdempotencyKey(ctx, sqlcgen.GetCustomerIDByIdempotencyKeyParams{
			Service: id.Service, IdempotencyKey: key,
		})
		return err
	})
	return out, err
}

// CreateCustomer inserts a customer and its audit row in one transaction.
// It first refuses the number if any customer has one of dupIndexes (the
// same number's blind index under each key version in use), then relies on
// the unique (version, MAC) constraint for a concurrent insert under the
// same version.
func (s *Store) CreateCustomer(ctx context.Context, id db.Identity, p NewCustomer, dupIndexes []envelope.Index) (Created, error) {
	var out Created
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		for _, ix := range dupIndexes {
			ids, err := q.FindCustomerByEmiratesIDIndex(ctx, sqlcgen.FindCustomerByEmiratesIDIndexParams{
				IndexVersion: int32(ix.KeyVersion), //nolint:gosec // transit key versions are small positive integers
				IndexMac:     ix.MAC,
			})
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				return ErrDuplicateEmiratesID
			}
		}
		var err error
		out, err = q.InsertCustomer(ctx, p)
		if err != nil {
			return err
		}
		// Ids and codes only: never PII in audit details.
		if err := s.audit.Record(ctx, tx, ActionCustomerCreated, p.ID.String(), map[string]any{
			"status":            string(out.Status),
			"tier":              out.Tier,
			"index_key_version": p.EmiratesIDIndexVersion,
		}); err != nil {
			return err
		}
		return emit(ctx, tx, p.ID, TypeCustomerCreated, &eventsv1.CustomerCreated{
			CustomerId: p.ID.String(), Status: string(out.Status), Tier: out.Tier})
	})
	return out, err
}

// GetCustomer returns a customer without the Emirates ID envelope, or
// ErrNotFound.
func (s *Store) GetCustomer(ctx context.Context, id db.Identity, customerID uuid.UUID) (Customer, error) {
	var out Customer
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.GetCustomer(ctx, customerID)
		return err
	})
	return out, err
}
