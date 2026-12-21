package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Audit actions of maker-checker change requests. Details are ids, codes,
// kinds, tiers, amounts and the names of fields changed: never a contact
// detail or a name.
const (
	ActionChangeRequested       = "change.requested"
	ActionChangeLedgerRequested = "change.ledger_requested"
	ActionChangeApproved        = "change.approved"
	ActionChangeRejected        = "change.rejected"
	ActionChangeExpired         = "change.expired"
	ActionLimitOverridden       = "customer.limit_overridden"
	ActionTierChanged           = "customer.tier_changed"
	ActionEDDCleared            = "customer.edd_cleared"
	ActionContactChanged        = "customer.contact_changed"
	ActionFreezeLifted          = "screening.freeze_lifted"
)

// Change kinds and states, as the database spells them.
const (
	KindLimitOverride = "limit_override"
	KindTierChange    = "tier_change"
	KindFreezeLift    = "freeze_lift"
	KindEDDClear      = "edd_clear"
	KindContactChange = "contact_change"

	ChangePending  = "pending"
	ChangeApproved = "approved"
	ChangeRejected = "rejected"
	ChangeExpired  = "expired"
)

var (
	// ErrChangeState means the request is not in a state that allows this.
	ErrChangeState = errors.New("store: change request state does not allow this")
	// ErrChangeExpired means the request passed its expiry undecided.
	ErrChangeExpired = errors.New("store: change request expired")
	// ErrChangeNotAllowed means the customer's state does not allow the change.
	ErrChangeNotAllowed = errors.New("store: the customer's state does not allow this change")
	// ErrSameMakerChecker means the maker tried to decide their own request.
	ErrSameMakerChecker = errors.New("store: the maker cannot decide their own request")
)

// NewChange is what RequestChange records. The maker and service come from
// the identity (the insert trigger); the screening case of a freeze lift is
// found by the store.
type NewChange struct {
	ID             uuid.UUID
	CustomerID     uuid.UUID
	Kind           string
	LimitKind      string
	LimitCurrency  string
	LimitAmount    *int64 // nil removes the override
	NewTier        string
	NewMobile      string // personal data
	NewEmail       string // personal data
	ReasonCode     string
	TTL            time.Duration
	IdempotencyKey string
	RequestHash    []byte
}

// Change is a change request as stored. Zero values mean "not set".
// NewMobile and NewEmail are personal data: never log them.
type Change struct {
	ID               uuid.UUID
	CustomerID       uuid.UUID
	Kind             string
	State            string
	LimitKind        string
	LimitCurrency    string
	LimitAmount      *int64
	NewTier          string
	CaseID           uuid.UUID
	LedgerChangeID   uuid.UUID
	NewMobile        string
	NewEmail         string
	ReasonCode       string
	RequestedService string
	RequestedBy      string
	RequestedAt      time.Time
	ExpiresAt        time.Time
	DecidedAt        time.Time
	DecidedBy        string
	DecisionReason   string
	RequestHash      []byte
	// Expired is true when expires_at has passed by the database's clock,
	// whatever the state says (a pending request the sweep has not reached).
	Expired bool
}

func changeFrom(r sqlcgen.GetChangeRequestRow) Change {
	c := Change{ID: r.ID, CustomerID: r.CustomerID, Kind: string(r.Kind), State: string(r.State),
		LimitCurrency: r.LimitCurrency.String, NewTier: r.NewTier.String, NewMobile: r.NewMobile.String,
		NewEmail: r.NewEmail.String, ReasonCode: r.ReasonCode, RequestedService: r.RequestedService,
		RequestedBy: r.RequestedBy, RequestedAt: r.RequestedAt.Time, ExpiresAt: r.ExpiresAt.Time,
		DecidedBy: r.DecidedBy.String, DecisionReason: r.DecisionReason.String, RequestHash: r.RequestHash,
		Expired: r.Expired}
	if r.LimitKind.Valid {
		c.LimitKind = string(r.LimitKind.CustomersLimitKind)
	}
	if r.LimitAmountMinor.Valid {
		v := r.LimitAmountMinor.Int64
		c.LimitAmount = &v
	}
	if r.CaseID.Valid {
		c.CaseID = r.CaseID.Bytes
	}
	if r.LedgerChangeID.Valid {
		c.LedgerChangeID = r.LedgerChangeID.Bytes
	}
	if r.DecidedAt.Valid {
		c.DecidedAt = r.DecidedAt.Time
	}
	return c
}

