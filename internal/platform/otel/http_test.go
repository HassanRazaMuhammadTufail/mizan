package otel_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
