package service

import (
	"context"
	"encoding/hex"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
)

// GetTriageDraft implements amlv1.AmlServiceServer: the newest advisory
// triage draft for an alert (P5.4). Staff only, console only, audited.
func (s *Service) GetTriageDraft(ctx context.Context, req *amlv1.GetTriageDraftRequest) (*amlv1.GetTriageDraftResponse, error) {
	id, err := s.who(ctx)
	if err != nil {
		return nil, err
	}
	if !alertIDPattern.MatchString(req.GetAlertId()) {
		return nil, invalid("alert_id", "alert_id is malformed")
	}
	a, d, err := s.st.LatestTriageDraft(ctx, id, req.GetAlertId())
	if errors.Is(err, store.ErrNoTriageDraft) {
		return nil, newError(codes.NotFound, amlv1.ErrorReason_ERROR_REASON_TRIAGE_DRAFT_NOT_FOUND,
			"the alert has no triage draft yet", nil)
	}
	if err != nil {
		return nil, s.fail(ctx, err)
	}
	return &amlv1.GetTriageDraftResponse{Draft: triageToProto(d), AlertVersion: a.Version,
		Stale: d.AlertVersion != a.Version}, nil
}

var (
	triageOutcomes = map[store.TriageOutcome]amlv1.TriageOutcome{
		store.TriageDrafted: amlv1.TriageOutcome_TRIAGE_OUTCOME_DRAFTED,
		store.TriageRefused: amlv1.TriageOutcome_TRIAGE_OUTCOME_REFUSED,
	}
	triageRisks = map[store.TriageRisk]amlv1.TriageRisk{
		"low": amlv1.TriageRisk_TRIAGE_RISK_LOW, "medium": amlv1.TriageRisk_TRIAGE_RISK_MEDIUM,
		"high": amlv1.TriageRisk_TRIAGE_RISK_HIGH,
	}
	triageActions = map[store.TriageAction]amlv1.TriageAction{
		"close_false_positive": amlv1.TriageAction_TRIAGE_ACTION_CLOSE_FALSE_POSITIVE,
		"close_low_risk":       amlv1.TriageAction_TRIAGE_ACTION_CLOSE_LOW_RISK,
		"needs_review":         amlv1.TriageAction_TRIAGE_ACTION_NEEDS_REVIEW,
		"escalate":             amlv1.TriageAction_TRIAGE_ACTION_ESCALATE,
	}
)

func triageToProto(d store.TriageDraft) *amlv1.TriageDraft {
	out := &amlv1.TriageDraft{AlertId: d.AlertID, AlertVersion: d.AlertVersion, Outcome: triageOutcomes[d.Outcome],
		RiskLevel: triageRisks[d.RiskLevel], RecommendedAction: triageActions[d.RecommendedAction],
		Confidence: d.Confidence, References: d.Refs, RefusalCode: d.RefusalCode, Model: d.Model,
		PromptVersion: d.PromptVersion, PromptSha256: hex.EncodeToString(d.PromptSHA256),
		ResponseSha256:   hex.EncodeToString(d.ResponseSHA256),
		LatencyMs:        int32(min(d.Latency.Milliseconds(), 1<<31-1)), // #nosec G115 -- bounded
		Attempts:         int32(d.Attempts),                             // #nosec G115 -- at most 20
		PromptTokens:     int32(d.PromptTokens),                         // #nosec G115 -- stored as integer
		CompletionTokens: int32(d.CompletionTokens),                     // #nosec G115 -- stored as integer
		CreatedAt:        timestamppb.New(d.CreatedAt)}
	for _, p := range d.Rationale {
		out.Rationale = append(out.Rationale, &amlv1.TriagePoint{Point: p.Point, EvidenceEventIds: p.EvidenceIDs})
	}
	return out
}
