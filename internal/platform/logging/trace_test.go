package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func TestWithTraceAddsIDsWhenASpanIsActive(t *testing.T) {
	var buf bytes.Buffer
	log := WithTrace(New(&buf, "ledger", slog.LevelInfo)).With("component", "x")

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36},
		SpanID:     trace.SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
		TraceFlags: trace.FlagsSampled,
	})
	log.InfoContext(trace.ContextWithSpanContext(context.Background(), sc), "traced", "iban", "AE070331234567890123456")
	log.InfoContext(context.Background(), "untraced")
	log.Info("no context")

	dec := json.NewDecoder(&buf)
	var recs []map[string]any
	for dec.More() {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, m)
	}
	if len(recs) != 3 {
		t.Fatalf("%d records", len(recs))
	}
	if recs[0]["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || recs[0]["span_id"] != "00f067aa0ba902b7" {
		t.Errorf("traced record %v", recs[0])
	}
	if recs[0]["iban"] != Masked || recs[0]["service"] != "ledger" || recs[0]["component"] != "x" {
		t.Errorf("masking or attributes lost: %v", recs[0])
	}
	for _, r := range recs[1:] {
		if _, ok := r["trace_id"]; ok {
			t.Errorf("untraced record has a trace id: %v", r)
		}
	}
}

// TestWithTraceCostsNothingWithoutASpan: no span, no extra allocation.
func TestWithTraceCostsNothingWithoutASpan(t *testing.T) {
	plain := New(io.Discard, "ledger", slog.LevelInfo)
	traced := WithTrace(plain)
	ctx := context.Background()
	base := testing.AllocsPerRun(500, func() { plain.InfoContext(ctx, "m", "k", 1) })
	with := testing.AllocsPerRun(500, func() { traced.InfoContext(ctx, "m", "k", 1) })
	if with > base {
		t.Fatalf("WithTrace adds %v allocations per record without a span", with-base)
	}
}