// subjectDetails are the audit details that say what a request asks for,
// without personal data: the names of contact fields, never their values.
func (c Change) subjectDetails() map[string]any {
	d := map[string]any{"change_id": c.ID.String(), "kind": c.Kind}
	switch c.Kind {
	case KindLimitOverride:
		d["limit_kind"], d["currency"] = c.LimitKind, c.LimitCurrency
		if c.LimitAmount != nil {
			d["amount_minor"] = *c.LimitAmount
		} else {
			d["remove"] = true
		}
	case KindTierChange:
		d["new_tier"] = c.NewTier
	case KindFreezeLift:
		d["case_id"] = c.CaseID.String()
	case KindContactChange:
		d["fields"] = c.ContactFields()
	}
	return d
}

// ContactFields names the contact fields a contact change replaces.
func (c Change) ContactFields() []string {
	var out []string
	if c.NewMobile != "" {
		out = append(out, "mobile")
	}
	if c.NewEmail != "" {
		out = append(out, "email")
	}
	return out
}

// RequestChange records a maker's request after checking, with the customer
// locked, that the customer's state allows it now: not closed; active for a
// tier change, and a different tier; the enhanced due diligence flag set for
// clearing it; a confirmed screening case whose freeze is in the ledger for a
// freeze lift. ErrIdempotencyKeyExists means the caller used the key before
// (the caller reads that request and compares hashes); a pending request of
// the same kind is refused by the database (CHANGE_ALREADY_PENDING).
func (s *Store) RequestChange(ctx context.Context, id db.Identity, p NewChange) (Change, error) {
	var out Change
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		cust, err := q.LockCustomerForChange(ctx, p.CustomerID)
		if err != nil {
			return err
		}
		if cust.Status == sqlcgen.CustomersCustomerStatusClosed {
			return ErrChangeNotAllowed
		}
		var caseID pgtype.UUID
		switch p.Kind {
		case KindTierChange:
			if cust.Status != sqlcgen.CustomersCustomerStatusActive || cust.Tier == p.NewTier {
				return ErrChangeNotAllowed
			}
		case KindEDDClear:
			if !cust.EnhancedDueDiligence {
				return ErrChangeNotAllowed
			}
		case KindFreezeLift:
			live, err := q.LiveScreeningCaseForCustomer(ctx, p.CustomerID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrChangeNotAllowed
			}
			if err != nil {
				return err
			}
			c, err := q.LockScreeningCase(ctx, live.ID)
			if err != nil {
				return err
			}
			// The freeze must be in the ledger before it is lifted, or the
			// sweep could freeze the account again after the lift.
			if c.State != sqlcgen.CustomersScreeningCaseStateConfirmed || !c.LedgerSyncedAt.Valid {
				return ErrChangeNotAllowed
			}
			caseID = pgtype.UUID{Bytes: live.ID, Valid: true}
		}
		params := sqlcgen.InsertChangeRequestParams{
			ID: p.ID, CustomerID: p.CustomerID, Kind: sqlcgen.CustomersChangeKind(p.Kind),
			LimitCurrency: nullText(p.LimitCurrency), NewTier: nullText(p.NewTier), CaseID: caseID,
			NewMobile: nullText(p.NewMobile), NewEmail: nullText(p.NewEmail), ReasonCode: p.ReasonCode,
			TtlSeconds: p.TTL.Seconds(), RequestIdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
		}
		if p.LimitKind != "" {
			params.LimitKind = sqlcgen.NullCustomersLimitKind{CustomersLimitKind: sqlcgen.CustomersLimitKind(p.LimitKind), Valid: true}
		}
		if p.LimitAmount != nil {
			params.LimitAmountMinor = pgtype.Int8{Int64: *p.LimitAmount, Valid: true}
		}
		if err := q.InsertChangeRequest(ctx, params); err != nil {
			return err
		}
		r, err := q.GetChangeRequest(ctx, p.ID)
		if err != nil {
			return err
		}
		out = changeFrom(r)
		d := out.subjectDetails()
		d["reason_code"], d["expires_at"] = out.ReasonCode, out.ExpiresAt.UTC().Format(time.RFC3339)
		return s.audit.Record(ctx, tx, ActionChangeRequested, p.CustomerID.String(), d)
	})
	return out, err
}

