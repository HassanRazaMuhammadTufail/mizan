package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// STR case types, as sqlc generates them.
type (
	// Str is an STR case row.
	Str = sqlcgen.AmlStr
	// StrExport is one recorded export.
	StrExport = sqlcgen.AmlStrExport
	// StrState is the case's state enum.
	StrState = sqlcgen.AmlStrState
	// StrEndReason is why a case was rejected or withdrawn.
	StrEndReason = sqlcgen.AmlStrEndReason
)

// STR states.
const (
	StrDrafted   = sqlcgen.AmlStrStateDrafted
	StrApproved  = sqlcgen.AmlStrStateApproved
	StrRejected  = sqlcgen.AmlStrStateRejected
	StrWithdrawn = sqlcgen.AmlStrStateWithdrawn
	StrExported  = sqlcgen.AmlStrStateExported
)

// STR audit actions written by the store (reads). Changes are audited by
// the database's triggers: str.drafted, str.approved, str.rejected,
// str.withdrawn, str.exported and str.export_recorded.
const (
	ActionStrViewed = "str.viewed"
	ActionStrListed = "str.listed"
)

// The report's fixed parts for a case built from the AML store.
const (
	// InstitutionName names our side's institution in the report.
	InstitutionName = "Mizan Bank"
	// Unresolved stands in for what the AML store does not hold: the other
	// bank's name. The console resolves parties before filing (P6).
	Unresolved = "UNRESOLVED"
	// UnknownRef is the account reference of a counterparty the payment did
	// not identify.
	UnknownRef = "UNKNOWN"
)

// STR errors. Each matches a SQLSTATE the triggers raise, so the database
// refuses the same things when the store is bypassed.
var (
	// ErrStrState: the case's state does not allow this (MA006).
	ErrStrState = errors.New("store: STR state does not allow this")
	// ErrLiveStr: the alert has a drafted, approved or exported STR (MA007,
	// or the one-live-STR-per-alert index).
	ErrLiveStr = errors.New("store: the alert has a live STR")
	// ErrSeparation: the drafter may not approve or reject; only the drafter
	// withdraws a draft (MA008).
	ErrSeparation = errors.New("store: separation of duties")
	// ErrNotOfficer: the actor is not a registered compliance officer, or
	// not staff (MA009).
	ErrNotOfficer = errors.New("store: not a compliance officer")
	// ErrExportDiffers: an export's bytes differ from the first (MA010). A
	// bug: the build is deterministic.
	ErrExportDiffers = errors.New("store: export differs from the first")
	// ErrNotReportable: the evidence cannot be built into a report. Wraps a
	// *goaml.FieldError naming the field (never the value).
	ErrNotReportable = errors.New("store: evidence is not reportable")
	// ErrNoEntity: no reporting entity id is configured, so nothing is
	// exported.
	ErrNoEntity = errors.New("store: no reporting entity configured")
)

// StrFilter narrows ListStrs. Zero fields match everything.
type StrFilter struct {
	AlertID string
	States  []StrState
}

// DraftStr drafts an STR from an escalated alert: the alert's reason and
// evidence are copied into the case, and the report is built once (with a
// placeholder entity and date) so evidence that cannot be reported fails
// now, not at export. The drafter is the transaction's actor.
func (s *Store) DraftStr(ctx context.Context, id db.Identity, alertID, typology, narrative string) (Str, error) {
	var out Str
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		a, err := q.GetAlert(ctx, alertID)
		if err != nil {
			return err
		}
		if a.Status != StatusEscalated {
			return StatusError{Status: a.Status}
		}
		ms, err := q.StrMovements(ctx, a.EvidenceIds)
		if err != nil {
			return err
		}
		probe := Str{ID: uuid.Nil, Typology: typology, Narrative: narrative, AlertReason: a.Reason,
			EvidenceIds: a.EvidenceIds, ApprovedAt: pgtype.Timestamptz{Time: time.Unix(1, 0), Valid: true}}
		if _, err := StrXML(goaml.Entity{RentityID: 1}, probe, ms); err != nil {
			return err
		}
		out, err = q.InsertStr(ctx, sqlcgen.InsertStrParams{AlertID: alertID, Typology: typology,
			Narrative: narrative, AlertReason: a.Reason, EvidenceIds: a.EvidenceIds})
		return err
	})
	return out, err
}

// GetStr returns a case and its exports, oldest first, and audits the read.
func (s *Store) GetStr(ctx context.Context, id db.Identity, strID uuid.UUID) (Str, []StrExport, error) {
	var c Str
	var xs []StrExport
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		if c, err = q.GetStr(ctx, strID); err != nil {
			return err
		}
		if xs, err = q.StrExports(ctx, strID); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionStrViewed, strID.String(), map[string]any{"state": string(c.State)})
	})
	return c, xs, err
}

// ListStrs returns up to limit cases, newest first, and audits the read.
func (s *Store) ListStrs(ctx context.Context, id db.Identity, f StrFilter, limit int) ([]Str, error) {
	states := make([]string, len(f.States))
	for i, st := range f.States {
		states[i] = string(st)
	}
	var out []Str
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.ListStrs(ctx, sqlcgen.ListStrsParams{AlertID: text(f.AlertID), States: states,
			MaxRows: int32(limit)}) // #nosec G115 -- callers bound limit
		if err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionStrListed, "strs", map[string]any{"alert_id": f.AlertID,
			"states": states, "returned": len(out)})
	})
	return out, err
}

