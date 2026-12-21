package otel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Test personal data: a name and a (synthetic) UAE IBAN.
const (
	testName = "Fatima Testwoman"
	testIBAN = "AE070331234567890123456"
)

// probe is a gRPC service under test. It does everything a careless
// handler could do with personal data on its span, starts a child span,
// and remembers what metadata it saw.
type probe struct {
	healthpb.UnimplementedHealthServer
	tp       trace.TracerProvider
	actor    string
	tracehdr string
}

func (p *probe) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("x-mizan-actor"); len(v) > 0 {
		p.actor = v[0]
	}
	if v := md.Get("traceparent"); len(v) > 0 {
		p.tracehdr = v[0]
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("customer.name", req.GetService()), attribute.String("iban", testIBAN))
	span.AddEvent("looked up "+req.GetService(), trace.WithAttributes(attribute.String("name", req.GetService())))
	_, child := p.tp.Tracer("probe").Start(ctx, "probe.lookup",
		trace.WithAttributes(attribute.String("rpc.method", "Check"), attribute.String("free_text", req.GetService())))
	child.RecordError(fmt.Errorf("no account %s for %s", testIBAN, req.GetService()))
	child.End()
	if strings.Contains(req.GetService(), testIBAN) {
		return nil, status.Errorf(codes.NotFound, "no account %s for %s", testIBAN, testName)
	}
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

type rig struct {
	exp    *tracetest.InMemoryExporter
	client healthpb.HealthClient
	probe  *probe
	tp     trace.TracerProvider
}

// newRig serves the probe over mutual TLS with tracing on both sides.
func newRig(t *testing.T, serverOpts ...otel.GRPCOption) *rig {
	t.Helper()
	ca := mtlstest.NewCA(t, "otel-test-ca")
	srvTLS, err := mtls.ServerConfig(ca.Issue("ledger"))
	if err != nil {
		t.Fatal(err)
	}
	cliTLS, err := mtls.ClientConfig(ca.Issue("payments"), "localhost")
	if err != nil {
		t.Fatal(err)
	}
	exp := tracetest.NewInMemoryExporter()
	server := otel.NewWithExporter("ledger", exp)
	client := otel.NewWithExporter("payments", exp)
	t.Cleanup(func() { _ = server.Shutdown(context.Background()); _ = client.Shutdown(context.Background()) })

	p := &probe{tp: server.TracerProvider()}
	gs := grpc.NewServer(append([]grpc.ServerOption{grpc.Creds(credentials.NewTLS(srvTLS))}, server.ServerOptions(serverOpts...)...)...)
	healthpb.RegisterHealthServer(gs, p)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	conn, err := grpc.NewClient("localhost:"+port,
		append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(cliTLS))}, client.DialOptions()...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &rig{exp: exp, client: healthpb.NewHealthClient(conn), probe: p, tp: client.TracerProvider()}
}

func byName(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	var names []string
	for _, s := range spans {
		names = append(names, s.Name)
	}
	t.Fatalf("no span %q in %v", name, names)
	return tracetest.SpanStub{}
}

const checkMethod = "grpc.health.v1.Health/Check"

// TestGRPCSpansParentChildOverMTLS: a client span, the gRPC client span,
// the server span and a span the handler starts form one trace, each the
// child of the one before, across a real mutual-TLS connection; identity
// metadata passes through untouched.
func TestGRPCSpansParentChildOverMTLS(t *testing.T) {
	r := newRig(t)
	ctx, root := r.tp.Tracer("test").Start(context.Background(), "transfer")
	ctx = metadata.AppendToOutgoingContext(ctx, "x-mizan-service", "payments", "x-mizan-actor", "user:42")
	if _, err := r.client.Check(ctx, &healthpb.HealthCheckRequest{Service: "x"}); err != nil {
		t.Fatal(err)
	}
	root.End()

	spans := r.exp.GetSpans()
	var cli, srv tracetest.SpanStub
	for _, s := range spans {
		if s.Name == checkMethod && s.SpanKind == trace.SpanKindClient {
			cli = s
		}
		if s.Name == checkMethod && s.SpanKind == trace.SpanKindServer {
			srv = s
		}
	}
	top, child := byName(t, spans, "transfer"), byName(t, spans, "probe.lookup")
	if !cli.SpanContext.IsValid() || !srv.SpanContext.IsValid() {
		t.Fatalf("want a client and a server span, got %d spans", len(spans))
	}
	tid := top.SpanContext.TraceID()
	for _, s := range []tracetest.SpanStub{cli, srv, child} {
		if s.SpanContext.TraceID() != tid {
			t.Fatalf("%s %v is in another trace", s.Name, s.SpanKind)
		}
	}
	if cli.Parent.SpanID() != top.SpanContext.SpanID() {
		t.Error("client span is not the child of the caller's span")
	}
	if srv.Parent.SpanID() != cli.SpanContext.SpanID() || !srv.Parent.IsRemote() {
		t.Error("server span is not the remote child of the client span")
	}
	if child.Parent.SpanID() != srv.SpanContext.SpanID() {
		t.Error("handler span is not the child of the server span")
	}
	if r.probe.actor != "user:42" {
		t.Errorf("x-mizan-actor = %q", r.probe.actor)
	}
	if !strings.Contains(r.probe.tracehdr, tid.String()) {
		t.Errorf("traceparent %q does not carry the trace", r.probe.tracehdr)
	}
	for _, s := range spans {
		if res := s.Resource.Attributes(); len(res) == 0 {
			t.Errorf("%s: no service.name", s.Name)
		}
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("%s: attribute %s not in the allow-list", s.Name, a.Key)
			}
		}
	}
	if !hasAttr(srv, "rpc.method", checkMethod) || !hasAttr(srv, "rpc.status_code", "OK") {
		t.Errorf("server span attributes %v", srv.Attributes)
	}
}

