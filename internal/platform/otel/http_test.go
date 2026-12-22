package otel_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// HTTPTransport: a client span under the caller's span, traceparent sent, only
// allow-listed attributes, and no path, query, header or body in the span.
func TestHTTPTransportTraces(t *testing.T) {
	tp, exp := oteltest.New("payments")
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Traceparent")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	ctx, root := tp.TracerProvider().Tracer("test").Start(t.Context(), "caller")
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/pacs008?ref=IBAN-AE070331234567890123456",
		strings.NewReader("<Nm>Omar Payeename</Nm>"))
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := (&http.Client{Transport: tp.HTTPTransport(nil)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	root.End()
	if req.Header.Get("Traceparent") != "" {
		t.Error("the caller's request was modified")
	}
	var cli *trace.SpanContext
	for _, s := range exp.GetSpans() {
		if s.SpanKind != trace.SpanKindClient {
			continue
		}
		sc := s.SpanContext
		cli = &sc
		if s.Name != "POST" || s.Parent.SpanID() != root.SpanContext().SpanID() {
			t.Errorf("span %q parent %v", s.Name, s.Parent)
		}
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("attribute %s is not allow-listed", a.Key)
			}
			if v := a.Value.String(); strings.Contains(v, "AE0703") || strings.Contains(v, "Payeename") || strings.Contains(v, "pacs008") {
				t.Errorf("attribute %s=%s", a.Key, v)
			}
		}
	}
	if cli == nil || !strings.Contains(got, cli.TraceID().String()) || !strings.Contains(got, cli.SpanID().String()) {
		t.Errorf("traceparent %q does not carry the client span", got)
	}
}

func TestHTTPTransportDisabledIsBase(t *testing.T) {
	base := http.DefaultTransport
	if otel.Disabled().HTTPTransport(base) != base || otel.Disabled().HTTPTransport(nil) != base {
		t.Fatal("a disabled provider must return the base transport")
	}
}

// HTTPHandler: a server span that is the remote child of the caller's client
// span, named by a listed route, with allow-listed attributes only; a path that
// is not listed, the query and an invented method leave nothing in the span.
func TestHTTPHandlerTraces(t *testing.T) {
	tp, exp := oteltest.New("rail")
	var inner trace.SpanContext
	h := tp.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner = trace.SpanContextFromContext(r.Context())
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusBadGateway)
		}
	}), "POST /v1/pacs008")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli := &http.Client{Transport: tp.HTTPTransport(nil)}
	do := func(method, path string) tracetest.SpanStub {
		t.Helper()
		exp.Reset()
		req, _ := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		var server, client tracetest.SpanStub
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !server.SpanContext.IsValid(); time.Sleep(5 * time.Millisecond) {
			for _, s := range exp.GetSpans() {
				switch s.SpanKind {
				case trace.SpanKindServer:
					server = s
				case trace.SpanKindClient:
					client = s
				}
			}
		}
		if !server.SpanContext.IsValid() || server.SpanContext.TraceID() != client.SpanContext.TraceID() ||
			server.Parent.SpanID() != client.SpanContext.SpanID() || !server.Parent.IsRemote() ||
			inner.SpanID() != server.SpanContext.SpanID() {
			t.Fatalf("%s %s: the server span is not the remote child of the client span, or not in the handler's ctx", method, path)
		}
		text := server.Name
		for _, a := range server.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("attribute %s is not allow-listed", a.Key)
			}
			text += " " + string(a.Key) + "=" + a.Value.String()
		}
		for _, bad := range []string{"AE0703", "secret", "PAYEENAME"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s %s: span shows %q: %s", method, path, bad, text)
			}
		}
		return server
	}
	attr := func(s tracetest.SpanStub, key string) string {
		for _, a := range s.Attributes {
			if string(a.Key) == key {
				return a.Value.String()
			}
		}
		return ""
	}
	s := do(http.MethodPost, "/v1/pacs008?ref=AE070331234567890123456")
	if s.Name != "POST /v1/pacs008" || attr(s, "http.route") != "/v1/pacs008" || attr(s, "http.response.status_code") != "200" ||
		attr(s, "http.request.method") != "POST" || s.Status.Code == codes.Error {
		t.Errorf("listed route: %q %v %v", s.Name, s.Attributes, s.Status)
	}
	s = do(http.MethodGet, "/secret/AE070331234567890123456")
	if s.Name != "GET" || attr(s, "http.route") != "" || attr(s, "http.response.status_code") != "502" || s.Status.Code != codes.Error {
		t.Errorf("unlisted path: %q %v %v", s.Name, s.Attributes, s.Status)
	}
	if s = do("PAYEENAME", "/v1/pacs008"); s.Name != "HTTP" || attr(s, "http.request.method") != "_OTHER" {
		t.Errorf("invented method: %q %v", s.Name, s.Attributes)
	}
}

func TestHTTPHandlerDisabledIsHandler(t *testing.T) {
	mux := http.NewServeMux()
	var none *otel.Provider
	if otel.Disabled().HTTPHandler(mux) != http.Handler(mux) || none.HTTPHandler(mux) != http.Handler(mux) {
		t.Fatal("a disabled provider must return the handler itself")
	}
}
