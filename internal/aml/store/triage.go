package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Audit actions for triage drafts (P5.4). Ids, codes and hashes only.
const (
	ActionTriageDrafted = "triage.drafted"
	ActionTriageRefused = "triage.refused"
	ActionTriageViewed  = "triage.viewed"
)

// ErrNoTriageDraft is returned when an alert exists but has no triage draft.
var ErrNoTriageDraft = errors.New("store: no triage draft")

// Triage enums, as sqlc generates them.
type (
	// TriageOutcome is drafted or refused.
	TriageOutcome = sqlcgen.AmlTriageOutcome
	// TriageRisk is low, medium or high.
	TriageRisk = sqlcgen.AmlTriageRisk
	// TriageAction is the recommended action.
	TriageAction = sqlcgen.AmlTriageAction
	// EvidenceMovement is a movement as the triage prompt may use it.
	EvidenceMovement = sqlcgen.TriageEvidenceRow
)

// Triage enum values.
const (
	TriageDrafted = sqlcgen.AmlTriageOutcomeDrafted
	TriageRefused = sqlcgen.AmlTriageOutcomeRefused
)

// TriagePoint is one rationale point of a stored draft: the model's text and
// the movement ids it cites.
type TriagePoint struct {
	Point       string   `json:"point"`
	EvidenceIDs []string `json:"evidence_ids"`
}

// TriageDraft is an advisory draft for one version of an alert.
type TriageDraft struct {
	AlertID           string
	AlertVersion      int32
	Outcome           TriageOutcome
	RiskLevel         TriageRisk   // "" when refused
	RecommendedAction TriageAction // "" when refused
	Confidence        float64      // 0 when refused
	Rationale         []TriagePoint
	Refs              map[string]string // prompt reference -> id
	RefusalCode       string
	Model             string
	PromptVersion     string
	PromptSHA256      []byte // nil when no prompt was built
	ResponseSHA256    []byte // nil when there was no answer
	Latency           time.Duration
	Attempts          int
	PromptTokens      int
	CompletionTokens  int
	Service, Actor    string    // set by the database
	CreatedAt         time.Time // set by the database
}

// PendingTriage returns up to limit alerts in review whose current version
// has no draft, oldest change first. Not audited: the worker's read is
// recorded with the draft it leads to.
func (s *Store) PendingTriage(ctx context.Context, id db.Identity, limit int) ([]Alert, error) {
	var out []Alert
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.PendingTriage(ctx, int32(limit)) // #nosec G115 -- callers bound limit
		return err
	})
	return out, err
}

// TriageEvidence returns the movements with these ids, in time order.
func (s *Store) TriageEvidence(ctx context.Context, id db.Identity, ids []string) ([]EvidenceMovement, error) {
	var out []EvidenceMovement
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		out, err = q.TriageEvidence(ctx, ids)
		return err
	})
	return out, err
}

// SaveTriageDraft stores d and audits it, in one transaction. It returns
// false if the alert version already had a draft (nothing is written).
func (s *Store) SaveTriageDraft(ctx context.Context, id db.Identity, d TriageDraft) (bool, error) {
	p := sqlcgen.InsertTriageDraftParams{
		AlertID: d.AlertID, AlertVersion: d.AlertVersion, Outcome: d.Outcome, Model: d.Model,
		PromptVersion: d.PromptVersion, PromptSha256: d.PromptSHA256, ResponseSha256: d.ResponseSHA256,
		LatencyMs:        int32(min(d.Latency.Milliseconds(), math.MaxInt32)),   // #nosec G115 -- bounded above
		Attempts:         int16(min(max(d.Attempts, 0), 20)),                    // #nosec G115 -- bounded
		PromptTokens:     int32(min(max(d.PromptTokens, 0), math.MaxInt32)),     // #nosec G115 -- bounded
		CompletionTokens: int32(min(max(d.CompletionTokens, 0), math.MaxInt32)), // #nosec G115 -- bounded
		RefusalCode:      text(d.RefusalCode),
	}
	refs := d.Refs
	if refs == nil {
		refs = map[string]string{}
	}
	var err error
	if p.Refs, err = json.Marshal(refs); err != nil {
		return false, err
	}
	if d.Outcome == TriageDrafted {
		p.RiskLevel = sqlcgen.NullAmlTriageRisk{AmlTriageRisk: d.RiskLevel, Valid: true}
		p.RecommendedAction = sqlcgen.NullAmlTriageAction{AmlTriageAction: d.RecommendedAction, Valid: true}
		p.Confidence = pgtype.Numeric{Int: big.NewInt(int64(math.Round(d.Confidence * 1000))), Exp: -3, Valid: true}
		if p.Rationale, err = json.Marshal(d.Rationale); err != nil {
			return false, err
		}
	}
	action := ActionTriageDrafted
	if d.Outcome == TriageRefused {
		action = ActionTriageRefused
	}
	var inserted bool
	err = s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		n, err := q.InsertTriageDraft(ctx, p)
		if err != nil || n == 0 {
			return err
		}
		inserted = true
		return s.audit.Record(ctx, tx, action, d.AlertID, map[string]any{
			"version": d.AlertVersion, "model": d.Model, "prompt_version": d.PromptVersion,
			"prompt_sha256": hexOrEmpty(d.PromptSHA256), "response_sha256": hexOrEmpty(d.ResponseSHA256),
			"risk_level": string(d.RiskLevel), "recommended_action": string(d.RecommendedAction),
			"refusal_code": d.RefusalCode, "attempts": d.Attempts})
	})
	return inserted, err
}

