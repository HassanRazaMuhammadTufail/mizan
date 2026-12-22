package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// KycRecord is one KYC submission. Zero times mean "not set".
type KycRecord struct {
	ID                uuid.UUID
	CustomerID        uuid.UUID
	Method            string
	State             string // pending, verified, rejected or expired
	DocumentExpiresOn time.Time
	SubmittedAt       time.Time
	DecidedAt         time.Time
	DecidedBy         string
	RejectionReason   string
	ExpiresAt         time.Time
	RequestHash       []byte
}

// KycLapsed reports whether a KYC record in state, with expiresAt (zero if
// none), no longer counts as verified at now: verified, and its expiry
// reached. The expiry job stores the state "expired" only on its next pass
// (MAINTENANCE_INTERVAL); every check that gates money movement asks this
// instead of the stored state alone (GetKycStatus, GetPaymentOriginator).
func KycLapsed(state string, expiresAt, now time.Time) bool {
	return state == string(sqlcgen.CustomersKycStateVerified) && !expiresAt.IsZero() && !expiresAt.After(now)
}

// EffectiveState is the record's state at now: expired once a verified
// record has reached its expiry, whether or not the expiry job has stored it.
func (k KycRecord) EffectiveState(now time.Time) string {
	if KycLapsed(k.State, k.ExpiresAt, now) {
		return string(sqlcgen.CustomersKycStateExpired)
	}
	return k.State
}

func kycFromRow(r sqlcgen.LockKycRecordRow) KycRecord {
	k := KycRecord{ID: r.ID, CustomerID: r.CustomerID, Method: string(r.Method), State: string(r.State),
		DecidedBy: r.DecidedBy.String, RejectionReason: r.RejectionReason.String, RequestHash: r.SubmitRequestHash}
	if r.DocumentExpiresOn.Valid {
		k.DocumentExpiresOn = r.DocumentExpiresOn.Time
	}
	if r.SubmittedAt.Valid {
		k.SubmittedAt = r.SubmittedAt.Time
	}
	if r.DecidedAt.Valid {
		k.DecidedAt = r.DecidedAt.Time
	}
	if r.ExpiresAt.Valid {
		k.ExpiresAt = r.ExpiresAt.Time
	}
	return k
}

// NewKyc is what SubmitKyc inserts. The state starts pending and the
// calling service comes from mizan.service.
type NewKyc struct {
	ID                uuid.UUID
	CustomerID        uuid.UUID
	DocumentExpiresOn time.Time
	IdempotencyKey    string
	RequestHash       []byte
}

// MethodEmiratesIDMock is the only KYC method so far.
const MethodEmiratesIDMock = "emirates_id_mock"

// InsertKyc records a pending KYC record and its audit row in one
// transaction. ErrIdempotencyKeyExists means the caller already used the
// key (including a concurrent request that won the race); the open-record
// rule gives KYC_ALREADY_OPEN.
func (s *Store) InsertKyc(ctx context.Context, id db.Identity, p NewKyc) (KycRecord, error) {
	var out KycRecord
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.InsertKycRecord(ctx, sqlcgen.InsertKycRecordParams{
			ID: p.ID, CustomerID: p.CustomerID, Method: sqlcgen.CustomersKycMethod(MethodEmiratesIDMock),
			DocumentExpiresOn:    pgtype.Date{Time: p.DocumentExpiresOn, Valid: true},
			SubmitIdempotencyKey: p.IdempotencyKey, SubmitRequestHash: p.RequestHash,
		})
		if err != nil {
			return err
		}
		out = kycFromRow(sqlcgen.LockKycRecordRow(r))
		return s.audit.Record(ctx, tx, ActionKycSubmitted, p.CustomerID.String(), map[string]any{
			"kyc_record_id": p.ID.String(), "method": MethodEmiratesIDMock,
		})
	})
	return out, err
}

