package customersclient_test

import (
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// TestDialTraces: a connection from Dial with the tracing options makes a
// client span for each call, whose context the server continues; the spans
// carry allow-listed attributes only.
func TestDialTraces(t *testing.T) {
	tracing, exp := oteltest.New("payments")
	srv := grpc.NewServer(tracing.ServerOptions()...)
	healthpb.RegisterHealthServer(srv, health.NewServer())
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	_, conn, err := customersclient.Dial(ln.Addr().String(), nil, tracing.DialOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	oteltest.HealthCall(t, tracing.TracerProvider(), exp, conn)
}
