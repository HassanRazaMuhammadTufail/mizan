// Package otel sets up OpenTelemetry tracing for a Mizan service: a tracer
// provider configured from the environment, gRPC instrumentation for the
// server and client, and the helpers the outbox and inbox use to carry one
// trace from an API call through Kafka to its consumers.
//
// # Off by default
//
// With no TRACING_ENDPOINT, Setup returns a disabled Provider: no exporter,
// no gRPC stats handler (ServerOptions and DialOptions return nothing), and
// a nil TracerProvider, which the outbox and inbox read as "do not trace".
// Nothing is allocated per call in that mode.
//
// # No personal data in spans (ADR-007)
//
// Every span passes through an allow-list before it leaves the process:
// attributes, event attributes and link attributes whose keys are not in
// AllowedAttributes are dropped (and counted as dropped), events whose names
// are not in AllowedEvents are dropped, and the status description is
// cleared, keeping only the code, because error messages are free text. The
// gRPC instrumentation never records request or response bodies or
// metadata. Only the W3C trace context travels (traceparent, tracestate);
// baggage is not propagated, since it is free-form text.
//
// Span names are not filtered: code must build them from constants and
// method names only, never from request data.
package otel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	noopmetric "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// ScopeName is the instrumentation scope of the spans this package and the
// outbox and inbox start.
const ScopeName = "github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"

// Config describes the trace exporter.
type Config struct {
	// Endpoint is the OTLP/gRPC collector, "host:port" (TRACING_ENDPOINT).
	// Empty disables tracing.
	Endpoint string
	// SampleRatio is the share of new traces recorded, 0 to 1
	// (TRACING_SAMPLE_RATIO, default 1). A trace that arrives with a parent
	// keeps the parent's decision.
	SampleRatio float64
	// ServerName is the collector's certificate name (TRACING_SERVER_NAME);
	// empty means the host part of Endpoint.
	ServerName string
	// InsecureForTests sends spans in plaintext
	// (TRACING_INSECURE_FOR_TESTS=true). Otherwise the exporter uses mutual
	// TLS with the service's own certificate (ADR-007).
	InsecureForTests bool
}

// LoadConfig reads the TRACING_* variables through l. Problems with the
// ratio and the flag are returned here, since the Loader cannot hold them.
func LoadConfig(l *config.Loader) (Config, error) {
	c := Config{
		Endpoint:   strings.TrimSpace(l.Optional("TRACING_ENDPOINT", "")),
		ServerName: l.Optional("TRACING_SERVER_NAME", ""),
	}
	var problems []string
	ratio := l.Optional("TRACING_SAMPLE_RATIO", "1")
	r, err := strconv.ParseFloat(ratio, 64)
	if err != nil || r < 0 || r > 1 {
		problems = append(problems, "TRACING_SAMPLE_RATIO (want a number from 0 to 1)")
	}
	c.SampleRatio = r
	switch v := l.Optional("TRACING_INSECURE_FOR_TESTS", "false"); v {
	case "true":
		c.InsecureForTests = true
	case "false":
	default:
		problems = append(problems, "TRACING_INSECURE_FOR_TESTS (want true or false)")
	}
	if c.Endpoint != "" {
		if host, port, err := net.SplitHostPort(c.Endpoint); err != nil || host == "" || strings.Contains(host, "/") || !isPort(port) {
			problems = append(problems, "TRACING_ENDPOINT (want host:port)")
		}
	}
	if len(problems) > 0 {
		return Config{}, errors.New("otel: invalid: " + strings.Join(problems, "; "))
	}
	return c, nil
}

func isPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536
}

// Provider is a service's tracing: enabled with an exporter, or disabled.
type Provider struct {
	sdk *sdktrace.TracerProvider // nil when disabled
}

// Disabled returns a Provider that traces nothing.
func Disabled() *Provider { return &Provider{} }

