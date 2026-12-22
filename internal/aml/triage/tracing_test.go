package triage

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

func attrs(s tracetest.SpanStub) map[string]string {
	m := map[string]string{}
	for _, a := range s.Attributes {
		m[string(a.Key)] = a.Value.String()
	}
	return m
}

// split returns the alert root spans and, by parent, the model call spans.
func split(t *testing.T, exp *tracetest.InMemoryExporter) (alerts []tracetest.SpanStub, calls map[trace.SpanID][]tracetest.SpanStub) {
	t.Helper()
	calls = map[trace.SpanID][]tracetest.SpanStub{}
	for _, s := range exp.GetSpans() {
		switch s.Name {
		case "triage alert":
			if s.Parent.IsValid() {
				t.Error("an alert span is not a root")
			}
			alerts = append(alerts, s)
		case "chat":
			if s.SpanKind != trace.SpanKindClient {
				t.Errorf("model call span kind %s", s.SpanKind)
			}
			calls[s.Parent.SpanID()] = append(calls[s.Parent.SpanID()], s)
		default:
			t.Errorf("unexpected span %q", s.Name)
		}
		for _, a := range s.Attributes {
			if !otel.AllowedAttributes[a.Key] {
				t.Errorf("%s: attribute %s is not allow-listed", s.Name, a.Key)
			}
		}
	}
	return alerts, calls
}

// Each triaged alert is a trace of its own: a root span and, under it, a span
// for the model call with the provider, the model, the outcome and the token
// counts. The provider gets no trace header, and no span holds the prompt, the
// answer, the key, or the alert's or the customer's id.
func TestOneTracePerAlertAndNoneSentToTheProvider(t *testing.T) {
	tracing, exp := oteltest.New("aml-triage")
	var hits, leaked atomic.Int32
	const answerMark = "answer-text-marker"
	d := deepseek(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		for k := range r.Header {
			if l := strings.ToLower(k); strings.HasPrefix(l, "trace") || l == "baggage" || strings.HasPrefix(l, "b3") {
				leaked.Add(1)
			}
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(strings.ToLower(string(b)), "traceparent") {
			leaked.Add(1)
		}
		var req chatRequest
		_ = json.Unmarshal(b, &req)
		ans, err := DefaultFakeAnswer(Request{System: req.Messages[0].Content, User: req.Messages[1].Content})
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, _ := json.Marshal(map[string]any{"model": answerMark, "choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": ans.Content}}},
			"usage": map[string]any{"prompt_tokens": 900, "completion_tokens": 80}})
		_, _ = w.Write(out)
	})
	m := newMem()
	a1, a2 := structuring(m, "cust-00017", 12), structuring(m, "cust-00018", 5)
	runOnce(t, worker(t, m, d, func(o *Options) { o.TracerProvider = tracing.TracerProvider() }))
	if m.draft(t, a1).Outcome != store.TriageDrafted || m.draft(t, a2).Outcome != store.TriageDrafted || hits.Load() != 2 {
		t.Fatalf("drafts not stored; %d calls", hits.Load())
	}
	if leaked.Load() != 0 {
		t.Error("trace context was sent to the model provider")
	}

	alerts, calls := split(t, exp)
	if len(alerts) != 2 || alerts[0].SpanContext.TraceID() == alerts[1].SpanContext.TraceID() {
		t.Fatalf("%d alert spans, want 2 in 2 traces", len(alerts))
	}
	for _, s := range alerts {
		at := attrs(s)
		if at[otel.AttrAlertRule] != "structuring" || at[otel.AttrTriageOutcome] != "drafted" {
			t.Errorf("alert span %v", at)
		}
		c := calls[s.SpanContext.SpanID()]
		if len(c) != 1 || c[0].SpanContext.TraceID() != s.SpanContext.TraceID() {
			t.Fatalf("%d model spans under an alert, want 1", len(c))
		}
		at = attrs(c[0])
		if at["gen_ai.provider.name"] != "deepseek" || at["gen_ai.request.model"] != DeepSeekModel || at["gen_ai.operation.name"] != "chat" ||
			at["gen_ai.usage.input_tokens"] != "900" || at["gen_ai.usage.output_tokens"] != "80" || c[0].Status.Code == codes.Error ||
			!c[0].EndTime.After(c[0].StartTime) {
			t.Errorf("model span %v %v", at, c[0].Status)
		}
	}
	var all strings.Builder
	for _, s := range exp.GetSpans() {
		j, _ := json.Marshal([]any{s.Name, s.Attributes, s.Events, s.Links, s.Status})
		all.Write(j)
	}
	for _, bad := range []string{"cust-00017", "cust-00018", testKey, answerMark, "rationale", "risk_level", "950000", "extref"} {
		if strings.Contains(all.String(), bad) {
			t.Errorf("a span holds %q", bad)
		}
	}
}

// A retried call has a span per attempt; a failed one says what kind of
// failure it was, never the provider's text.
func TestModelCallFailuresAreTraced(t *testing.T) {
	for _, c := range []struct {
		name       string
		err        error
		kind       string
		outcome    string
		code       string
		calls      int
		alertError bool
	}{
		{"transient", Transient(errors.New("free text 1234")), "transient", "deferred", "transient", 3, true},
		{"rejected", errors.Join(ErrRejected, errors.New("free text 1234")), "rejected", "refused", RefuseModelError, 1, false},
		{"provider", errors.New("free text 1234"), "provider", "deferred", "provider", 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			tracing, exp := oteltest.New("aml-triage")
			m := newMem()
			structuring(m, "cust-1", 4)
			runOnce(t, worker(t, m, &Fake{Respond: func(Request) (Response, error) { return Response{}, c.err }},
				func(o *Options) { o.TracerProvider = tracing.TracerProvider() }))
			alerts, calls := split(t, exp)
			if len(alerts) != 1 {
				t.Fatalf("%d alert spans", len(alerts))
			}
			at := attrs(alerts[0])
			if at[otel.AttrTriageOutcome] != c.outcome || at[otel.AttrTriageCode] != c.code || (alerts[0].Status.Code == codes.Error) != c.alertError {
				t.Errorf("alert span %v %v", at, alerts[0].Status)
			}
			got := calls[alerts[0].SpanContext.SpanID()]
			if len(got) != c.calls {
				t.Fatalf("%d model spans, want %d", len(got), c.calls)
			}
			for _, s := range got {
				if a := attrs(s); s.Status.Code != codes.Error || a["error.type"] != c.kind || a["gen_ai.provider.name"] != "fake" {
					t.Errorf("model span %v %v", a, s.Status)
				}
				if j, _ := json.Marshal([]any{s.Attributes, s.Events, s.Status}); strings.Contains(string(j), "1234") {
					t.Error("the error text is in the span")
				}
			}
		})
	}
}