// KycByIdempotencyKey returns the record the calling service submitted with
// key, or ErrNotFound.
func (s *Store) KycByIdempotencyKey(ctx context.Context, id db.Identity, key string) (KycRecord, error) {
	var out KycRecord
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetKycRecordByIdempotencyKey(ctx, sqlcgen.GetKycRecordByIdempotencyKeyParams{
			Service: id.Service, IdempotencyKey: key})
		out = kycFromRow(sqlcgen.LockKycRecordRow(r))
		return err
	})
	return out, err
}

// LatestKyc returns the customer's latest record, or ErrNotFound if none.
func (s *Store) LatestKyc(ctx context.Context, id db.Identity, customerID uuid.UUID) (KycRecord, error) {
	var out KycRecord
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetLatestKycRecord(ctx, customerID)
		out = kycFromRow(sqlcgen.LockKycRecordRow(r))
		return err
	})
	return out, err
}

// Decision is the outcome of an ID check on a pending record.
type Decision struct {
	RecordID uuid.UUID
	Verified bool
	// RejectionReason is a code (never free text) when not Verified.
	RejectionReason string
	// ExpiresAt is when a verified record lapses.
	ExpiresAt time.Time
	// DecidedBy is "system:<job>" or "user:<id>".
	DecidedBy string
	// Tier is the tier a verified customer is raised to, if still basic.
	Tier string
}

// Decided is what Decide did.
type Decided struct {
	// Applied is false when the record was no longer pending (a concurrent
	// or earlier decision won); Record is then the current state.
	Applied bool
	Record  KycRecord
	// Activated is true when the customer's status became active.
	Activated bool
}

// Decide moves a pending record to verified or rejected. On verification
// the customer becomes active (from pending, or from suspended when no
// sanctions match is open) and a basic tier is raised to d.Tier. The record,
// the customer change and their audit rows commit together. The record is
// locked first, so concurrent decisions on it serialise and the second sees
// Applied false.
func (s *Store) Decide(ctx context.Context, id db.Identity, d Decision) (Decided, error) {
	var out Decided
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockKycRecord(ctx, d.RecordID)
		if err != nil {
			return err
		}
		out.Record = kycFromRow(locked)
		if locked.State != sqlcgen.CustomersKycStatePending {
			return nil
		}
		out.Applied = true
		by := pgtype.Text{String: d.DecidedBy, Valid: true}
		subject := locked.CustomerID.String()
		if !d.Verified {
			if err := q.RejectKycRecord(ctx, sqlcgen.RejectKycRecordParams{
				ID: d.RecordID, DecidedBy: by, RejectionReason: pgtype.Text{String: d.RejectionReason, Valid: true}}); err != nil {
				return err
			}
			out.Record.State, out.Record.RejectionReason = "rejected", d.RejectionReason
			if err := s.audit.Record(ctx, tx, ActionKycRejected, subject, map[string]any{
				"kyc_record_id": d.RecordID.String(), "reason": d.RejectionReason}); err != nil {
				return err
			}
			return emit(ctx, tx, locked.CustomerID, TypeKycRejected, &eventsv1.KycRejected{
				CustomerId: subject, KycRecordId: d.RecordID.String(), ReasonCode: d.RejectionReason})
		}
		if err := q.VerifyKycRecord(ctx, sqlcgen.VerifyKycRecordParams{
			ID: d.RecordID, DecidedBy: by, ExpiresAt: pgtype.Timestamptz{Time: d.ExpiresAt, Valid: true}}); err != nil {
			return err
		}
		out.Record.State = "verified"
		out.Record.ExpiresAt = d.ExpiresAt
		cust, err := q.LockCustomer(ctx, locked.CustomerID)
		if err != nil {
			return err
		}
		status, tier := cust.Status, cust.Tier
		switch {
		case status == sqlcgen.CustomersCustomerStatusPending,
			status == sqlcgen.CustomersCustomerStatusSuspended && screeningAllowsActivation(cust.ScreeningStatus):
			status = sqlcgen.CustomersCustomerStatusActive
		case status == sqlcgen.CustomersCustomerStatusClosed:
			// closed is final; the trigger refuses closed -> active.
			status = sqlcgen.CustomersCustomerStatusActive
		}
		if tier == "basic" {
			tier = d.Tier
		}
		if status != cust.Status || tier != cust.Tier {
			if err := q.SetCustomerStatusAndTier(ctx, sqlcgen.SetCustomerStatusAndTierParams{
				ID: locked.CustomerID, Status: status, Tier: tier}); err != nil {
				return err
			}
		}
		if err := s.audit.Record(ctx, tx, ActionKycVerified, subject, map[string]any{
			"kyc_record_id": d.RecordID.String(), "tier": tier}); err != nil {
			return err
		}
		if err := emit(ctx, tx, locked.CustomerID, TypeKycVerified, &eventsv1.KycVerified{
			CustomerId: subject, KycRecordId: d.RecordID.String(), Tier: tier, ExpiresAt: expiryOrNil(d.ExpiresAt)}); err != nil {
			return err
		}
		if status != cust.Status {
			out.Activated = true
			if err := s.audit.Record(ctx, tx, ActionCustomerActive, subject, map[string]any{
				"from": string(cust.Status), "to": string(status), "kyc_record_id": d.RecordID.String()}); err != nil {
				return err
			}
			return emitStatus(ctx, tx, locked.CustomerID, string(cust.Status), string(status), reasonKycVerified, uuid.Nil, d.RecordID)
		}
		return nil
	})
	return out, err
}

