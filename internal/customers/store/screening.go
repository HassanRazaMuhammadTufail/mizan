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

// Audit actions of screening. Details are ids, bands, scores and the list
// version: never a name.
const (
	ActionScreened         = "screening.completed"
	ActionScreeningCase    = "screening.case_opened"
	ActionScreeningConfirm = "screening.confirmed"
	ActionScreeningDismiss = "screening.dismissal_requested"
	ActionScreeningCleared = "screening.dismissed"
	ActionPEPFlagged       = "screening.pep_flagged"
	ActionLedgerSynced     = "screening.ledger_synced"
	ActionCustomerRestored = "customer.restored"
)

// Screening bands, as the database spells them.
const (
	BandClear     = "clear"
	BandPotential = "potential"
	BandStrong    = "strong"
)

// Case states, as the database spells them.
const (
	CaseOpen               = "open"
	CaseConfirmed          = "confirmed"
	CaseDismissalRequested = "dismissal_requested"
	CaseDismissed          = "dismissed"
)

var (
	// ErrCaseState means the case is not in a state that allows the change.
	ErrCaseState = errors.New("store: screening case state does not allow this")
)

// Hit is the best candidate against one list. Band is BandClear, and the
// rest empty, when nothing scored at the potential threshold or above.
type Hit struct {
	Band    string
	ScoreBP int32 // score in basis points, 0 to 10000
	EntryID string
	// Coarse signals from the engine's explanation. Never a name or a token.
	NameMatch   string // primary, alias (good) or alias (low)
	DOB         string // unknown, exact, year, mismatch or ignored
	Nationality string // unknown, match, mismatch or ignored
}

// ScreeningRun is one screening of a customer, as the service computed it.
type ScreeningRun struct {
	CustomerID  uuid.UUID
	Trigger     string // onboarding, kyc or rescreen
	ListVersion string
	UNSha256    []byte
	PEPSha256   []byte
	Sanctions   Hit
	PEP         Hit
}

// ScreeningApplied is what RecordScreening did.
type ScreeningApplied struct {
	// Skipped is true when the customer is closed and nothing was recorded.
	Skipped  bool
	ResultID uuid.UUID
	// CaseID is the live case, new or existing; zero if none.
	CaseID  uuid.UUID
	NewCase bool
	// Suspended is true when this screening suspended an active or pending customer.
	Suspended bool
	// PEPFlagged is true when this screening newly set enhanced due diligence.
	PEPFlagged bool
	// Accounts are the customer's ledger accounts, for the caller to block.
	Accounts []uuid.UUID
}

func bandOf(s string) sqlcgen.CustomersScreeningBand { return sqlcgen.CustomersScreeningBand(s) }

func nullText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func nullInt(hit Hit) pgtype.Int4 {
	return pgtype.Int4{Int32: hit.ScoreBP, Valid: hit.Band != BandClear}
}

