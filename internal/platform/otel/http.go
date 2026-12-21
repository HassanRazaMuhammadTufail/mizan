package otel

import (
	"net/http"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// HTTPTransport wraps base so that each outgoing request has a client span
// (child of the span in the request's context) and carries the W3C
// traceparent and tracestate headers. The span name is the method only (never
// the URL, which can carry ids) and its attributes are http.request.method,
// server.address, server.port, http.response.status_code and error.type: all
// in AllowedAttributes. Request and response bodies, headers other than the
// trace context, and the path and query are never recorded. Disabled: base
// itself (nil means http.DefaultTransport).
func (p *Provider) HTTPTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if !p.Enabled() {
		return base
	}
	return &httpTransport{base: base, tracer: p.sdk.Tracer("mizan/otel/http")}
}

type httpTransport struct {
	base   http.RoundTripper
	tracer trace.Tracer
}

func (t *httpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	attrs := []attribute.KeyValue{attribute.String("http.request.method", req.Method)}
	if h := req.URL.Hostname(); h != "" {
		attrs = append(attrs, attribute.String("server.address", h))
	}
	if port, err := strconv.Atoi(req.URL.Port()); err == nil {
		attrs = append(attrs, attribute.Int("server.port", port))
	}
	ctx, span := t.tracer.Start(req.Context(), req.Method,
		trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	defer span.End()
	req = req.Clone(ctx) // RoundTrippers must not modify the caller's request
	propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		span.SetStatus(codes.Error, "")
		span.SetAttributes(attribute.String("error.type", "transport"))
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	if resp.StatusCode >= 500 {
		span.SetStatus(codes.Error, "")
	}
	return resp, nil
}