// screeningAllowsActivation: a customer suspended because of a sanctions
// screening result is not reactivated by a KYC decision; only maker-checker
// clears that (P2.6, P2.7).
func screeningAllowsActivation(s sqlcgen.CustomersScreeningStatus) bool {
	return s == sqlcgen.CustomersScreeningStatusNotScreened || s == sqlcgen.CustomersScreeningStatusClear
}

// ExpiredKyc is a verified record past its lapse time.
type ExpiredKyc struct{ RecordID, CustomerID uuid.UUID }

// ListExpiredKyc returns up to limit verified records whose lapse time is
// at or before now, oldest first.
func (s *Store) ListExpiredKyc(ctx context.Context, id db.Identity, now time.Time, limit int32) ([]ExpiredKyc, error) {
	var out []ExpiredKyc
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListExpiredKycRecords(ctx, sqlcgen.ListExpiredKycRecordsParams{
			Now: pgtype.Timestamptz{Time: now, Valid: true}, MaxRows: limit})
		for _, r := range rows {
			out = append(out, ExpiredKyc{RecordID: r.ID, CustomerID: r.CustomerID})
		}
		return err
	})
	return out, err
}

// ExpireKyc moves one verified record to expired and, if the customer is
// active, suspends them, with their audit rows in one transaction. It
// returns false if the record was no longer verified (already expired by
// another worker).
func (s *Store) ExpireKyc(ctx context.Context, id db.Identity, recordID uuid.UUID) (bool, error) {
	done := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockKycRecord(ctx, recordID)
		if err != nil {
			return err
		}
		if locked.State != sqlcgen.CustomersKycStateVerified {
			return nil
		}
		done = true
		if err := q.ExpireKycRecord(ctx, recordID); err != nil {
			return err
		}
		subject := locked.CustomerID.String()
		if err := s.audit.Record(ctx, tx, ActionKycExpired, subject, map[string]any{
			"kyc_record_id": recordID.String()}); err != nil {
			return err
		}
		if err := emit(ctx, tx, locked.CustomerID, TypeKycLapsed, &eventsv1.KycLapsed{
			CustomerId: subject, KycRecordId: recordID.String()}); err != nil {
			return err
		}
		cust, err := q.LockCustomer(ctx, locked.CustomerID)
		if err != nil {
			return err
		}
		if cust.Status != sqlcgen.CustomersCustomerStatusActive {
			return nil
		}
		if err := q.SetCustomerStatusAndTier(ctx, sqlcgen.SetCustomerStatusAndTierParams{
			ID: locked.CustomerID, Status: sqlcgen.CustomersCustomerStatusSuspended, Tier: cust.Tier}); err != nil {
			return err
		}
		if err := s.audit.Record(ctx, tx, ActionCustomerSuspend, subject, map[string]any{
			"from": "active", "to": "suspended", "reason": "kyc_expired", "kyc_record_id": recordID.String()}); err != nil {
			return err
		}
		return emitStatus(ctx, tx, locked.CustomerID, "active", "suspended", reasonKycExpired, uuid.Nil, recordID)
	})
	return done, err
}

