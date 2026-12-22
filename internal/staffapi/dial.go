package staffapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Dial opens a lazy connection to a backend at addr. With files it is
// mutual TLS: the staff API presents its own certificate (the name the
// backend's policy sees) and accepts the backend only under serverName. A
// zero Files dials plaintext, which cmd/staffapi allows only under
// GRPC_INSECURE_FOR_TESTS. opts are added to the connection's (tracing).
func Dial(addr, serverName string, files mtls.Files, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	var creds credentials.TransportCredentials
	if files == (mtls.Files{}) {
		creds = insecure.NewCredentials()
	} else {
		tcfg, err := mtls.ClientConfig(files, serverName)
		if err != nil {
			return nil, err
		}
		creds = credentials.NewTLS(tcfg)
	}
	if addr == "" {
		return nil, errors.New("staffapi: backend address is empty")
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{
		grpc.WithTransportCredentials(creds), grpc.WithConnectParams(connectParams())}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("staffapi: dial %s: %w", serverName, err)
	}
	return conn, nil
}

// connectParams makes the connection recover quickly after a backend
// restarts: gRPC's default backoff grows to two minutes, which would leave the
// console failing long after the backend is back. Retries start at 200ms and
// never wait longer than 2s.
func connectParams() grpc.ConnectParams {
	return grpc.ConnectParams{
		Backoff: backoff.Config{
			BaseDelay:  200 * time.Millisecond,
			Multiplier: 1.6,
			Jitter:     0.2,
			MaxDelay:   2 * time.Second,
		},
		MinConnectTimeout: 5 * time.Second,
	}
}

// ServiceHeader names the calling service in plaintext test mode only.
const ServiceHeader = "x-mizan-service"

// MetadataCaller takes the calling service from x-mizan-service. Anyone can
// write any header: GRPC_INSECURE_FOR_TESTS only. The person's token is
// still verified.
func MetadataCaller(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	v := md.Get(ServiceHeader)
	if len(v) != 1 || v[0] == "" {
		return "", status.Error(codes.Unauthenticated, "unauthenticated")
	}
	return v[0], nil
}
