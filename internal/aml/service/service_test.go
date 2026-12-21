package service

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

func wantReason(t *testing.T, err error, code codes.Code, reason amlv1.ErrorReason) {
	t.Helper()
	if status.Code(err) != code || Reason(err) != ReasonName(reason) {
		t.Fatalf("got %v (reason %q), want %s %s", err, Reason(err), code, ReasonName(reason))
	}
}

func TestPolicyCoversEveryRPC(t *testing.T) {
	p := AmlPolicy()
	for _, m := range amlv1.AmlService_ServiceDesc.Methods {
		full := "/" + amlv1.AmlService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := p[full]; !ok {
			t.Errorf("no policy row for %s", full)
		}
		for _, svc := range []string{"api", "payments", "customers", "ledger", "aml", "prove"} {
			if p.Allows(full, svc) {
				t.Errorf("%s may call %s", svc, full)
			}
		}
		for _, svc := range []string{Console, StaffAPI} {
			if !p.Allows(full, svc) {
				t.Errorf("%s may not call %s", svc, full)
			}
		}
	}
}

func TestIdentityAndStaff(t *testing.T) {
	in := func(kv ...string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(kv...))
	}
	id, err := MetadataIdentity{}.Identity(in(ServiceHeader, Console, ActorHeader, "user:ana"))
	if err != nil || staff(id) != nil {
		t.Fatalf("%+v %v", id, err)
	}
	_, err = MetadataIdentity{}.Identity(in(ServiceHeader, Console))
	wantReason(t, err, codes.Unauthenticated, amlv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
	for _, actor := range []string{"customer:c1", "system:job"} {
		wantReason(t, staff(db.Identity{Service: Console, Actor: actor}), codes.PermissionDenied,
			amlv1.ErrorReason_ERROR_REASON_STAFF_ONLY)
	}
}

func TestPageToken(t *testing.T) {
	k := store.PageKey{CreatedAt: time.Date(2026, 3, 1, 10, 0, 0, 123456000, time.UTC), ID: "velocity:c1:p1:in"}
	got, err := decodeToken(encodeToken(k))
	if err != nil || got.ID != k.ID || !got.CreatedAt.Equal(k.CreatedAt) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range []string{"!!", "bm9waXBl", encodeToken(store.PageKey{ID: "x y"})} {
		if _, err := decodeToken(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEnumsRoundTrip(t *testing.T) {
	for p, s := range statuses {
		if statusToProto(s) != p {
			t.Errorf("status %s", s)
		}
	}
	for p, r := range closeReasons {
		if closeReasonToProto(r) != p {
			t.Errorf("reason %s", r)
		}
	}
	if _, ok := closeReasonFromProto(amlv1.CloseReason_CLOSE_REASON_UNSPECIFIED); ok {
		t.Error("an unspecified close reason is not a reason")
	}
}

func TestTriageEnumsCovered(t *testing.T) {
	for _, o := range []store.TriageOutcome{store.TriageDrafted, store.TriageRefused} {
		if triageOutcomes[o] == amlv1.TriageOutcome_TRIAGE_OUTCOME_UNSPECIFIED {
			t.Errorf("outcome %s", o)
		}
	}
	for _, r := range []store.TriageRisk{"low", "medium", "high"} {
		if triageRisks[r] == amlv1.TriageRisk_TRIAGE_RISK_UNSPECIFIED {
			t.Errorf("risk %s", r)
		}
	}
	for _, a := range []store.TriageAction{"close_false_positive", "close_low_risk", "needs_review", "escalate"} {
		if triageActions[a] == amlv1.TriageAction_TRIAGE_ACTION_UNSPECIFIED {
			t.Errorf("action %s", a)
		}
	}
	d := triageToProto(store.TriageDraft{AlertID: "velocity:c1:p1:in", AlertVersion: 2, Outcome: store.TriageRefused,
		RefusalCode: "unknown_evidence", PromptSHA256: make([]byte, 32)})
	if d.GetOutcome() != amlv1.TriageOutcome_TRIAGE_OUTCOME_REFUSED || d.GetRiskLevel() != amlv1.TriageRisk_TRIAGE_RISK_UNSPECIFIED ||
		len(d.GetPromptSha256()) != 64 || d.GetResponseSha256() != "" {
		t.Fatalf("%v", d)
	}
}
