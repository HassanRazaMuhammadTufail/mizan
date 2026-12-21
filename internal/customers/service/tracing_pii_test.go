package service

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// testIBAN is never sent by a customers RPC; the check still looks for it.
const testIBAN = "AE070331234567890123456"

// TestNoPersonalDataInCustomersSpans: traced CreateCustomer (success, replay,
// duplicate refusal) and GetCustomer calls through the real service export no
// span that holds the test customer's name, Emirates ID, phone, email or
// IBAN, in any attribute, event, link, status or name (ADR-007).
func TestNoPersonalDataInCustomersSpans(t *testing.T) {
	u := newUnit(t)
	tracing, exp := oteltest.New("customers")
	srv := NewGRPCServer(u.svc, ServerOptions{Logger: slog.New(slog.DiscardHandler), Extra: tracing.ServerOptions()})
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

	ctx, root := tracing.TracerProvider().Tracer("test").Start(t.Context(), "caller")
	ctx = metadata.AppendToOutgoingContext(ctx, ServiceHeader, "prove", ActorHeader, "system:prove")
	cl := customersv1.NewCustomerServiceClient(conn)
	created, err := cl.CreateCustomer(ctx, validRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.CreateCustomer(ctx, validRequest("k1")); err != nil { // replay
		t.Fatal(err)
	}
	if _, err := cl.CreateCustomer(ctx, validRequest("k2")); err == nil { // duplicate Emirates ID: an error
		t.Fatal("duplicate accepted")
	}
	if _, err := cl.GetCustomer(ctx, &customersv1.GetCustomerRequest{CustomerId: created.GetCustomer().GetId()}); err != nil {
		t.Fatal(err)
	}
	root.End()

	// The server spans end just after the replies are sent.
	var servers int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if servers = 0; true {
			for _, s := range exp.GetSpans() {
				if s.SpanKind == 2 { // trace.SpanKindServer
					servers++
				}
			}
		}
		if servers >= 4 {
			break
		}
	}
	if servers < 4 {
		t.Fatalf("want 4 server spans, got %d", servers)
	}
	dump := fmt.Sprintf("%+v", exp.GetSpans())
	for _, v := range []string{testName, "Mariam", "Hashimi", testMobile, "501234567", testEmail, "mariam.alhashimi",
		testEID, testEIDRaw, testIBAN, "1990-04-17"} {
		if strings.Contains(dump, v) {
			t.Errorf("an exported span contains %q", v)
		}
	}
}
