// Package oteltest is what service tests use to check their tracing wiring
// (docs/design/tracing.md): a tracing Provider that keeps spans in memory, and
// a one-call check that a gRPC call made through a service's own server and
// Dial helper left the spans it should, with allow-listed attributes only.
package oteltest

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// New returns an enabled Provider for service whose spans, scrubbed by the
// production allow-list, are kept in the returned exporter.
func New(service string) (*otel.Provider, *tracetest.InMemoryExporter) {
	exp := tracetest.NewInMemoryExporter()
	return otel.NewWithExporter(service, exp), exp
}

// HealthCall calls the standard health service through conn, under a root
// span of tp, and checks that the call left a client span and a server span
// in the root's trace, the server span the remote child of the client span,
// with attributes from otel.AllowedAttributes only. The service under test
// serves health on the server whose options included tracing; conn was
// dialled with the service's Dial helper and tracing options.
func HealthCall(t *testing.T, tp trace.TracerProvider, exp *tracetest.InMemoryExporter, conn grpc.ClientConnInterface) {
	t.Helper()
	ctx, root := tp.Tracer("test").Start(context.Background(), "caller")
	if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	root.End()
	const method = "grpc.health.v1.Health/Check"
	var cli, srv tracetest.SpanStub
	deadline := time.Now().Add(5 * time.Second)
	for { // the server span ends just after the reply is sent
		cli, srv = tracetest.SpanStub{}, tracetest.SpanStub{}
		for _, s := range exp.GetSpans() {
			switch {
			case s.Name == method && s.SpanKind == trace.SpanKindClient:
				cli = s
			case s.Name == method && s.SpanKind == trace.SpanKindServer:
				srv = s
			}
		}
		if srv.SpanContext.IsValid() || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cli.SpanContext.IsValid() || !srv.SpanContext.IsValid() {
		t.Fatalf("want a client and a server span for %s, got %d spans", method, len(exp.GetSpans()))
	}
	if srv.SpanContext.TraceID() != cli.SpanContext.TraceID() ||
		srv.Parent.SpanID() != cli.SpanContext.SpanID() || !srv.Parent.IsRemote() {
		t.Errorf("server span is not the remote child of the client span in one trace")
	}
	for _, s := range exp.GetSpans() {
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("%s: attribute %s is not in the allow-list", s.Name, a.Key)
			}
		}
	}
	var gotMethod bool
	for _, a := range srv.Attributes {
		if a.Key == "rpc.method" && a.Value.AsString() == method {
			gotMethod = true
		}
	}
	if !gotMethod {
		t.Errorf("server span attributes %v: no rpc.method", srv.Attributes)
	}
}