// ChangeByIdempotencyKey returns the request the calling service made with
// key, or ErrNotFound.
func (s *Store) ChangeByIdempotencyKey(ctx context.Context, id db.Identity, key string) (Change, error) {
	var out Change
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetChangeRequestByIdempotencyKey(ctx, sqlcgen.GetChangeRequestByIdempotencyKeyParams{
			Service: id.Service, IdempotencyKey: key})
		out = changeFrom(sqlcgen.GetChangeRequestRow(r))
		return err
	})
	return out, err
}

// GetChange returns a change request, or ErrNotFound.
func (s *Store) GetChange(ctx context.Context, id db.Identity, changeID uuid.UUID) (Change, error) {
	var out Change
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetChangeRequest(ctx, changeID)
		out = changeFrom(r)
		return err
	})
	return out, err
}

// ChangeFilter selects change requests. See the ListChangeRequests query.
type ChangeFilter struct {
	State      string
	CustomerID uuid.UUID
	Limit      int32
}

// ListChanges returns change requests oldest first.
func (s *Store) ListChanges(ctx context.Context, id db.Identity, f ChangeFilter) ([]Change, error) {
	var out []Change
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		p := sqlcgen.ListChangeRequestsParams{State: nullText(f.State), MaxRows: f.Limit}
		if f.CustomerID != uuid.Nil {
			p.CustomerID = pgtype.UUID{Bytes: f.CustomerID, Valid: true}
		}
		rows, err := q.ListChangeRequests(ctx, p)
		for _, r := range rows {
			out = append(out, changeFrom(sqlcgen.GetChangeRequestRow(r)))
		}
		return err
	})
	return out, err
}

// SetChangeLedgerChange records the ledger's request to unfreeze, made as the
// maker, which waits for the checker. A second call changes nothing.
func (s *Store) SetChangeLedgerChange(ctx context.Context, id db.Identity, changeID, ledgerChangeID uuid.UUID) error {
	return s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.LockChangeRequest(ctx, changeID)
		if err != nil {
			return err
		}
		if r.LedgerChangeID.Valid || r.State != sqlcgen.CustomersChangeStatePending {
			return nil
		}
		if err := q.SetChangeLedgerChange(ctx, sqlcgen.SetChangeLedgerChangeParams{
			ID: changeID, LedgerChangeID: pgtype.UUID{Bytes: ledgerChangeID, Valid: true}}); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionChangeLedgerRequested, r.CustomerID.String(), map[string]any{
			"change_id": changeID.String(), "ledger_change_id": ledgerChangeID.String()})
	})
}

