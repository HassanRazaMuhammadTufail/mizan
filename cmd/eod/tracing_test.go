package main

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/eod"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/statements"
)

// Tracing is off unless TRACING_ENDPOINT is set, and a bad endpoint stops the start.
func TestConfigTracing(t *testing.T) {
	c, err := loadConfig(env(baseRun()), noFile, true)
	if err != nil || c.Tracing.Endpoint != "" {
		t.Fatalf("default: %+v, %v", c.Tracing, err)
	}
	kv := baseRun()
	kv["TRACING_ENDPOINT"] = "otel:4317"
	c, err = loadConfig(env(kv), noFile, true)
	if err != nil || c.Tracing.Endpoint != "otel:4317" {
		t.Errorf("set: %+v, %v", c.Tracing, err)
	}
	kv["TRACING_ENDPOINT"] = "http://otel"
	if _, err = loadConfig(env(kv), noFile, true); err == nil || !strings.Contains(err.Error(), "TRACING_ENDPOINT") {
		t.Errorf("bad endpoint: %v", err)
	}
}

// fakeLedgerServer answers the calls eod's steps make through gRPC.
type fakeLedgerServer struct {
	ledgerv1.UnimplementedLedgerServiceServer
}

func (fakeLedgerServer) CloseBusinessDay(context.Context, *ledgerv1.CloseBusinessDayRequest) (*ledgerv1.BusinessDay, error) {
	return &ledgerv1.BusinessDay{}, nil
}

// One eod run, over fakes for the run log and the ledger's database view and
// a fake ledger gRPC server, leaves a single trace: the eod.run root span and
// a client span under it for each ledger call, whichever step made it (the
// close step through rpcCloser, the statements step through statements.Dial).
// It is not the real ledger: the real one is covered by the integration tests.
func TestRunIsOneTrace(t *testing.T) {
	tracing, exp := oteltest.New(eod.Service)
	srv := grpc.NewServer()
	ledgerv1.RegisterLedgerServiceServer(srv, fakeLedgerServer{})
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	client, conn, err := statements.Dial(ln.Addr().String(), nil, tracing.DialOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, end := startRun(context.Background(), tracing)
	d := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC) // month end: the statements step runs
	view := &fakeView{d: d}
	plan := eod.Config{Ledger: view, SkipSeal: true, Closer: closingCloser{rpcCloser{ledger: client}, view}, Product: productOff{},
		Reconciler: reconOff{}, Poll: time.Millisecond,
		Statements: &eod.StatementsJob{Generator: &statements.Generator{Ledger: client}, Dir: t.TempDir()}}
	o, err := eod.New(eod.NewMemStore(), plan.Plan, eod.Options{Owner: "t", MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	// The statements step fails (the fake has no accounts): the calls are traced all the same.
	_, _ = o.Run(ctx, d)
	end()

	var root trace.SpanID
	var rootTrace trace.TraceID
	clients := map[string]bool{}
	for _, s := range exp.GetSpans() {
		if s.Name == "eod.run" {
			root, rootTrace = s.SpanContext.SpanID(), s.SpanContext.TraceID()
		}
	}
	if !root.IsValid() {
		t.Fatalf("no eod.run span among %d", len(exp.GetSpans()))
	}
	for _, s := range exp.GetSpans() {
		if s.SpanContext.TraceID() != rootTrace {
			t.Errorf("span %q is in another trace", s.Name)
		}
		if s.SpanKind == trace.SpanKindClient {
			clients[s.Name] = true
			if s.Parent.SpanID() != root {
				t.Errorf("client span %q is not a child of eod.run", s.Name)
			}
		}
	}
	for _, m := range []string{"mizan.ledger.v1.LedgerService/CloseBusinessDay", "mizan.ledger.v1.LedgerService/GetAccount"} {
		if !clients[m] {
			t.Errorf("no client span %s; have %v", m, clients)
		}
	}
}

// Tracing off: the run has no root span and the context is the caller's.
func TestStartRunOff(t *testing.T) {
	ctx := context.Background()
	got, end := startRun(ctx, otel.Disabled())
	end()
	if got != ctx {
		t.Error("context changed with tracing off")
	}
}

// fakeView is a ledger view with an open day and one customer account. The
// day reads as closed once closingCloser has closed it.
type fakeView struct {
	d      time.Time
	closed atomic.Bool
}

func (v *fakeView) OpenBusinessDate(context.Context) (time.Time, error) { return v.d, nil }
func (v *fakeView) DayStatus(context.Context, time.Time) (eod.DayStatus, error) {
	c := v.closed.Load()
	return eod.DayStatus{Exists: true, Closed: c, Sealed: c}, nil
}
func (*fakeView) ExpiredHolds(context.Context, time.Time) (int, error) { return 0, nil }
func (*fakeView) CustomerAccounts(context.Context, time.Time) ([]string, error) {
	return []string{"11111111-1111-4111-8111-111111111111"}, nil
}

type closingCloser struct {
	rpcCloser
	v *fakeView
}

func (c closingCloser) CloseDay(ctx context.Context, d time.Time) error {
	err := c.rpcCloser.CloseDay(ctx, d)
	if err == nil {
		c.v.closed.Store(true)
	}
	return err
}
