package rail_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// call is one callback the participant got.
type call struct {
	kind, traceparent, tracestate string
	body                          []byte
}

type tracedRail struct {
	url    string
	exp    *tracetest.InMemoryExporter
	tp     *otel.Provider
	client *http.Client

	mu    sync.Mutex
	calls []call
}

// newTracedRail is the rail over mutual TLS with tracing tp (nil: off). The
// participant "payments" is both the sender and, through "otherbank", the
// receiver of callbacks, which are recorded.
func newTracedRail(t *testing.T, tp *otel.Provider, exp *tracetest.InMemoryExporter) *tracedRail {
	t.Helper()
	ca := mtlstest.NewCA(t, "mizan-test-ca")
	e := &tracedRail{tp: tp, exp: exp}
	callback := func(name string) string {
		tc, err := mtls.ServerConfig(ca.Issue(name))
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			e.mu.Lock()
			defer e.mu.Unlock()
			e.calls = append(e.calls, call{r.Header.Get("X-Rail-Message"), r.Header.Get("Traceparent"), r.Header.Get("Tracestate"), b})
		}))
		s.TLS = tc
		s.StartTLS()
		t.Cleanup(s.Close)
		return s.URL
	}
	files := ca.Issue("simulators")
	r, err := rail.New(rail.Config{Seed: 1, TLS: files, Tracing: tp, Participants: []rail.Participant{
		{BIC: bicA, Name: "payments", CallbackURL: callback("payments"), StatementReaders: []string{"recon"}},
		{BIC: bicB, Name: "otherbank", CallbackURL: callback("otherbank")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	tc, err := mtls.ServerConfig(files)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(r.Handler())
	srv.TLS = tc
	srv.StartTLS()
	t.Cleanup(srv.Close)
	e.url = srv.URL
	ctc, err := mtls.ClientConfig(ca.Issue("payments"), "simulators")
	if err != nil {
		t.Fatal(err)
	}
	e.client = &http.Client{Timeout: 5 * time.Second, Transport: tp.HTTPTransport(&http.Transport{TLSClientConfig: ctc})}
	return e
}

func (e *tracedRail) do(ctx context.Context, t *testing.T, method, path, fault string, body []byte) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, e.url+path, bytes.NewReader(body))
	if fault != "" {
		req.Header.Set(rail.FaultHeader, fault)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (e *tracedRail) waitCalls(t *testing.T, n int) []call {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.mu.Lock()
		got := append([]call(nil), e.calls...)
		e.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(end) {
			t.Fatalf("%d callbacks, want %d", len(got), n)
		}
	}
}

func transfer(t *testing.T) (iso20022.CreditTransfer, []byte) {
	t.Helper()
	e := &env{t: t}
	ct := e.transfer(12_50, mustIBAN(t, "1"), mustIBAN(t, "2"))
	b, err := iso20022.BuildCreditTransfer(ct)
	if err != nil {
		t.Fatal(err)
	}
	return ct, b
}

// A submission and the callbacks it leads to are one trace: the caller's
// client span, the rail's server span under it, and under that a client span
// for each callback (the sender's pacs.002, the receiver's pacs.008), also when
// the callback comes long after the 202. The callback carries that client
// span's traceparent in the HTTP header only: the ISO 20022 message has none
// of it. No span shows a name, an IBAN, a BIC, a UETR or the path's query.
func TestRailSubmissionAndCallbacksAreOneTrace(t *testing.T) {
	for _, fault := range []string{"", "late_acsc:150ms"} {
		t.Run("fault="+fault, func(t *testing.T) {
			tp, exp := oteltest.New("rail")
			e := newTracedRail(t, tp, exp)
			ct, body := transfer(t)
			ctx, root := tp.TracerProvider().Tracer("test").Start(t.Context(), "caller")
			if code := e.do(ctx, t, http.MethodPost, "/v1/pacs008", fault, body); code != http.StatusAccepted {
				t.Fatalf("HTTP %d", code)
			}
			root.End()
			calls := e.waitCalls(t, 2)
			if code := e.do(t.Context(), t, http.MethodGet, "/v1/camt053?account="+ct.Debtor.IBAN, "", nil); code != http.StatusOK {
				t.Fatalf("statement: HTTP %d", code)
			}

			var server tracetest.SpanStub
			var spans tracetest.SpanStubs
			callbacks := map[string]tracetest.SpanStub{}
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && (len(callbacks) < 2 || !server.SpanContext.IsValid()); time.Sleep(5 * time.Millisecond) {
				spans = exp.GetSpans()
				for _, s := range spans {
					if s.SpanKind == trace.SpanKindServer && s.Name == "POST /v1/pacs008" {
						server = s
					}
				}
				for _, s := range spans {
					if s.SpanKind == trace.SpanKindClient && server.SpanContext.IsValid() && s.Parent.SpanID() == server.SpanContext.SpanID() {
						callbacks[s.SpanContext.SpanID().String()] = s
					}
				}
			}
			if server.SpanContext.TraceID() != root.SpanContext().TraceID() || !server.Parent.IsRemote() {
				t.Fatalf("no rail server span in the caller's trace; %d spans", len(spans))
			}
			if len(callbacks) != 2 {
				t.Fatalf("%d callback spans under the submission's server span, want 2", len(callbacks))
			}
			kinds := map[string]bool{}
			for _, c := range calls {
				kinds[c.kind] = true
				parts := strings.Split(c.traceparent, "-")
				if len(parts) != 4 || parts[1] != root.SpanContext().TraceID().String() || !callbacks[parts[2]].SpanContext.IsValid() {
					t.Errorf("%s callback: traceparent %q does not carry its client span", c.kind, c.traceparent)
				}
				if bytes.Contains(c.body, []byte(root.SpanContext().TraceID().String())) || bytes.Contains(bytes.ToLower(c.body), []byte("traceparent")) {
					t.Errorf("the %s message carries trace data", c.kind)
				}
			}
			if !kinds["pacs.002"] || !kinds["pacs.008"] {
				t.Errorf("callbacks %v", kinds)
			}

			var text strings.Builder
			for _, s := range exp.GetSpans() {
				j, err := json.Marshal([]any{s.Name, s.Attributes, s.Events, s.Links, s.Status})
				if err != nil {
					t.Fatal(err)
				}
				text.Write(j)
				for _, a := range s.Attributes {
					if !otel.AllowedAttributes[a.Key] {
						t.Errorf("%s: attribute %s is not allow-listed", s.Name, a.Key)
					}
				}
			}
			for what, v := range map[string]string{"debtor IBAN": ct.Debtor.IBAN, "creditor IBAN": ct.Creditor.IBAN,
				"debtor name": ct.Debtor.Name, "creditor name": ct.Creditor.Name, "BIC": ct.Creditor.AgentBIC,
				"UETR": ct.UETR, "end-to-end id": ct.EndToEndID, "query": "account="} {
				if strings.Contains(text.String(), v) {
					t.Errorf("a span shows the %s", what)
				}
			}
		})
	}
}

// Tracing off: no trace header goes out on a callback.
func TestRailTracingOff(t *testing.T) {
	e := newTracedRail(t, nil, nil)
	_, body := transfer(t)
	if code := e.do(t.Context(), t, http.MethodPost, "/v1/pacs008", "", body); code != http.StatusAccepted {
		t.Fatalf("HTTP %d", code)
	}
	for _, c := range e.waitCalls(t, 2) {
		if c.traceparent != "" || c.tracestate != "" {
			t.Errorf("%s callback has trace headers with tracing off", c.kind)
		}
	}
}
