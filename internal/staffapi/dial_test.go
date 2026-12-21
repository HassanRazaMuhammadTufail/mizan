package staffapi

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

func TestConnectParams(t *testing.T) {
	p := connectParams()
	if p.Backoff.BaseDelay != 200*time.Millisecond || p.Backoff.MaxDelay != 2*time.Second {
		t.Fatalf("backoff = %+v, want base 200ms, max 2s", p.Backoff)
	}
}

// TestDialReconnectsAfterRestart: after the backend goes away and comes back
// on the same address, the next call succeeds within a few seconds.
func TestDialReconnectsAfterRestart(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	serve := func(l net.Listener) *grpc.Server {
		s := grpc.NewServer()
		healthpb.RegisterHealthServer(s, &healthStub{})
		go func() { _ = s.Serve(l) }()
		return s
	}
	srv := serve(ln)
	conn, err := Dial(addr, "backend", mtls.Files{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	hc := healthpb.NewHealthClient(conn)
	call := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := hc.Check(ctx, &healthpb.HealthCheckRequest{})
		return err
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	srv.Stop()
	// Let the client fail a few connection attempts, so its backoff grows.
	time.Sleep(3 * time.Second)
	ln2, err := lc.Listen(context.Background(), "tcp", addr)
	if err != nil {
		t.Skipf("port %s taken: %v", addr, err)
	}
	srv2 := serve(ln2)
	defer srv2.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err = call(); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reconnect within 5s of the backend returning: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type healthStub struct {
	healthpb.UnimplementedHealthServer
}

func (*healthStub) Check(context.Context, *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}
