package customersclient_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	customerssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
)

const issuer = "mizan-customer-idp-demo"

// identityEcho is a customers server that only establishes the caller the
// way the real service does (customers' CertIdentity) and echoes it.
type identityEcho struct {
	customersv1.UnimplementedCustomerServiceServer
	ident  customerssvc.CertIdentity
	id     uuid.UUID
	gotTok chan bool
}

func (e *identityEcho) ResolveCustomerActor(ctx context.Context, _ *customersv1.ResolveCustomerActorRequest) (*customersv1.ResolveCustomerActorResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	e.gotTok <- len(md.Get("authorization")) > 0
	if _, err := e.ident.Identity(ctx); err != nil {
		return nil, err
	}
	return &customersv1.ResolveCustomerActorResponse{CustomerId: e.id.String()}, nil
}

// Payments forwards the token of the customer request it serves to
// customers with the customer actor, over mutual TLS as "payments", and
// customers accepts it; without that token the call is refused. A system
// actor (recovery, the rail) sends no token, even if one is in the context.
func TestCustomerTokenForwarded(t *testing.T) {
	ca := mtlstest.NewCA(t, "test CA")
	idp := usertokentest.NewIssuer(t)
	echo := &identityEcho{ident: customerssvc.CertIdentity{CustomerTokens: idp.Verifier(issuer)}, id: uuid.New(), gotTok: make(chan bool, 1)}
	scfg, err := mtls.ServerConfig(ca.Issue("customers"))
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(scfg)))
	customersv1.RegisterCustomerServiceServer(srv, echo)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	ccfg, err := mtls.ClientConfig(ca.Issue("payments"), "localhost")
	if err != nil {
		t.Fatal(err)
	}
	c, conn, err := customersclient.Dial(ln.Addr().String(), credentials.NewTLS(ccfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// The payments handler's context: what Kong sent to payments.
	tokA := "Bearer " + idp.Token(t, "login-a", issuer, time.Now(), 5*time.Minute)
	request := func(kv ...string) context.Context {
		return metadata.NewIncomingContext(t.Context(), metadata.Pairs(kv...))
	}

	id, err := c.ResolveActor(request("x-mizan-actor", "customer:login-a", "authorization", tokA), "customer:login-a")
	if err != nil || id != echo.id || !<-echo.gotTok {
		t.Fatalf("forwarded token: id %v, err %v", id, err)
	}
	// A detached context (as payments uses to finish a step) keeps it.
	detached, cancel := context.WithTimeout(context.WithoutCancel(request("authorization", tokA)), time.Minute)
	defer cancel()
	if _, err := c.ResolveActor(detached, "customer:login-a"); err != nil {
		t.Fatalf("detached: %v", err)
	}
	<-echo.gotTok

	_, err = c.ResolveActor(request(), "customer:login-a")
	if status.Code(err) != codes.Unauthenticated || <-echo.gotTok {
		t.Fatalf("no token in the request: err %v, want UNAUTHENTICATED", err)
	}
	// The request's token does not name the actor sent: refused.
	_, err = c.ResolveActor(request("authorization", tokA), "customer:login-b")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("another customer's actor: err %v, want UNAUTHENTICATED", err)
	}
	<-echo.gotTok
	// A system actor carries no token, even when the context has one.
	if _, err := c.ResolveActor(request("authorization", tokA), "system:payments-recovery"); err != nil || <-echo.gotTok {
		t.Fatalf("system actor: err %v, or the token was sent", err)
	}
}
