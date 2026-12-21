package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// A name that must not appear in any log line.
const secret = "Zayna Qutayba" //nolint:gosec // a fictional name, not a credential

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestStrOverGRPC runs the STR workflow through the real server, policy
// and interceptors over a real database: the console's staff can do it;
// no other service and no non-staff actor reaches any STR RPC; the logs
// never carry the narrative.
func TestStrOverGRPC(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Super.Exec(ctx, "INSERT INTO aml.compliance_officers (actor) VALUES ('user:co-1')"); err != nil {
		t.Fatal(err)
	}
	seed(t, st, d)

	logs := &syncBuf{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, err := service.New(st, service.MetadataIdentity{}, log, service.WithReportingEntity(goaml.Entity{RentityID: 4021}))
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
	reason := func(err error) string { return service.Reason(err) }

	narrative := "Funds from " + secret + " were moved out within the hour.\nPattern repeats weekly."
	analyst, officer := as(service.Console, "user:analyst-1"), as(service.Console, "user:co-1")

	drafted, err := c.DraftStr(analyst, &amlv1.DraftStrRequest{AlertId: alertID, Typology: "RAPID_IN_OUT", Narrative: narrative})
	if err != nil || drafted.GetStr().GetState() != amlv1.StrState_STR_STATE_DRAFTED {
		t.Fatalf("draft: %v %v", drafted, err)
	}
	strID := drafted.GetStr().GetStrId()

	// Tipping-off: every STR RPC, from every other service and from the
	// console for a customer or a system actor, is refused before the store.
	calls := map[string]func(context.Context) error{
		"DraftStr": func(x context.Context) error {
			_, err := c.DraftStr(x, &amlv1.DraftStrRequest{AlertId: alertID, Typology: "X", Narrative: "n"})
			return err
		},
		"GetStr":   func(x context.Context) error { _, err := c.GetStr(x, &amlv1.GetStrRequest{StrId: strID}); return err },
		"ListStrs": func(x context.Context) error { _, err := c.ListStrs(x, &amlv1.ListStrsRequest{}); return err },
		"ApproveStr": func(x context.Context) error {
			_, err := c.ApproveStr(x, &amlv1.ApproveStrRequest{StrId: strID})
			return err
		},
		"RejectStr": func(x context.Context) error {
			_, err := c.RejectStr(x, &amlv1.RejectStrRequest{StrId: strID, Reason: amlv1.StrEndReason_STR_END_REASON_DUPLICATE})
			return err
		},
		"WithdrawStr": func(x context.Context) error {
			_, err := c.WithdrawStr(x, &amlv1.WithdrawStrRequest{StrId: strID, Reason: amlv1.StrEndReason_STR_END_REASON_DUPLICATE})
			return err
		},
		"ExportStr": func(x context.Context) error {
			_, err := c.ExportStr(x, &amlv1.ExportStrRequest{StrId: strID})
			return err
		},
	}
	if len(calls) != countStrRPCs() {
		t.Fatalf("the test covers %d STR RPCs, the service has %d", len(calls), countStrRPCs())
	}
	for name, call := range calls {
		for _, svcName := range []string{"api", "onboarding", "payments", "customers", "ledger", "aml", "notifications"} {
			err := call(as(svcName, "customer:c1"))
			if status.Code(err) != codes.PermissionDenied || reason(err) != "RPC_NOT_ALLOWED" {
				t.Errorf("%s from %s: %v", name, svcName, err)
			}
		}
		for _, actor := range []string{"customer:c1", "system:job"} {
			err := call(as(service.Console, actor))
			if status.Code(err) != codes.PermissionDenied || reason(err) != "STAFF_ONLY" {
				t.Errorf("%s as %s: %v", name, actor, err)
			}
		}
	}

	if _, err := c.ExportStr(officer, &amlv1.ExportStrRequest{StrId: strID}); reason(err) != "STR_STATE" {
		t.Fatalf("export before approval: %v", err)
	}
	if _, err := c.ApproveStr(analyst, &amlv1.ApproveStrRequest{StrId: strID}); reason(err) != "SEPARATION_OF_DUTIES" {
		t.Fatalf("self-approval: %v", err)
	}
	if _, err := c.ApproveStr(as(service.Console, "user:analyst-2"), &amlv1.ApproveStrRequest{StrId: strID}); reason(err) != "NOT_COMPLIANCE_OFFICER" {
		t.Fatalf("approval by a non-officer: %v", err)
	}
	if _, err := c.CloseAlert(analyst, &amlv1.CloseAlertRequest{AlertId: alertID, Reason: amlv1.CloseReason_CLOSE_REASON_LOW_RISK}); reason(err) != "ALERT_HAS_LIVE_STR" {
		t.Fatalf("closing an alert with a live STR: %v", err)
	}
	if _, err := c.GetStr(analyst, &amlv1.GetStrRequest{StrId: uuid.NewString()}); reason(err) != "STR_NOT_FOUND" {
		t.Fatalf("unknown STR: %v", err)
	}
	if _, err := c.DraftStr(analyst, &amlv1.DraftStrRequest{AlertId: alertID, Typology: "X", Narrative: "bad\x00"}); reason(err) != "INVALID_REQUEST" {
		t.Fatalf("control character in narrative: %v", err)
	}
	if _, err := c.ApproveStr(officer, &amlv1.ApproveStrRequest{StrId: strID}); err != nil {
		t.Fatal(err)
	}
	x1, err := c.ExportStr(officer, &amlv1.ExportStrRequest{StrId: strID})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(x1.GetXml())
	if x1.GetXmlSha256() != hex.EncodeToString(sum[:]) || x1.GetStr().GetState() != amlv1.StrState_STR_STATE_EXPORTED {
		t.Fatalf("export: %v", x1.GetStr())
	}
	x2, err := c.ExportStr(officer, &amlv1.ExportStrRequest{StrId: strID})
	if err != nil || !bytes.Equal(x1.GetXml(), x2.GetXml()) {
		t.Fatalf("repeat export differs: %v", err)
	}
	got, err := c.GetStr(analyst, &amlv1.GetStrRequest{StrId: strID})
	if err != nil || len(got.GetExports()) != 2 || got.GetStr().GetNarrative() != narrative || got.GetStr().GetApprovedBy() != "user:co-1" {
		t.Fatalf("get: %v %v", got, err)
	}

	// Without a reporting entity nothing is exported.
	bare, _ := service.New(st, service.MetadataIdentity{}, log)
	if _, err := bare.ExportStr(officer2Incoming(), &amlv1.ExportStrRequest{StrId: strID}); reason(err) != "REPORTING_NOT_CONFIGURED" {
		t.Fatalf("export with no entity: %v", err)
	}

	out := logs.String()
	if !strings.Contains(out, "DraftStr") {
		t.Fatal("expected call logs")
	}
	for _, bad := range []string{secret, "Qutayba", "moved out within the hour"} {
		if strings.Contains(out, bad) {
			t.Fatalf("logs carry the narrative (%q)", bad)
		}
	}
}

func officer2Incoming() context.Context {
	return metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(service.ServiceHeader, service.Console, service.ActorHeader, "user:co-1"))
}

