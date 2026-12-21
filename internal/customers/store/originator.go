package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// ActionPaymentOriginator is one GetPaymentOriginator call (issue #128):
// subject the customer, details the purpose, the payment, the account and
// the outcome. Never the name or the IBAN.
const ActionPaymentOriginator = "pii.payment_originator"

// PurposePaymentOriginator is the purpose recorded with every originator
// read.
const PurposePaymentOriginator = "payment_originator"

// Outcomes of an originator read, as recorded in the audit row. Disclosed
// is the only one that returns data; the others are refusals.
const (
	OriginatorDisclosed         = "disclosed"
	OriginatorCustomerNotFound  = "customer_not_found"
	OriginatorAccountNotFound   = "account_not_found"
	OriginatorKycNotVerified    = "kyc_not_verified"
	OriginatorCustomerPending   = "customer_pending"
	OriginatorCustomerSuspended = "customer_suspended"
	OriginatorCustomerFrozen    = "customer_frozen"
	OriginatorCustomerClosed    = "customer_closed"
)

// OriginatorRead is one GetPaymentOriginator call.
type OriginatorRead struct {
	CustomerID uuid.UUID
	AccountID  uuid.UUID // the ledger account id
	PaymentID  uuid.UUID
	Now        time.Time // a verified KYC record must not have lapsed by then
}

// Originator is the answer: Outcome, and for OriginatorDisclosed the
// customer's name for the payment message and the account's IBAN.
// FullName is rail-safe (issue #168): the stored legal name, which may be
// up to 200 characters, shortened to the 140 a pacs.008 Dbtr/Nm carries by
// iso20022.TruncateName; NameTruncated says whether it was. The stored name
// is never changed.
type Originator struct {
	Outcome       string
	FullName      string
	IBAN          string
	NameTruncated bool
}

// PaymentOriginator reads what an outbound payment's originator block
// needs and records the read, in one transaction: the customer, the
// account (it must be theirs), the latest KYC record, then the
// pii.payment_originator audit row with the outcome. A refusal is an
// outcome, not an error, so its audit row commits too. Errors are a read
// or the audit write that failed; nothing is recorded then.
func (s *Store) PaymentOriginator(ctx context.Context, id db.Identity, r OriginatorRead) (Originator, error) {
	var out Originator
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = readOriginator(ctx, q, r)
		if err != nil {
			return err
		}
		// Ids and codes only.
		details := map[string]any{
			"purpose":           PurposePaymentOriginator,
			"payment_id":        r.PaymentID.String(),
			"ledger_account_id": r.AccountID.String(),
			"outcome":           out.Outcome,
		}
		if out.Outcome == OriginatorDisclosed {
			details["name_truncated"] = out.NameTruncated
		}
		return s.audit.Record(ctx, tx, ActionPaymentOriginator, r.CustomerID.String(), details)
	})
	if err != nil {
		return Originator{}, err
	}
	return out, nil
}

func readOriginator(ctx context.Context, q *sqlcgen.Queries, r OriginatorRead) (Originator, error) {
	c, err := q.GetOriginatorCustomer(ctx, r.CustomerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Originator{Outcome: OriginatorCustomerNotFound}, nil
	}
	if err != nil {
		return Originator{}, err
	}
	iban, err := q.GetOriginatorAccountIBAN(ctx, sqlcgen.GetOriginatorAccountIBANParams{
		CustomerID: r.CustomerID, LedgerAccountID: r.AccountID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Originator{Outcome: OriginatorAccountNotFound}, nil
	}
	if err != nil {
		return Originator{}, err
	}
	switch c.Status {
	case sqlcgen.CustomersCustomerStatusClosed:
		return Originator{Outcome: OriginatorCustomerClosed}, nil
	case sqlcgen.CustomersCustomerStatusSuspended:
		if c.ScreeningStatus == sqlcgen.CustomersScreeningStatusConfirmedMatch {
			return Originator{Outcome: OriginatorCustomerFrozen}, nil
		}
		return Originator{Outcome: OriginatorCustomerSuspended}, nil
	case sqlcgen.CustomersCustomerStatusActive:
	default:
		return Originator{Outcome: OriginatorCustomerPending}, nil
	}
	k, err := q.GetLatestKycRecord(ctx, r.CustomerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Originator{Outcome: OriginatorKycNotVerified}, nil
	}
	if err != nil {
		return Originator{}, err
	}
	if k.State != sqlcgen.CustomersKycStateVerified || (k.ExpiresAt.Valid && !k.ExpiresAt.Time.After(r.Now)) {
		return Originator{Outcome: OriginatorKycNotVerified}, nil
	}
	name, truncated := iso20022.TruncateName(c.FullName)
	return Originator{Outcome: OriginatorDisclosed, FullName: name, IBAN: iban, NameTruncated: truncated}, nil
}
