package outbox_test

import (
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestEnvelopeTraceIsOptional: a row written without a trace context gives
// the same envelope as before tracing existed (no field 10, no trace
// headers), so consumers that predate it read it unchanged; a row with one
// carries it in field 10 and in the traceparent/tracestate headers.
func TestEnvelopeTraceIsOptional(t *testing.T) {
	plain, err := outbox.Record("", "")
	if err != nil {
		t.Fatal(err)
	}
	for b := plain.Value; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatal("bad envelope")
		}
		if num == 10 {
			t.Fatal("untraced envelope has a trace field")
		}
		b = b[n:]
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			t.Fatal("bad envelope")
		}
		b = b[m:]
	}
	for _, h := range plain.Headers {
		if h.Key == "traceparent" || h.Key == "tracestate" {
			t.Fatalf("untraced record has header %s", h.Key)
		}
	}

	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	traced, err := outbox.Record(tp, "a=1")
	if err != nil {
		t.Fatal(err)
	}
	var env eventsv1.Envelope
	if err := proto.Unmarshal(traced.Value, &env); err != nil {
		t.Fatal(err)
	}
	if env.GetTrace().GetTraceparent() != tp || env.GetTrace().GetTracestate() != "a=1" {
		t.Fatalf("trace %v", env.GetTrace())
	}
	got := map[string]string{}
	for _, h := range traced.Headers {
		got[h.Key] = string(h.Value)
	}
	if got["traceparent"] != tp || got["tracestate"] != "a=1" {
		t.Fatalf("headers %v", got)
	}
	// Apart from the trace, the two envelopes are the same.
	env.Trace = nil
	var old eventsv1.Envelope
	if err := proto.Unmarshal(plain.Value, &old); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&env, &old) {
		t.Fatal("trace context changed other envelope fields")
	}
}