// LatestTriageDraft returns the alert and its newest triage draft, and
// audits the read. ErrNotFound: no such alert; ErrNoTriageDraft: no draft.
func (s *Store) LatestTriageDraft(ctx context.Context, id db.Identity, alertID string) (Alert, TriageDraft, error) {
	var a Alert
	var d TriageDraft
	err := s.run(ctx, id, func(tx pgx.Tx, q *sqlcgen.Queries) error {
		var err error
		if a, err = q.GetAlert(ctx, alertID); err != nil {
			return err
		}
		row, err := q.LatestTriageDraft(ctx, alertID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoTriageDraft
		}
		if err != nil {
			return err
		}
		if d, err = draftFromRow(row); err != nil {
			return err
		}
		return s.audit.Record(ctx, tx, ActionTriageViewed, alertID, map[string]any{
			"version": d.AlertVersion, "outcome": string(d.Outcome)})
	})
	return a, d, err
}

// ReserveTriageCall counts one model call against day (UTC), unless the
// day already reached maxCalls calls or maxTokens tokens: then it returns
// false and counts nothing.
func (s *Store) ReserveTriageCall(ctx context.Context, id db.Identity, day time.Time, maxCalls int32, maxTokens int64) (bool, error) {
	ok := false
	err := s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		_, err := q.ReserveTriageCall(ctx, sqlcgen.ReserveTriageCallParams{Day: date(day), MaxCalls: maxCalls, MaxTokens: maxTokens})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	return ok, err
}

// AddTriageTokens adds the tokens a call used to day's count.
func (s *Store) AddTriageTokens(ctx context.Context, id db.Identity, day time.Time, tokens int64) error {
	return s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		return q.AddTriageTokens(ctx, sqlcgen.AddTriageTokensParams{Day: date(day), Tokens: tokens})
	})
}

// TriageUsage returns day's calls and tokens (zero if none).
func (s *Store) TriageUsage(ctx context.Context, id db.Identity, day time.Time) (calls int32, tokens int64, err error) {
	err = s.run(ctx, id, func(_ pgx.Tx, q *sqlcgen.Queries) error {
		r, err := q.TriageUsage(ctx, date(day))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		calls, tokens = r.Calls, r.Tokens
		return err
	})
	return calls, tokens, err
}

func draftFromRow(r sqlcgen.AmlTriageDraft) (TriageDraft, error) {
	d := TriageDraft{AlertID: r.AlertID, AlertVersion: r.AlertVersion, Outcome: r.Outcome,
		RefusalCode: r.RefusalCode.String, Model: r.Model, PromptVersion: r.PromptVersion,
		PromptSHA256: r.PromptSha256, ResponseSHA256: r.ResponseSha256,
		Latency: time.Duration(r.LatencyMs) * time.Millisecond, Attempts: int(r.Attempts),
		PromptTokens: int(r.PromptTokens), CompletionTokens: int(r.CompletionTokens),
		Service: r.Service, Actor: r.Actor, CreatedAt: r.CreatedAt}
	if r.RiskLevel.Valid {
		d.RiskLevel = r.RiskLevel.AmlTriageRisk
	}
	if r.RecommendedAction.Valid {
		d.RecommendedAction = r.RecommendedAction.AmlTriageAction
	}
	if r.Confidence.Valid {
		f, err := r.Confidence.Float64Value()
		if err != nil {
			return d, err
		}
		d.Confidence = f.Float64
	}
	if len(r.Rationale) > 0 {
		if err := json.Unmarshal(r.Rationale, &d.Rationale); err != nil {
			return d, fmt.Errorf("store: triage rationale: %w", err)
		}
	}
	if err := json.Unmarshal(r.Refs, &d.Refs); err != nil {
		return d, fmt.Errorf("store: triage refs: %w", err)
	}
	return d, nil
}

func date(t time.Time) pgtype.Date {
	u := t.UTC()
	return pgtype.Date{Time: time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), Valid: true}
}

func hexOrEmpty(b []byte) string {
	if b == nil {
		return ""
	}
	return fmt.Sprintf("%x", b)
}
