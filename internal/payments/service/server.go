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

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
)

// ServerOptions configures NewGRPCServer.
type ServerOptions struct {
	// Credentials secure the transport; nil serves plaintext (tests only).
	Credentials credentials.TransportCredentials
	// Policy says which service may call which RPC and Caller says who is
	// calling (CertService under mTLS). A nil Policy checks nothing, which
	// only tests use.
	Policy     Policy
	Caller     CallerFunc
	Reflection bool
	Logger     *slog.Logger
	// Extra are further server options, for tracing (otel
	// Provider.ServerOptions, with otel.PublicEndpoint: payments is behind Kong).
	Extra []grpc.ServerOption
}

// Server is the payments gRPC server with its health service.
type Server struct {
	*grpc.Server
	Health *health.Server
}

// NewGRPCServer registers svc, the health service and, if asked, reflection,
// behind logging, panic recovery and authorisation.
func NewGRPCServer(svc paymentsv1.PaymentServiceServer, o ServerOptions) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	creds := o.Credentials
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	caller := o.Caller
	if caller == nil && o.Policy != nil {
		caller = CertService
	}
	unary := []grpc.UnaryServerInterceptor{LoggingInterceptor(o.Logger, caller), RecoveryInterceptor(o.Logger)}
	var stream []grpc.StreamServerInterceptor
	if o.Policy != nil {
		unary = append(unary, AuthorizeUnary(o.Policy, caller))
		stream = append(stream, AuthorizeStream(o.Policy, caller))
	}
	gs := grpc.NewServer(append([]grpc.ServerOption{
		grpc.Creds(creds),
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(stream...),
	}, o.Extra...)...)
	paymentsv1.RegisterPaymentServiceServer(gs, svc)
	hs := health.NewServer()
	hs.SetServingStatus(paymentsv1.PaymentService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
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

// LoggingInterceptor logs each call's method, caller, status code, reason
// and duration. Request and response bodies are never logged: they carry
// account ids and the payer's reference text.
func LoggingInterceptor(log *slog.Logger, caller CallerFunc) grpc.UnaryServerInterceptor {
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
		if caller != nil {
			if svc, cerr := caller(ctx); cerr == nil {
				attrs = append(attrs, slog.String("caller", svc))
			}
		}
		if r := paymentserr.Reason(err); r != "" {
			attrs = append(attrs, slog.String("reason", r))
		}
		log.LogAttrs(ctx, level, "grpc call", attrs...)
		return resp, err
	}
}

// RecoveryInterceptor turns a panic into INTERNAL and logs its stack. The
// panic value is not logged: it could hold request data.
func RecoveryInterceptor(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if p := recover(); p != nil {
				log.ErrorContext(ctx, "panic in handler", "method", info.FullMethod, "stack", string(debug.Stack()))
				resp, err = nil, errInternal()
			}
		}()
		return handler(ctx, req)
	}
}