// RecordScreening stores a screening result and applies it, in one
// transaction with the customer row locked:
//
//   - a sanctions candidate at potential or strong opens a case and
//     suspends the customer (a pending or active one; a suspended one stays
//     suspended) unless a case is already live, in which case it only records;
//   - clear sanctions leave a live case alone, and otherwise mark the
//     customer clear;
//   - a PEP candidate at potential or strong sets enhanced due diligence and
//     nothing else.
//
// Closed customers are skipped.
func (s *Store) RecordScreening(ctx context.Context, id db.Identity, r ScreeningRun) (ScreeningApplied, error) {
	var out ScreeningApplied
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		cust, err := q.LockCustomerForScreening(ctx, r.CustomerID)
		if err != nil {
			return err
		}
		if cust.Status == sqlcgen.CustomersCustomerStatusClosed {
			out.Skipped = true
			return nil
		}
		resultID, err := uuid.NewV7()
		if err != nil {
			return err
		}
		out.ResultID = resultID
		if err := q.InsertScreeningResult(ctx, sqlcgen.InsertScreeningResultParams{
			ID: resultID, CustomerID: r.CustomerID, Trigger: sqlcgen.CustomersScreeningTrigger(r.Trigger),
			ListVersion: r.ListVersion, UnListSha256: r.UNSha256, PepListSha256: r.PEPSha256,
			SanctionsBand: bandOf(r.Sanctions.Band), SanctionsScoreBp: nullInt(r.Sanctions),
			SanctionsEntryID: nullText(r.Sanctions.EntryID), SanctionsNameMatch: nullText(r.Sanctions.NameMatch),
			SanctionsDob: nullText(r.Sanctions.DOB), SanctionsNationality: nullText(r.Sanctions.Nationality),
			PepBand: bandOf(r.PEP.Band), PepScoreBp: nullInt(r.PEP), PepEntryID: nullText(r.PEP.EntryID),
		}); err != nil {
			return err
		}
		subject := r.CustomerID.String()

		live, err := q.LiveScreeningCaseForCustomer(ctx, r.CustomerID)
		hasLive := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if hasLive {
			out.CaseID = live.ID
		}

		status, screening := cust.Status, cust.ScreeningStatus
		switch {
		case r.Sanctions.Band != BandClear && !hasLive:
			caseID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			if err := q.InsertScreeningCase(ctx, sqlcgen.InsertScreeningCaseParams{
				ID: caseID, CustomerID: r.CustomerID, ResultID: resultID, PreviousStatus: cust.Status}); err != nil {
				return err
			}
			out.CaseID, out.NewCase = caseID, true
			screening = sqlcgen.CustomersScreeningStatusPotentialMatch
			if status == sqlcgen.CustomersCustomerStatusPending || status == sqlcgen.CustomersCustomerStatusActive {
				status = sqlcgen.CustomersCustomerStatusSuspended
				out.Suspended = true
			}
			if err := s.audit.Record(ctx, tx, ActionScreeningCase, subject, map[string]any{
				"case_id": caseID.String(), "result_id": resultID.String(), "band": r.Sanctions.Band,
				"score_bp": r.Sanctions.ScoreBP, "list_entry_id": r.Sanctions.EntryID,
				"list_version": r.ListVersion, "previous_status": string(cust.Status)}); err != nil {
				return err
			}
			if out.Suspended {
				if err := s.audit.Record(ctx, tx, ActionCustomerSuspend, subject, map[string]any{
					"from": string(cust.Status), "to": "suspended", "reason": "sanctions_potential_match",
					"case_id": caseID.String()}); err != nil {
					return err
				}
				if err := emitStatus(ctx, tx, r.CustomerID, string(cust.Status), "suspended", reasonSanctionsMatch, caseID, uuid.Nil); err != nil {
					return err
				}
			}
		case r.Sanctions.Band == BandClear && !hasLive:
			screening = sqlcgen.CustomersScreeningStatusClear
		}

		edd := cust.EnhancedDueDiligence
		if r.PEP.Band != BandClear && !edd {
			edd, out.PEPFlagged = true, true
			if err := s.audit.Record(ctx, tx, ActionPEPFlagged, subject, map[string]any{
				"result_id": resultID.String(), "band": r.PEP.Band, "score_bp": r.PEP.ScoreBP,
				"list_entry_id": r.PEP.EntryID, "list_version": r.ListVersion}); err != nil {
				return err
			}
		}
		if err := q.SetCustomerScreening(ctx, sqlcgen.SetCustomerScreeningParams{
			ID: r.CustomerID, Status: status, ScreeningStatus: screening, ListVersion: pgtype.Text{String: r.ListVersion, Valid: true},
			EnhancedDueDiligence: edd}); err != nil {
			return err
		}
		accounts, err := q.ListCustomerAccounts(ctx, r.CustomerID)
		if err != nil {
			return err
		}
		for _, a := range accounts {
			out.Accounts = append(out.Accounts, a.LedgerAccountID)
		}
		return s.audit.Record(ctx, tx, ActionScreened, subject, map[string]any{
			"result_id": resultID.String(), "trigger": r.Trigger, "list_version": r.ListVersion,
			"sanctions_band": r.Sanctions.Band, "sanctions_score_bp": r.Sanctions.ScoreBP,
			"sanctions_entry_id": r.Sanctions.EntryID,
			"pep_band":           r.PEP.Band, "pep_score_bp": r.PEP.ScoreBP, "pep_entry_id": r.PEP.EntryID})
	})
	return out, err
}

