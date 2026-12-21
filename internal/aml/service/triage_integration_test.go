package service_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// TestTriageDraftOverGRPC: console staff read an alert's triage draft
// through the real server, policy and interceptors; no other service and
// no non-staff actor can; the read is audited and nothing of the draft is
// logged.
func TestTriageDraftOverGRPC(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	const alertID = "structuring:c1:p1:in"
	upsertAlert := func(version int32) {
		t.Helper()
		if err := st.Engine(ctx, db.Identity{Service: "aml", Actor: "system:aml-engine"}, func(et *store.EngineTx) error {
			_, err := et.UpsertAlert(ctx, store.NewAlert{ID: alertID, Rule: "structuring", CustomerID: "c1",
				CustomerIds: []string{"c1"}, WindowStart: t0, WindowEnd: t0.Add(time.Hour), EvidenceIds: []string{"p1:in"},
				Reason: "5 inbound transfers", Version: version})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	upsertAlert(1)

	logs := &logBuf{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, err := service.New(st, service.MetadataIdentity{}, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := service.NewGRPCServer(svc, service.ServerOptions{Policy: service.AmlPolicy(), Caller: service.MetadataService, Logger: log})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(ctx) })
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := amlv1.NewAmlServiceClient(conn)
	as := func(svcName, actor string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, service.ServiceHeader, svcName, service.ActorHeader, actor)
	}
	staff := as(service.Console, "user:analyst-1")
	req := &amlv1.GetTriageDraftRequest{AlertId: alertID}

	_, err = c.GetTriageDraft(staff, req)
	if status.Code(err) != codes.NotFound || service.Reason(err) != "TRIAGE_DRAFT_NOT_FOUND" {
		t.Fatalf("before any draft: %v", err)
	}
	_, err = c.GetTriageDraft(staff, &amlv1.GetTriageDraftRequest{AlertId: "structuring:c1:nope"})
	if service.Reason(err) != "ALERT_NOT_FOUND" {
		t.Fatalf("unknown alert: %v", err)
	}
	if _, err = c.GetTriageDraft(staff, &amlv1.GetTriageDraftRequest{AlertId: "bad id"}); service.Reason(err) != "INVALID_REQUEST" {
		t.Fatalf("malformed id: %v", err)
	}

	const point = "Five inbound transfers of AED 9,500.00 within one hour from X1."
	if ok, err := st.SaveTriageDraft(ctx, db.Identity{Service: "aml-triage", Actor: "system:aml-triage"}, store.TriageDraft{
		AlertID: alertID, AlertVersion: 1, Outcome: store.TriageDrafted, RiskLevel: "medium", RecommendedAction: "needs_review",
		Confidence: 0.6, Rationale: []store.TriagePoint{{Point: point, EvidenceIDs: []string{"p1:in"}}},
		Refs: map[string]string{"E1": "p1:in", "C1": "c1", "X1": "ext-1"}, Model: "deepseek/deepseek-flash",
		PromptVersion: "triage-v1", PromptSHA256: bytes.Repeat([]byte{1}, 32), ResponseSHA256: bytes.Repeat([]byte{2}, 32),
		Latency: 850 * time.Millisecond, Attempts: 1, PromptTokens: 700, CompletionTokens: 90}); err != nil || !ok {
		t.Fatalf("seed draft: %v %v", ok, err)
	}

	got, err := c.GetTriageDraft(staff, req)
	if err != nil {
		t.Fatal(err)
	}
	dr := got.GetDraft()
	if got.GetStale() || got.GetAlertVersion() != 1 || dr.GetOutcome() != amlv1.TriageOutcome_TRIAGE_OUTCOME_DRAFTED ||
		dr.GetRiskLevel() != amlv1.TriageRisk_TRIAGE_RISK_MEDIUM || dr.GetRecommendedAction() != amlv1.TriageAction_TRIAGE_ACTION_NEEDS_REVIEW ||
		dr.GetConfidence() != 0.6 || dr.GetRationale()[0].GetPoint() != point || dr.GetRationale()[0].GetEvidenceEventIds()[0] != "p1:in" ||
		dr.GetReferences()["X1"] != "ext-1" || dr.GetModel() != "deepseek/deepseek-flash" || dr.GetLatencyMs() != 850 ||
		dr.GetPromptTokens() != 700 || len(dr.GetPromptSha256()) != 64 {
		t.Fatalf("draft: %v", got)
	}
	// The engine extends the alert: the draft is now stale.
	upsertAlert(2)
	if got, err = c.GetTriageDraft(staff, req); err != nil || !got.GetStale() || got.GetAlertVersion() != 2 {
		t.Fatalf("stale: %v %v", got, err)
	}

	// Nobody else: every other service, and non-staff actors in the console.
	for _, svcName := range []string{"api", "payments", "customers", "ledger", "aml", "aml-triage"} {
		_, err := c.GetTriageDraft(as(svcName, "user:analyst-1"), req)
		if status.Code(err) != codes.PermissionDenied || service.Reason(err) != "RPC_NOT_ALLOWED" {
			t.Errorf("%s: %v", svcName, err)
		}
	}
	for _, actor := range []string{"customer:c1", "system:aml-triage"} {
		_, err := c.GetTriageDraft(as(service.Console, actor), req)
		if status.Code(err) != codes.PermissionDenied || service.Reason(err) != "STAFF_ONLY" {
			t.Errorf("%s: %v", actor, err)
		}
	}

	var views int
	if err := d.Auditor.QueryRow(ctx, `SELECT count(*) FROM aml.audit_log WHERE action = 'triage.viewed' AND subject = $1
		AND actor = 'user:analyst-1'`, alertID).Scan(&views); err != nil || views != 2 {
		t.Fatalf("audited reads: %d %v", views, err)
	}
	if bytes.Contains([]byte(logs.String()), []byte("inbound transfers")) {
		t.Fatal("the draft's text reached the logs")
	}
}