// ApproveChange is the checker's approval (id.Actor), in one transaction:
// customers.approve_change() marks the request approved and applies it (a
// limit override, tier, flag or contact details); for a freeze lift the case
// is closed and the customer restored here (restore), which the database
// allows only for the approved lift. Approving an approved request returns it
// with changed false. Rejected or expired: ErrChangeState. Past its expiry:
// ErrChangeExpired (nothing written; the caller expires it). The maker:
// ErrSameMakerChecker.
func (s *Store) ApproveChange(ctx context.Context, id db.Identity, changeID uuid.UUID, verifiedTier string) (Change, bool, error) {
	var out Change
	changed := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.LockChangeRequest(ctx, changeID)
		if err != nil {
			return err
		}
		out = changeFrom(sqlcgen.GetChangeRequestRow(r))
		switch {
		case out.State == ChangeApproved:
			return nil
		case out.State != ChangePending:
			return ErrChangeState
		case out.Expired:
			return ErrChangeExpired
		case out.RequestedBy == id.Actor:
			return ErrSameMakerChecker
		}
		subject := out.CustomerID.String()
		cust, err := q.LockCustomerForChange(ctx, out.CustomerID)
		if err != nil {
			return err
		}
		var lifted sqlcgen.LockScreeningCaseRow
		if out.Kind == KindFreezeLift {
			if lifted, err = q.LockScreeningCase(ctx, out.CaseID); err != nil {
				return err
			}
			if lifted.State != sqlcgen.CustomersScreeningCaseStateConfirmed {
				return ErrChangeNotAllowed
			}
		}
		var before *int64
		if out.Kind == KindLimitOverride {
			v, err := q.GetLimitOverride(ctx, sqlcgen.GetLimitOverrideParams{CustomerID: out.CustomerID,
				Kind: sqlcgen.CustomersLimitKind(out.LimitKind), Currency: out.LimitCurrency})
			switch {
			case err == nil:
				before = &v
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
		}

		if err := q.ApproveChangeInDB(ctx, changeID); err != nil {
			return err
		}
		changed = true
		out.State, out.DecidedBy = ChangeApproved, id.Actor
		if err := s.audit.Record(ctx, tx, ActionChangeApproved, subject, out.subjectDetails()); err != nil {
			return err
		}
		approved := &eventsv1.ChangeApproved{CustomerId: subject, ChangeId: changeID.String(), Kind: out.Kind}
		if out.Kind == KindFreezeLift {
			approved.CaseId = out.CaseID.String()
		}
		if err := emit(ctx, tx, out.CustomerID, TypeChangeApproved, approved); err != nil {
			return err
		}

		switch out.Kind {
		case KindLimitOverride:
			d := out.subjectDetails()
			if before != nil {
				d["previous_amount_minor"] = *before
			}
			return s.audit.Record(ctx, tx, ActionLimitOverridden, subject, d)
		case KindTierChange:
			return s.audit.Record(ctx, tx, ActionTierChanged, subject, map[string]any{
				"change_id": changeID.String(), "from": cust.Tier, "to": out.NewTier})
		case KindEDDClear:
			return s.audit.Record(ctx, tx, ActionEDDCleared, subject, map[string]any{"change_id": changeID.String()})
		case KindContactChange:
			return s.audit.Record(ctx, tx, ActionContactChanged, subject, map[string]any{
				"change_id": changeID.String(), "fields": out.ContactFields()})
		case KindFreezeLift:
			if err := q.LiftScreeningCase(ctx, sqlcgen.LiftScreeningCaseParams{
				ID: out.CaseID, DecidedBy: pgtype.Text{String: out.RequestedBy, Valid: true},
				ApprovedBy: pgtype.Text{String: id.Actor, Valid: true}, LiftRequestID: pgtype.UUID{Bytes: changeID, Valid: true},
			}); err != nil {
				return err
			}
			if err := s.audit.Record(ctx, tx, ActionFreezeLifted, subject, map[string]any{
				"change_id": changeID.String(), "case_id": out.CaseID.String(),
				"list_entry_id": lifted.EntryID.String, "list_version": lifted.ListVersion}); err != nil {
				return err
			}
			return s.restore(ctx, tx, q, out.CustomerID, out.CaseID, lifted.PreviousStatus, verifiedTier, id.Actor, reasonFreezeLifted)
		}
		return nil
	})
	return out, changed, err
}