func hasAttr(s tracetest.SpanStub, key, val string) bool {
	for _, a := range s.Attributes {
		if string(a.Key) == key && a.Value.String() == val {
			return true
		}
	}
	return false
}

// TestNoPersonalDataInSpans: a traced call whose request, error message,
// handler attributes and events all carry a name and an IBAN exports no
// span that contains either, anywhere: attributes, events, links, status
// or names.
func TestNoPersonalDataInSpans(t *testing.T) {
	r := newRig(t)
	ctx, root := r.tp.Tracer("test").Start(context.Background(), "lookup")
	ctx = metadata.AppendToOutgoingContext(ctx, "x-mizan-actor", testName)
	_, err := r.client.Check(ctx, &healthpb.HealthCheckRequest{Service: testName + " " + testIBAN})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v", err)
	}
	root.End()

	spans := r.exp.GetSpans()
	if len(spans) != 4 {
		t.Fatalf("%d spans", len(spans))
	}
	for _, s := range spans {
		b, err := json.Marshal(struct {
			Name       string
			Attributes []attribute.KeyValue
			Events     []sdktrace.Event
			Links      []sdktrace.Link
			Status     sdktrace.Status
		}{s.Name, s.Attributes, s.Events, s.Links, s.Status})
		if err != nil {
			t.Fatal(err)
		}
		for _, pii := range []string{testName, "Fatima", testIBAN, "0331234567890123456"} {
			if strings.Contains(string(b), pii) {
				t.Errorf("span %q leaks %q: %s", s.Name, pii, b)
			}
		}
	}
	// What was removed is accounted for, and what is useful is kept.
	srv := tracetest.SpanStub{}
	for _, s := range spans {
		if s.SpanKind == trace.SpanKindServer {
			srv = s
		}
	}
	if srv.DroppedAttributes != 2 || srv.DroppedEvents != 1 || !hasAttr(srv, "rpc.status_code", "NOT_FOUND") {
		t.Errorf("server span: attributes %v, dropped %d, events dropped %d", srv.Attributes, srv.DroppedAttributes, srv.DroppedEvents)
	}
	for _, s := range spans {
		if s.SpanKind == trace.SpanKindClient && s.Status.Code.String() != "Error" {
			t.Errorf("client span status %v, want Error with no description", s.Status)
		}
	}
	child := byName(t, spans, "probe.lookup")
	if len(child.Events) != 1 || child.Events[0].Name != "exception" {
		t.Fatalf("handler span events %v", child.Events)
	}
	for _, a := range child.Events[0].Attributes {
		if a.Key != "exception.type" {
			t.Errorf("exception event kept %s", a.Key)
		}
	}
}

// TestPublicEndpointStartsANewTrace: a server reachable from outside does
// not join the caller's trace, only links to it.
func TestPublicEndpointStartsANewTrace(t *testing.T) {
	r := newRig(t, otel.PublicEndpoint())
	ctx, root := r.tp.Tracer("test").Start(context.Background(), "outside")
	if _, err := r.client.Check(ctx, &healthpb.HealthCheckRequest{Service: "x"}); err != nil {
		t.Fatal(err)
	}
	root.End()
	for _, s := range r.exp.GetSpans() {
		if s.SpanKind != trace.SpanKindServer {
			continue
		}
		if s.SpanContext.TraceID() == root.SpanContext().TraceID() || s.Parent.IsValid() {
			t.Fatal("public server joined the caller's trace")
		}
		if len(s.Links) != 1 || s.Links[0].SpanContext.TraceID() != root.SpanContext().TraceID() {
			t.Fatalf("links %v", s.Links)
		}
		return
	}
	t.Fatal("no server span")
}