// ApproveStr approves a drafted case. The database checks that the actor
// is a compliance officer and not the drafter, and records who and when.
func (s *Store) ApproveStr(ctx context.Context, id db.Identity, strID uuid.UUID) (Str, error) {
	return s.setStrState(ctx, id, strID, StrApproved, "")
}

// RejectStr rejects a drafted case with a reason code.
func (s *Store) RejectStr(ctx context.Context, id db.Identity, strID uuid.UUID, reason StrEndReason) (Str, error) {
	return s.setStrState(ctx, id, strID, StrRejected, reason)
}

// WithdrawStr withdraws a drafted (by its drafter) or approved (by a
// compliance officer) case with a reason code.
func (s *Store) WithdrawStr(ctx context.Context, id db.Identity, strID uuid.UUID, reason StrEndReason) (Str, error) {
	return s.setStrState(ctx, id, strID, StrWithdrawn, reason)
}

func (s *Store) setStrState(ctx context.Context, id db.Identity, strID uuid.UUID, to StrState, reason StrEndReason) (Str, error) {
	var out Str
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.SetStrState(ctx, sqlcgen.SetStrStateParams{ID: strID, State: to,
			EndReason: sqlcgen.NullAmlStrEndReason{AmlStrEndReason: reason, Valid: reason != ""}})
		return err
	})
	return out, err
}

// Export is the result of ExportStr.
type Export struct {
	Str    Str
	XML    []byte
	SHA256 [32]byte
}

// ExportStr builds the report of an approved or exported case, records
// the export with the file's hash and, on the first export, moves the case
// to exported. The file depends only on the case, its movements and entity
// (the submission date is the approval time), so every export of a case is
// the same bytes; the database refuses one that is not (MA010).
func (s *Store) ExportStr(ctx context.Context, id db.Identity, strID uuid.UUID, entity goaml.Entity) (Export, error) {
	var out Export
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		c, err := q.LockStr(ctx, strID)
		if err != nil {
			return err
		}
		if c.State != StrApproved && c.State != StrExported {
			return fmt.Errorf("%w (STR is %s)", ErrStrState, c.State)
		}
		ms, err := q.StrMovements(ctx, c.EvidenceIds)
		if err != nil {
			return err
		}
		if out.XML, err = StrXML(entity, c, ms); err != nil {
			return err
		}
		out.SHA256 = sha256.Sum256(out.XML)
		if _, err = q.InsertStrExport(ctx, sqlcgen.InsertStrExportParams{StrID: strID, XmlSha256: out.SHA256[:],
			XmlBytes: int32(len(out.XML))}); err != nil { // #nosec G115 -- a report is far below 2 GiB
			return err
		}
		if c.State == StrApproved {
			c, err = q.SetStrState(ctx, sqlcgen.SetStrStateParams{ID: strID, State: StrExported})
		}
		out.Str = c
		return err
	})
	return out, err
}

// StrXML builds the goAML-style report of a case from its movements.
// Parties are given by reference: our side by its ledger account id (the
// customer id as client number), the other side by the reference payments
// recorded. Names and IBANs are not in the AML store; the console resolves
// them before filing.
func StrXML(entity goaml.Entity, c Str, ms []sqlcgen.StrMovementsRow) ([]byte, error) {
	if len(ms) != len(c.EvidenceIds) {
		return nil, fmt.Errorf("%w: %d of %d evidence movements found", ErrNotReportable, len(ms), len(c.EvidenceIds))
	}
	r := goaml.Report{
		RentityID: entity.RentityID, RentityBranch: entity.RentityBranch,
		SubmissionCode: "E", ReportCode: "STR", EntityReference: "MZN-STR-" + c.ID.String(),
		SubmissionDate: c.ApprovedAt.Time, Reason: c.AlertReason + "\n" + c.Narrative,
		Indicators: []string{c.Typology},
	}
	for _, m := range ms {
		if m.Currency != goaml.LocalCcy {
			return nil, fmt.Errorf("%w: %w", ErrNotReportable,
				&goaml.FieldError{Path: "report/transaction/amount_local", Reason: "only AED movements are reported"})
		}
		ours := goaml.Party{MyClient: true, FundsCode: "L", Country: "AE", Account: &goaml.Account{
			InstitutionName: InstitutionName, Ref: m.AccountRef, CurrencyCode: goaml.LocalCcy, ClientNumber: m.CustomerID}}
		ref := m.CounterpartyRef.String
		if ref == "" {
			ref = UnknownRef
		}
		theirs := goaml.Party{FundsCode: "L", Country: "AE", Account: &goaml.Account{
			InstitutionName: Unresolved, Ref: ref, CurrencyCode: goaml.LocalCcy}}
		t := goaml.Transaction{Number: m.ID, InternalRef: m.PaymentID, Date: m.OccurredAt, ModeCode: "O",
			AmountMinor: m.AmountMinor, From: ours, To: theirs}
		if m.Direction == In {
			t.From, t.To = theirs, ours
		}
		r.Transactions = append(r.Transactions, t)
	}
	if entity.RentityID <= 0 {
		return nil, ErrNoEntity
	}
	b, err := goaml.Build(r)
	var fe *goaml.FieldError
	if errors.As(err, &fe) {
		return nil, fmt.Errorf("%w: %w", ErrNotReportable, err)
	}
	return b, err
}