// Case is a sanctions case with the result that opened it. Zero times and
// empty strings mean "not set".
type Case struct {
	ID             uuid.UUID
	CustomerID     uuid.UUID
	State          string
	PreviousStatus string
	OpenedAt       time.Time
	DecidedAt      time.Time
	DecidedBy      string
	ApprovedAt     time.Time
	ApprovedBy     string
	LedgerChangeID uuid.UUID
	LedgerSynced   bool
	Band           string
	ScoreBP        int32
	EntryID        string
	ListVersion    string
}

func caseFrom(r sqlcgen.GetScreeningCaseRow) Case {
	c := Case{ID: r.ID, CustomerID: r.CustomerID, State: string(r.State), PreviousStatus: string(r.PreviousStatus),
		OpenedAt: r.OpenedAt.Time, DecidedBy: r.DecidedBy.String, ApprovedBy: r.ApprovedBy.String,
		LedgerSynced: r.LedgerSyncedAt.Valid, Band: string(r.Band), ScoreBP: r.ScoreBp.Int32,
		EntryID: r.EntryID.String, ListVersion: r.ListVersion}
	if r.DecidedAt.Valid {
		c.DecidedAt = r.DecidedAt.Time
	}
	if r.ApprovedAt.Valid {
		c.ApprovedAt = r.ApprovedAt.Time
	}
	if r.LedgerChangeID.Valid {
		c.LedgerChangeID = uuid.UUID(r.LedgerChangeID.Bytes)
	}
	return c
}

// GetCase returns a case, or ErrNotFound.
func (s *Store) GetCase(ctx context.Context, id db.Identity, caseID uuid.UUID) (Case, error) {
	var out Case
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.GetScreeningCase(ctx, caseID)
		out = caseFrom(r)
		return err
	})
	return out, err
}

// CaseFilter selects cases. See the ListScreeningCases query.
type CaseFilter struct {
	State      string
	CustomerID uuid.UUID
	Limit      int32
}

// ListCases returns cases oldest first.
func (s *Store) ListCases(ctx context.Context, id db.Identity, f CaseFilter) ([]Case, error) {
	var out []Case
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		p := sqlcgen.ListScreeningCasesParams{State: nullText(f.State), MaxRows: f.Limit}
		if f.CustomerID != uuid.Nil {
			p.CustomerID = pgtype.UUID{Bytes: f.CustomerID, Valid: true}
		}
		rows, err := q.ListScreeningCases(ctx, p)
		for _, r := range rows {
			out = append(out, caseFrom(sqlcgen.GetScreeningCaseRow(r)))
		}
		return err
	})
	return out, err
}

func (s *Store) accountIDs(ctx context.Context, q *sqlcgen.Queries, customerID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.ListCustomerAccounts(ctx, customerID)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, a := range rows {
		out = append(out, a.LedgerAccountID)
	}
	return out, nil
}

// CaseDecision is a decision's outcome, with the customer's ledger accounts.
type CaseDecision struct {
	Case Case
	// Changed is false when the case was already in the state asked for (a
	// repeated request), so the caller only finishes the ledger step.
	Changed  bool
	Accounts []uuid.UUID
}