func TestTraceHeadersRoundTrip(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	p := otel.NewWithExporter("t", exp)
	ctx, span := p.TracerProvider().Tracer("t").Start(context.Background(), "s")
	defer span.End()
	tp, ts := otel.TraceHeaders(ctx)
	want := fmt.Sprintf("00-%s-%s-01", span.SpanContext().TraceID(), span.SpanContext().SpanID())
	if tp != want || ts != "" {
		t.Fatalf("traceparent %q tracestate %q, want %q", tp, ts, want)
	}
	back := trace.SpanContextFromContext(otel.ContextWithTrace(context.Background(), tp, "a=1"))
	if back.TraceID() != span.SpanContext().TraceID() || back.SpanID() != span.SpanContext().SpanID() || !back.IsRemote() || back.TraceState().String() != "a=1" {
		t.Fatalf("round trip %v", back)
	}
	for _, bad := range []string{"", "garbage", "00-00000000000000000000000000000000-0000000000000000-01", "00-" + testIBAN} {
		if trace.SpanContextFromContext(otel.ContextWithTrace(context.Background(), bad, "")).IsValid() {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestDisabledAllocatesNothing: with no endpoint, the Provider adds no gRPC
// options, hands out no TracerProvider, and the helpers the outbox and
// inbox call on every record allocate nothing.
func TestDisabledAllocatesNothing(t *testing.T) {
	p, err := otel.Setup(context.Background(), "ledger", otel.Config{}, mtls.Files{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Enabled() || p.TracerProvider() != nil || p.ServerOptions() != nil || p.DialOptions() != nil {
		t.Fatal("disabled provider is doing something")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m := otel.Message{Topic: "t", EventID: "e"}
	allocs := testing.AllocsPerRun(1000, func() {
		tp, ts := otel.TraceHeaders(ctx)
		c := otel.ContextWithTrace(ctx, tp, ts)
		c, s := otel.StartPublish(c, p.TracerProvider(), tp, ts, m)
		otel.EndSpan(s, nil)
		c, s = otel.StartProcess(c, p.TracerProvider(), tp, ts, m)
		otel.EndSpan(s, errors.New("x"))
		_ = c
	})
	// errors.New in the closure is the one allocation.
	if allocs > 1 {
		t.Fatalf("%v allocations per record with tracing off", allocs)
	}
}

func TestLoadConfig(t *testing.T) {
	load := func(env map[string]string) (otel.Config, error) {
		l := config.NewLoader(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, nil)
		return otel.LoadConfig(l)
	}
	c, err := load(nil)
	if err != nil || c.Endpoint != "" || c.SampleRatio != 1 || c.InsecureForTests {
		t.Fatalf("defaults %+v %v", c, err)
	}
	c, err = load(map[string]string{"TRACING_ENDPOINT": "collector:4317", "TRACING_SAMPLE_RATIO": "0.25", "TRACING_INSECURE_FOR_TESTS": "true"})
	if err != nil || c.Endpoint != "collector:4317" || c.SampleRatio != 0.25 || !c.InsecureForTests {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"TRACING_SAMPLE_RATIO": "2"}, {"TRACING_SAMPLE_RATIO": "x"},
		{"TRACING_INSECURE_FOR_TESTS": "yes"}, {"TRACING_ENDPOINT": "http://collector"},
		{"TRACING_ENDPOINT": "collector"}, {"TRACING_ENDPOINT": "http://collector:4317"},
	} {
		if _, err := load(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	// Enabled with TLS needs the service's certificate files.
	if _, err := otel.Setup(context.Background(), "x", otel.Config{Endpoint: "collector:4317", SampleRatio: 1}, mtls.Files{}); err == nil {
		t.Error("TLS exporter built without certificates")
	}
	// Insecure: builds, and shuts down promptly with nothing to send.
	p, err := otel.Setup(context.Background(), "x", otel.Config{Endpoint: "127.0.0.1:1", SampleRatio: 1, InsecureForTests: true}, mtls.Files{})
	if err != nil || !p.Enabled() {
		t.Fatalf("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