// Unlinked is an active customer with verified KYC and no ledger account
// yet: a verification that did not finish.
type Unlinked struct{ CustomerID, KycRecordID uuid.UUID }

// ListUnlinked returns up to limit such customers.
func (s *Store) ListUnlinked(ctx context.Context, id db.Identity, currency, product string, limit int32) ([]Unlinked, error) {
	var out []Unlinked
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListUnlinkedVerifiedCustomers(ctx, sqlcgen.ListUnlinkedVerifiedCustomersParams{
			Currency: currency, ProductCode: product, MaxRows: limit})
		for _, r := range rows {
			out = append(out, Unlinked{CustomerID: r.CustomerID, KycRecordID: r.KycRecordID})
		}
		return err
	})
	return out, err
}

// NextAccountNumber takes the next value of the account number sequence. A
// value is never handed out twice, even if the caller never uses it.
func (s *Store) NextAccountNumber(ctx context.Context, id db.Identity) (int64, error) {
	var n int64
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		n, err = q.NextAccountNumber(ctx)
		return err
	})
	return n, err
}

// NewAccount links a ledger account to a customer, with its IBAN.
type NewAccount struct {
	LedgerAccountID uuid.UUID
	CustomerID      uuid.UUID
	IBAN            string
	Currency        string
	ProductCode     string
}

// LinkAccount records the link and its audit row. It returns false, and
// writes nothing, if the customer already has an account for the currency
// and product.
func (s *Store) LinkAccount(ctx context.Context, id db.Identity, a NewAccount) (bool, error) {
	linked := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		n, err := q.InsertCustomerAccount(ctx, sqlcgen.InsertCustomerAccountParams{
			LedgerAccountID: a.LedgerAccountID, CustomerID: a.CustomerID, Iban: a.IBAN,
			Currency: a.Currency, ProductCode: a.ProductCode})
		if err != nil || n == 0 {
			return err
		}
		linked = true
		return s.audit.Record(ctx, tx, ActionAccountOpened, a.CustomerID.String(), map[string]any{
			"ledger_account_id": a.LedgerAccountID.String(), "currency": a.Currency, "product_code": a.ProductCode})
	})
	return linked, err
}

// Account is a customer's linked ledger account.
type Account struct {
	LedgerAccountID uuid.UUID
	IBAN            string
	Currency        string
	ProductCode     string
	OpenedAt        time.Time
}

// Accounts returns the customer's accounts, oldest first.
func (s *Store) Accounts(ctx context.Context, id db.Identity, customerID uuid.UUID) ([]Account, error) {
	var out []Account
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListCustomerAccounts(ctx, customerID)
		for _, r := range rows {
			out = append(out, Account{LedgerAccountID: r.LedgerAccountID, IBAN: r.Iban, Currency: r.Currency,
				ProductCode: r.ProductCode, OpenedAt: r.OpenedAt.Time})
		}
		return err
	})
	return out, err
}

// TierLimit is one limit of a tier.
type TierLimit struct {
	Kind        string // single_payment, daily_outflow, monthly_outflow or max_balance
	Currency    string
	AmountMinor int64
}

// TierLimits returns a tier's limits.
func (s *Store) TierLimits(ctx context.Context, id db.Identity, tier string) ([]TierLimit, error) {
	var out []TierLimit
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListTierLimits(ctx, tier)
		for _, r := range rows {
			out = append(out, TierLimit(r))
		}
		return err
	})
	return out, err
}