// ConfirmCase marks a case confirmed: the customer's screening status becomes
// confirmed_match (they are already suspended) and the case's ledger sync is
// reset so the accounts get frozen. Allowed from open and
// dismissal_requested; repeating on a confirmed case is a no-op.
func (s *Store) ConfirmCase(ctx context.Context, id db.Identity, caseID uuid.UUID) (CaseDecision, error) {
	var out CaseDecision
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockScreeningCase(ctx, caseID)
		if err != nil {
			return err
		}
		out.Case = caseFrom(sqlcgen.GetScreeningCaseRow(locked))
		if out.Accounts, err = s.accountIDs(ctx, q, locked.CustomerID); err != nil {
			return err
		}
		switch locked.State {
		case sqlcgen.CustomersScreeningCaseStateConfirmed:
			return nil
		case sqlcgen.CustomersScreeningCaseStateDismissed:
			return ErrCaseState
		}
		cust, err := q.LockCustomerForScreening(ctx, locked.CustomerID)
		if err != nil {
			return err
		}
		if err := q.ConfirmScreeningCase(ctx, sqlcgen.ConfirmScreeningCaseParams{
			ID: caseID, DecidedBy: pgtype.Text{String: id.Actor, Valid: true}}); err != nil {
			return err
		}
		// A confirmed match is frozen: the customer stays suspended (a
		// pending or active one cannot have a case, so this is only a guard).
		status := cust.Status
		if status == sqlcgen.CustomersCustomerStatusPending || status == sqlcgen.CustomersCustomerStatusActive {
			status = sqlcgen.CustomersCustomerStatusSuspended
		}
		if err := q.SetCustomerScreeningState(ctx, sqlcgen.SetCustomerScreeningStateParams{
			ID: locked.CustomerID, Status: status, Tier: cust.Tier,
			ScreeningStatus: sqlcgen.CustomersScreeningStatusConfirmedMatch}); err != nil {
			return err
		}
		out.Changed = true
		out.Case.State, out.Case.DecidedBy, out.Case.LedgerSynced = CaseConfirmed, id.Actor, false
		if err := s.audit.Record(ctx, tx, ActionScreeningConfirm, locked.CustomerID.String(), map[string]any{
			"case_id": caseID.String(), "from": string(locked.State), "band": string(locked.Band),
			"score_bp": locked.ScoreBp.Int32, "list_entry_id": locked.EntryID.String,
			"list_version": locked.ListVersion}); err != nil {
			return err
		}
		if err := emit(ctx, tx, locked.CustomerID, TypeScreeningConfirmed, &eventsv1.ScreeningMatchConfirmed{
			CustomerId: locked.CustomerID.String(), CaseId: caseID.String()}); err != nil {
			return err
		}
		return emitStatus(ctx, tx, locked.CustomerID, string(cust.Status), string(status), reasonSanctionsConfirmed, caseID, uuid.Nil)
	})
	return out, err
}

// BeginDismissal records one person's decision to dismiss a case. With no
// ledger account to unblock the case is dismissed and the customer restored
// at once (Done). Otherwise the case becomes dismissal_requested and the
// caller asks the ledger to lift the block, which a second person approves.
// Repeating on a dismissal_requested case returns it unchanged.
func (s *Store) BeginDismissal(ctx context.Context, id db.Identity, caseID uuid.UUID, verifiedTier string) (CaseDecision, bool, error) {
	var out CaseDecision
	done := false
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockScreeningCase(ctx, caseID)
		if err != nil {
			return err
		}
		out.Case = caseFrom(sqlcgen.GetScreeningCaseRow(locked))
		if out.Accounts, err = s.accountIDs(ctx, q, locked.CustomerID); err != nil {
			return err
		}
		switch locked.State {
		case sqlcgen.CustomersScreeningCaseStateDismissed:
			done = true
			return nil
		case sqlcgen.CustomersScreeningCaseStateDismissalRequested:
			return nil
		case sqlcgen.CustomersScreeningCaseStateConfirmed:
			return ErrCaseState
		}
		by := pgtype.Text{String: id.Actor, Valid: true}
		out.Changed = true
		if len(out.Accounts) == 0 {
			if err := q.DismissScreeningCaseDirect(ctx, sqlcgen.DismissScreeningCaseDirectParams{ID: caseID, DecidedBy: by}); err != nil {
				return err
			}
			done = true
			out.Case.State, out.Case.DecidedBy = CaseDismissed, id.Actor
			return s.restore(ctx, tx, q, locked.CustomerID, caseID, locked.PreviousStatus, verifiedTier, "", reasonCaseDismissed)
		}
		if err := q.RequestCaseDismissal(ctx, sqlcgen.RequestCaseDismissalParams{ID: caseID, DecidedBy: by}); err != nil {
			return err
		}
		out.Case.State, out.Case.DecidedBy = CaseDismissalRequested, id.Actor
		return s.audit.Record(ctx, tx, ActionScreeningDismiss, locked.CustomerID.String(), map[string]any{
			"case_id": caseID.String(), "band": string(locked.Band), "score_bp": locked.ScoreBp.Int32,
			"list_entry_id": locked.EntryID.String, "list_version": locked.ListVersion})
	})
	return out, done, err
}