// Setup builds the Provider for service from cfg. A disabled cfg (no
// endpoint) gives Disabled(). Otherwise spans are batched and exported over
// OTLP/gRPC, with mutual TLS from tlsFiles unless cfg.InsecureForTests.
// Nothing connects until the first export; an unreachable collector costs
// dropped spans, never failed requests.
func Setup(ctx context.Context, service string, cfg Config, tlsFiles mtls.Files) (*Provider, error) {
	if cfg.Endpoint == "" {
		return Disabled(), nil
	}
	if cfg.SampleRatio < 0 || cfg.SampleRatio > 1 {
		return nil, errors.New("otel: sample ratio must be 0 to 1")
	}
	opts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(cfg.Endpoint), otlptracegrpc.WithTimeout(5 * time.Second)}
	if cfg.InsecureForTests {
		opts = append(opts, otlptracegrpc.WithInsecure())
	} else {
		name := cfg.ServerName
		if name == "" {
			host, _, err := net.SplitHostPort(cfg.Endpoint)
			if err != nil {
				return nil, fmt.Errorf("otel: endpoint %q: %w", cfg.Endpoint, err)
			}
			name = host
		}
		tc, err := mtls.ClientConfig(tlsFiles, name)
		if err != nil {
			return nil, fmt.Errorf("otel: exporter TLS: %w", err)
		}
		opts = append(opts, otlptracegrpc.WithTLSCredentials(credentials.NewTLS(tc)))
	}
	exp, err := otlptracegrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("otel: exporter: %w", err)
	}
	return newProvider(service, cfg.SampleRatio, sdktrace.WithBatcher(Scrub(exp))), nil
}

// NewWithExporter returns an enabled Provider that records every new trace
// and hands each span to exp synchronously as it ends, through the same
// allow-list as Setup. For tests (with tracetest.InMemoryExporter) and
// tools.
func NewWithExporter(service string, exp sdktrace.SpanExporter) *Provider {
	return newProvider(service, 1, sdktrace.WithSyncer(Scrub(exp)))
}

func newProvider(service string, ratio float64, export sdktrace.TracerProviderOption) *Provider {
	return &Provider{sdk: sdktrace.NewTracerProvider(
		export,
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", service))),
	)}
}

// Enabled reports whether spans are recorded and exported.
func (p *Provider) Enabled() bool { return p != nil && p.sdk != nil }

// TracerProvider returns the provider to start spans with, or nil when
// tracing is disabled. outbox.Config and inbox.Config take it as is.
func (p *Provider) TracerProvider() trace.TracerProvider {
	if !p.Enabled() {
		return nil
	}
	return p.sdk
}

// Shutdown flushes buffered spans and stops the exporter, within ctx. Give
// it to lifecycle.Options.OnShutdown, after the servers stop.
func (p *Provider) Shutdown(ctx context.Context) error {
	if !p.Enabled() {
		return nil
	}
	return p.sdk.Shutdown(ctx)
}

// propagator is the only one used anywhere: W3C trace context, no baggage.
var propagator propagation.TextMapPropagator = propagation.TraceContext{}

// GRPCOption changes the gRPC instrumentation.
type GRPCOption func(*[]otelgrpc.Option)

// PublicEndpoint makes a server start a new trace for every call and only
// link to the caller's trace context, for servers that callers outside the
// mesh can reach (through Kong): a client cannot then choose trace ids or
// force sampling.
func PublicEndpoint() GRPCOption {
	return func(o *[]otelgrpc.Option) { *o = append(*o, otelgrpc.WithPublicEndpoint()) }
}

func (p *Provider) grpcOpts(extra []GRPCOption) []otelgrpc.Option {
	o := []otelgrpc.Option{
		otelgrpc.WithTracerProvider(p.sdk),
		otelgrpc.WithPropagators(propagator),
		otelgrpc.WithMeterProvider(noopmetric.NewMeterProvider()),
	}
	for _, f := range extra {
		f(&o)
	}
	return o
}

// ServerOptions instruments a gRPC server: one server span per call, child
// of the caller's span when the call carries a traceparent. Append them to
// the grpc.NewServer options. Disabled: nil.
func (p *Provider) ServerOptions(opts ...GRPCOption) []grpc.ServerOption {
	if !p.Enabled() {
		return nil
	}
	return []grpc.ServerOption{grpc.StatsHandler(otelgrpc.NewServerHandler(p.grpcOpts(opts)...))}
}

// DialOptions instruments a gRPC client: one client span per call, and the
// traceparent and tracestate metadata keys on the outgoing call. Other
// metadata (x-mizan-service, x-mizan-actor ...) is neither read nor
// changed. Disabled: nil.
func (p *Provider) DialOptions(opts ...GRPCOption) []grpc.DialOption {
	if !p.Enabled() {
		return nil
	}
	return []grpc.DialOption{grpc.WithStatsHandler(otelgrpc.NewClientHandler(p.grpcOpts(opts)...))}
}
