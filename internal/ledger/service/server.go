package service

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
)

// ServerOptions configures NewGRPCServer.
type ServerOptions struct {
	// Credentials secure the transport. Nil serves plaintext; task P1.10
	// passes mutual-TLS credentials here.
	Credentials credentials.TransportCredentials
	// Reflection exposes the gRPC reflection service. Off unless asked for.
	Reflection bool
	Logger     *slog.Logger
}

// Server is the ledger's gRPC server with its health service.
type Server struct {
	*grpc.Server
	Health *health.Server
}

// NewGRPCServer registers svc, the standard health service and, if asked,
// reflection, behind the logging and panic-recovery interceptors.
func NewGRPCServer(svc ledgerv1.LedgerServiceServer, o ServerOptions) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	creds := o.Credentials
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	gs := grpc.NewServer(
		grpc.Creds(creds),
		// Logging sits outside recovery so it records the INTERNAL a panic
		// becomes.
		grpc.ChainUnaryInterceptor(LoggingInterceptor(o.Logger), RecoveryInterceptor(o.Logger)),
	)
	ledgerv1.RegisterLedgerServiceServer(gs, svc)
	hs := health.NewServer()
	hs.SetServingStatus(ledgerv1.LedgerService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(gs, hs)
	if o.Reflection {
		reflection.Register(gs)
	}
	return &Server{Server: gs, Health: hs}
}

// Stop marks the server not serving, lets calls in flight finish, and
// forces the rest closed when ctx ends.
func (s *Server) Stop(ctx context.Context) {
	s.Health.Shutdown()
	done := make(chan struct{})
	go func() {
		s.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		s.Server.Stop()
		<-done
	}
}

// LoggingInterceptor logs each call's method, status code, reason and
// duration. Request and response bodies are never logged: they carry
// account ids, amounts and references.
func LoggingInterceptor(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		code := status.Code(err)
		level := slog.LevelInfo
		switch code {
		case codes.Internal, codes.Unknown, codes.DataLoss:
			level = slog.LevelError
		}
		attrs := []slog.Attr{
			slog.String("method", info.FullMethod),
			slog.String("code", code.String()),
			slog.Duration("duration", time.Since(start)),
		}
		if r := ledgererr.Reason(err); r != "" {
			attrs = append(attrs, slog.String("reason", r))
		}
		log.LogAttrs(ctx, level, "grpc call", attrs...)
		return resp, err
	}
}

// RecoveryInterceptor turns a panic in a handler into INTERNAL and logs it
// with its stack, so one bad request cannot take the ledger down.
func RecoveryInterceptor(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if p := recover(); p != nil {
				log.ErrorContext(ctx, "panic in handler",
					"method", info.FullMethod, "panic", slog.AnyValue(p).String(), "stack", string(debug.Stack()))
				resp, err = nil, errInternal()
			}
		}()
		return handler(ctx, req)
	}
}