// RejectChange is the checker's refusal (id.Actor) with a reason code.
// Rejecting a rejected request returns it with changed false. A freeze lift's
// case is marked for its freeze to be asserted again, in case the ledger was
// already unfrozen.
func (s *Store) RejectChange(ctx context.Context, id db.Identity, changeID uuid.UUID, reason string) (Change, bool, error) {
	var out Change
	changed := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.LockChangeRequest(ctx, changeID)
		if err != nil {
			return err
		}
		out = changeFrom(sqlcgen.GetChangeRequestRow(r))
		switch {
		case out.State == ChangeRejected:
			return nil
		case out.State != ChangePending:
			return ErrChangeState
		case out.Expired:
			return ErrChangeExpired
		case out.RequestedBy == id.Actor:
			return ErrSameMakerChecker
		}
		if err := q.RejectChangeRequest(ctx, sqlcgen.RejectChangeRequestParams{ID: changeID,
			DecidedBy: pgtype.Text{String: id.Actor, Valid: true}, DecisionReason: nullText(reason)}); err != nil {
			return err
		}
		changed = true
		out.State, out.DecidedBy, out.DecisionReason = ChangeRejected, id.Actor, reason
		if out.Kind == KindFreezeLift {
			if err := q.UnsyncConfirmedCase(ctx, out.CaseID); err != nil {
				return err
			}
		}
		d := out.subjectDetails()
		d["reason_code"] = reason
		return s.audit.Record(ctx, tx, ActionChangeRejected, out.CustomerID.String(), d)
	})
	return out, changed, err
}

// ExpireChange marks one pending request past its expiry expired. It returns
// the request and whether this call expired it.
func (s *Store) ExpireChange(ctx context.Context, id db.Identity, changeID uuid.UUID) (Change, bool, error) {
	var out Change
	changed := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.LockChangeRequest(ctx, changeID)
		if err != nil {
			return err
		}
		out = changeFrom(sqlcgen.GetChangeRequestRow(r))
		if out.State != ChangePending || !out.Expired {
			return nil
		}
		if err := q.ExpireChangeRequest(ctx, changeID); err != nil {
			return err
		}
		changed = true
		out.State = ChangeExpired
		if out.Kind == KindFreezeLift {
			if err := q.UnsyncConfirmedCase(ctx, out.CaseID); err != nil {
				return err
			}
		}
		return s.audit.Record(ctx, tx, ActionChangeExpired, out.CustomerID.String(), out.subjectDetails())
	})
	return out, changed, err
}

// ExpiredChanges returns up to limit pending requests past their expiry.
func (s *Store) ExpiredChanges(ctx context.Context, id db.Identity, limit int32) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) (err error) {
		out, err = q.ListExpiredChangeRequests(ctx, limit)
		return err
	})
	return out, err
}

// EffectiveLimit is one limit that applies to a customer.
type EffectiveLimit struct {
	Kind        string
	Currency    string
	AmountMinor int64 // the override if Overridden, else the tier's
	TierAmount  int64
	Overridden  bool
}

// CustomerLimits returns the limits of tier, each replaced by the customer's
// override where there is one.
func (s *Store) CustomerLimits(ctx context.Context, id db.Identity, customerID uuid.UUID, tier string) ([]EffectiveLimit, error) {
	var out []EffectiveLimit
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListCustomerLimits(ctx, sqlcgen.ListCustomerLimitsParams{CustomerID: customerID, Tier: tier})
		for _, r := range rows {
			out = append(out, EffectiveLimit{Kind: string(r.Kind), Currency: r.Currency, AmountMinor: r.AmountMinor,
				TierAmount: r.TierAmountMinor, Overridden: r.Overridden})
		}
		return err
	})
	return out, err
}