const alertID = "rapid_in_out:c1:p1:in"

// seed stores two AED movements and an escalated alert over them.
func seed(t *testing.T, st *store.Store, d amltest.DB) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	ms := []store.Movement{
		{ID: "p1:in", PaymentID: "p1", CustomerID: "c1", AccountRef: "acct-1", Direction: store.In,
			Channel: store.ChannelTransfer, AmountMinor: 900_000, Currency: "AED", OccurredAt: t0, CounterpartyRef: "ext-1"},
		{ID: "p2:out", PaymentID: "p2", CustomerID: "c1", AccountRef: "acct-1", Direction: store.Out,
			Channel: store.ChannelTransfer, AmountMinor: 880_000, Currency: "AED", OccurredAt: t0.Add(40 * time.Minute), CounterpartyRef: "ext-2"},
	}
	consumer := db.Identity{Service: "aml", Actor: "system:aml-consumer"}
	if err := db.WithIdentity(ctx, d.App, consumer, func(tx pgx.Tx) error {
		_, err := st.InsertMovements(ctx, tx, store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "payments.events.v1"}, ms)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	engine := db.Identity{Service: "aml", Actor: "system:aml-engine"}
	if err := st.Engine(ctx, engine, func(et *store.EngineTx) error {
		_, err := et.UpsertAlert(ctx, store.NewAlert{ID: alertID, Rule: "rapid_in_out", CustomerID: "c1",
			CustomerIds: []string{"c1"}, WindowStart: t0, WindowEnd: t0.Add(time.Hour), EvidenceIds: []string{"p1:in", "p2:out"},
			Reason: "in 9000.00 AED, out 8800.00 AED within 40m", Version: 1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EscalateAlert(ctx, db.Identity{Service: "console", Actor: "user:analyst-1"}, alertID); err != nil {
		t.Fatal(err)
	}
}

func countStrRPCs() int {
	n := 0
	for _, m := range amlv1.AmlService_ServiceDesc.Methods {
		if strings.HasSuffix(m.MethodName, "Str") || strings.HasSuffix(m.MethodName, "Strs") {
			n++
		}
	}
	return n
}
