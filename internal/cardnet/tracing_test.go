package cardnet_test

import (
	"encoding/json"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
)

// The chargeback notice (HTTPS) is the one hop of the card network that
// carries a trace: a client span, and its traceparent in the header only. The
// framed ISO 8583 exchange has no place for one and makes no span.
func TestChargebackNoticeIsTraced(t *testing.T) {
	for _, on := range []bool{true, false} {
		tp, exp := otel.Disabled(), noSpans
		if on {
			p, e := oteltest.New("cardnet")
			tp, exp = p, func() (out []trace.SpanContext) {
				for _, s := range e.GetSpans() {
					j, _ := json.Marshal([]any{s.Name, s.Attributes})
					if s.Name != "POST" || s.SpanKind != trace.SpanKindClient || strings.Contains(string(j), testPAN) || strings.Contains(string(j), "chargebacks") {
						t.Errorf("span %s", j)
					}
					out = append(out, s.SpanContext)
				}
				return out
			}
		}
		e := newEnv(t, opts{tracing: tp})
		e.card("tok-trace")
		a := e.auth("tok-trace", 10_000, "")
		e.amount(a.ID, "captures", 10_000, 201)
		e.op(a.ID, "chargebacks", `{"amount_minor":100,"reason":"fraud"}`, 201)
		spans := exp()
		e.issuer.mu.Lock()
		got, raw := e.issuer.traceparent, e.issuer.noticeRaw
		e.issuer.mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("%d notices", len(got))
		}
		if !on {
			if got[0] != "" {
				t.Error("a trace header was sent with tracing off")
			}
			continue
		}
		if len(spans) != 1 || !strings.Contains(got[0], spans[0].TraceID().String()+"-"+spans[0].SpanID().String()) {
			t.Fatalf("%d spans, traceparent %q", len(spans), got[0])
		}
		if strings.Contains(raw[0], spans[0].TraceID().String()) {
			t.Error("the notice's body carries trace data")
		}
	}
}

func noSpans() []trace.SpanContext { return nil }
