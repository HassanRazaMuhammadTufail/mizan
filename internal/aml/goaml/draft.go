package goaml

import (
	"errors"
	"sort"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
)

// State of a Draft.
type State int

// Draft states.
const (
	Drafted State = iota
	Approved
)

// Lifecycle errors.
var (
	ErrNoDrafter    = errors.New("goaml: drafter required")
	ErrNoApprover   = errors.New("goaml: approver required")
	ErrSelfApproval = errors.New("goaml: approver must differ from drafter")
	ErrNotDraft     = errors.New("goaml: draft is not awaiting approval")
	ErrNotApproved  = errors.New("goaml: draft is not approved")
)

// Entity is the reporting-entity part of a report, fixed per bank.
type Entity struct {
	RentityID     int64
	RentityBranch string
}

// Evidence is what the drafter (the agent or an analyst) adds to an alert.
type Evidence struct {
	Entity       Entity
	ReportCode   string // STR or SAR
	Reference    string // entity_reference
	Narrative    string // appended to the rule's reason
	Action       string
	Transactions []Transaction
	Indicators   []string
}

// Draft is a report waiting for, or past, second-person approval. It is
// in-memory only; persistence arrives with the AML service.
type Draft struct {
	AlertID    string
	AlertRule  string
	Report     Report // SubmissionDate is set at Export
	DraftedBy  string
	ApprovedBy string
	ApprovedAt time.Time
	State      State
}

// NewDraft builds a Draft from an alert and evidence. The reason is the
// alert's rule reason followed by the narrative. The report is validated
// (with a placeholder submission date) so a bad draft fails early.
func NewDraft(a rules.Alert, ev Evidence, drafter string) (*Draft, error) {
	if drafter == "" {
		return nil, ErrNoDrafter
	}
	reason := a.Reason
	if ev.Narrative != "" {
		if reason != "" {
			reason += "\n"
		}
		reason += ev.Narrative
	}
	d := &Draft{
		AlertID: a.ID, AlertRule: a.Rule, DraftedBy: drafter,
		Report: Report{
			RentityID: ev.Entity.RentityID, RentityBranch: ev.Entity.RentityBranch,
			SubmissionCode: "E", ReportCode: ev.ReportCode, EntityReference: ev.Reference,
			Reason: reason, Action: ev.Action,
			Transactions: append([]Transaction(nil), ev.Transactions...),
			Indicators:   append([]string(nil), ev.Indicators...),
		},
	}
	sort.SliceStable(d.Report.Transactions, func(i, j int) bool {
		return d.Report.Transactions[i].Date.Before(d.Report.Transactions[j].Date)
	})
	probe := d.Report
	probe.SubmissionDate = time.Unix(1, 0)
	if err := probe.validate(); err != nil {
		return nil, err
	}
	return d, nil
}

// Approve records the compliance officer's approval. The approver must be
// someone other than the drafter, compared after exact match of ids.
func (d *Draft) Approve(by string, at time.Time) error {
	switch {
	case by == "":
		return ErrNoApprover
	case by == d.DraftedBy:
		return ErrSelfApproval
	case d.State != Drafted:
		return ErrNotDraft
	}
	d.ApprovedBy, d.ApprovedAt, d.State = by, at, Approved
	return nil
}

// Export returns the XML, only from an approved draft. submitted is the
// submission_date written to the file.
func (d *Draft) Export(submitted time.Time) ([]byte, error) {
	if d.State != Approved {
		return nil, ErrNotApproved
	}
	r := d.Report
	r.SubmissionDate = submitted
	return Build(r)
}