// SetCaseLedgerChange records the ledger's request to lift the block, which
// waits for the second person's approval.
func (s *Store) SetCaseLedgerChange(ctx context.Context, id db.Identity, caseID, changeID uuid.UUID) error {
	return s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		return q.SetCaseLedgerChange(ctx, sqlcgen.SetCaseLedgerChangeParams{
			ID: caseID, LedgerChangeID: pgtype.UUID{Bytes: changeID, Valid: true}})
	})
}

// FinishDismissal completes a dismissal_requested case: dismissed, the
// customer restored. approver is the second person, or "" when the ledger
// needed no change. Repeating on a dismissed case is a no-op; any other
// state is ErrCaseState.
func (s *Store) FinishDismissal(ctx context.Context, id db.Identity, caseID uuid.UUID, approver, verifiedTier string) (Case, error) {
	var out Case
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockScreeningCase(ctx, caseID)
		if err != nil {
			return err
		}
		out = caseFrom(sqlcgen.GetScreeningCaseRow(locked))
		switch locked.State {
		case sqlcgen.CustomersScreeningCaseStateDismissed:
			return nil
		case sqlcgen.CustomersScreeningCaseStateDismissalRequested:
		default:
			return ErrCaseState
		}
		if err := q.FinishScreeningCaseDismissal(ctx, sqlcgen.FinishScreeningCaseDismissalParams{
			ID: caseID, ApprovedBy: nullText(approver)}); err != nil {
			return err
		}
		out.State, out.ApprovedBy = CaseDismissed, approver
		return s.restore(ctx, tx, q, locked.CustomerID, caseID, locked.PreviousStatus, verifiedTier, approver, reasonCaseDismissed)
	})
	return out, err
}

