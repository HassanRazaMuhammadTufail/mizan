package service_test

import (
	"log/slog"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// TestServerOptionsExtraTraces: with tracing options in ServerOptions.Extra a
// call to the payments server makes a server span, the remote child of the
// caller's client span, with allow-listed attributes only. (cmd/payments
// adds otel.PublicEndpoint, which otel.TestPublicEndpointStartsANewTrace
// covers: behind Kong the server starts its own trace.)
func TestServerOptionsExtraTraces(t *testing.T) {
	tracing, exp := oteltest.New("payments")
	srv := service.NewGRPCServer(paymentsv1.UnimplementedPaymentServiceServer{},
		service.ServerOptions{Logger: slog.New(slog.DiscardHandler), Extra: tracing.ServerOptions()})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Server.Stop)

	conn, err := grpc.NewClient(ln.Addr().String(),
		append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, tracing.DialOptions()...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	oteltest.HealthCall(t, tracing.TracerProvider(), exp, conn)
}
