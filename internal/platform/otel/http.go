package otel

import (
	"net/http"
	"strconv"
	"strings"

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

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the base
// transport.
func (t *httpTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// HTTPHandler is the server side of HTTPTransport, for a plain HTTP service
// whose callers are inside the mesh (mutual TLS): one server span per request,
// child of the caller's span when the request carries a traceparent, with the
// span in the handler's request context. It joins the caller's trace; do not
// use it on a server that callers outside the mesh can reach.
//
// routes are the endpoints as constants, "METHOD /path". A request that is
// exactly one of them names its span after it and has http.route; any other
// span is named by the method alone. The path itself, the query (which can
// carry an IBAN), headers and bodies are never recorded, and a method that is
// not a standard one is recorded as _OTHER. Disabled: h itself.
func (p *Provider) HTTPHandler(h http.Handler, routes ...string) http.Handler {
	if !p.Enabled() {
		return h
	}
	return &httpHandler{next: h, tracer: p.sdk.Tracer(ScopeName), routes: routes}
}

type httpHandler struct {
	next   http.Handler
	tracer trace.Tracer
	routes []string
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, method, route := h.describe(req)
	attrs := []attribute.KeyValue{attribute.String("http.request.method", method)}
	if route != "" {
		attrs = append(attrs, attribute.String("http.route", route))
	}
	ctx := propagator.Extract(req.Context(), propagation.HeaderCarrier(req.Header))
	ctx, span := h.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
	sw := &statusWriter{ResponseWriter: w}
	returned := false
	defer func() {
		switch {
		case !returned: // the handler panicked; net/http deals with it
			span.SetStatus(codes.Error, "")
			span.SetAttributes(attribute.String("error.type", "panic"))
		case sw.code == 0 && ctx.Err() != nil: // the caller gave up: no answer was sent
			span.SetStatus(codes.Error, "")
			span.SetAttributes(attribute.String("error.type", "canceled"))
		default:
			code := sw.code
			if code == 0 {
				code = http.StatusOK // what net/http sends when a handler writes nothing
			}
			span.SetAttributes(attribute.Int("http.response.status_code", code))
			if code >= 500 {
				span.SetStatus(codes.Error, "")
			}
		}
		span.End()
	}()
	h.next.ServeHTTP(sw, req.WithContext(ctx))
	returned = true
}

// describe gives the span name, method and route of req, each a constant.
func (h *httpHandler) describe(req *http.Request) (name, method, route string) {
	for _, r := range h.routes {
		if m, path, ok := strings.Cut(r, " "); ok && m == req.Method && path == req.URL.Path {
			return r, m, path
		}
	}
	for _, m := range httpMethods {
		if m == req.Method {
			return m, m, ""
		}
	}
	return "HTTP", "_OTHER", ""
}

var httpMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace}

// statusWriter remembers the status sent.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap is for http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