// restore puts a customer back after a dismissed case: screening status
// clear, and the status they had before, adjusted for what happened since:
//
//   - a customer who was active returns to active only if their KYC is
//     still verified (it may have lapsed during the review; renewing then
//     activates them, because screening is clear);
//   - a customer who was pending becomes active if KYC was verified while
//     they were suspended (the reconciler then opens their account), else
//     pending again;
//   - a customer who was already suspended for another reason stays so.
func (s *Store) restore(ctx context.Context, tx pgx.Tx, q *sqlcgen.Queries, customerID, caseID uuid.UUID,
	previous sqlcgen.CustomersCustomerStatus, verifiedTier, approver, reason string) error {
	cust, err := q.LockCustomerForScreening(ctx, customerID)
	if err != nil {
		return err
	}
	status, tier := cust.Status, cust.Tier
	if cust.Status == sqlcgen.CustomersCustomerStatusSuspended {
		verified := false
		rec, err := q.GetLatestKycRecord(ctx, customerID)
		switch {
		case err == nil:
			verified = rec.State == sqlcgen.CustomersKycStateVerified
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		switch previous {
		case sqlcgen.CustomersCustomerStatusActive:
			if verified {
				status = sqlcgen.CustomersCustomerStatusActive
			}
		case sqlcgen.CustomersCustomerStatusPending:
			status = sqlcgen.CustomersCustomerStatusPending
			if verified {
				status = sqlcgen.CustomersCustomerStatusActive
			}
		}
		if status == sqlcgen.CustomersCustomerStatusActive && tier == "basic" {
			tier = verifiedTier
		}
	}
	if err := q.SetCustomerScreeningState(ctx, sqlcgen.SetCustomerScreeningStateParams{
		ID: customerID, Status: status, Tier: tier, ScreeningStatus: sqlcgen.CustomersScreeningStatusClear}); err != nil {
		return err
	}
	subject := customerID.String()
	d := map[string]any{"case_id": caseID.String()}
	if approver != "" {
		d["approved"] = true
	}
	if err := s.audit.Record(ctx, tx, ActionScreeningCleared, subject, d); err != nil {
		return err
	}
	if err := emit(ctx, tx, customerID, TypeScreeningDismissed, &eventsv1.ScreeningMatchDismissed{
		CustomerId: subject, CaseId: caseID.String(), SecondApproval: approver != ""}); err != nil {
		return err
	}
	if status != cust.Status {
		if err := s.audit.Record(ctx, tx, ActionCustomerRestored, subject, map[string]any{
			"from": string(cust.Status), "to": string(status), "case_id": caseID.String()}); err != nil {
			return err
		}
		return emitStatus(ctx, tx, customerID, string(cust.Status), string(status), reason, caseID, uuid.Nil)
	}
	return nil
}

// CaseToSync is a case whose ledger accounts may not yet reflect it.
type CaseToSync struct {
	CaseID, CustomerID uuid.UUID
	State              string
}

// CasesToSync returns open and confirmed cases not yet marked synced.
func (s *Store) CasesToSync(ctx context.Context, id db.Identity, limit int32) ([]CaseToSync, error) {
	var out []CaseToSync
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListScreeningCasesToSync(ctx, limit)
		for _, r := range rows {
			out = append(out, CaseToSync{CaseID: r.ID, CustomerID: r.CustomerID, State: string(r.State)})
		}
		return err
	})
	return out, err
}

// MarkCaseSynced records that the customer's ledger accounts reflect the
// case: blocked for an open one, frozen for a confirmed one. state is the
// state the sync was for; if the case has moved on, nothing is recorded.
func (s *Store) MarkCaseSynced(ctx context.Context, id db.Identity, caseID uuid.UUID, state string) error {
	return s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		locked, err := q.LockScreeningCase(ctx, caseID)
		if err != nil {
			return err
		}
		if string(locked.State) != state {
			return nil
		}
		if err := q.MarkScreeningCaseSynced(ctx, caseID); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionLedgerSynced, locked.CustomerID.String(), map[string]any{
			"case_id": caseID.String(), "state": state})
	})
}

// Screenable is what screening reads of a customer.
type Screenable struct {
	ID          uuid.UUID
	FullName    string
	DateOfBirth time.Time
	Nationality string
}

// ListForScreening returns up to limit customers (not closed) with an id
// above after, in id order: pass uuid.Nil first, then the last id returned.
func (s *Store) ListForScreening(ctx context.Context, id db.Identity, after uuid.UUID, limit int32) ([]Screenable, error) {
	var out []Screenable
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListCustomersForScreening(ctx, sqlcgen.ListCustomersForScreeningParams{After: after, MaxRows: limit})
		for _, r := range rows {
			out = append(out, Screenable(r))
		}
		return err
	})
	return out, err
}

// ListUnscreened returns up to limit customers (not closed) never screened:
// a creation that crashed before its screening.
func (s *Store) ListUnscreened(ctx context.Context, id db.Identity, limit int32) ([]Screenable, error) {
	var out []Screenable
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		rows, err := q.ListUnscreenedCustomers(ctx, limit)
		for _, r := range rows {
			out = append(out, Screenable(r))
		}
		return err
	})
	return out, err
}
