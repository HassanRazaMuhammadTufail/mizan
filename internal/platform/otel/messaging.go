package otel

import (
	"context"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TraceHeaders returns the W3C trace context of the span in ctx, or two
// empty strings if ctx carries no valid span context (always so while
// tracing is disabled; no allocation then).
func TraceHeaders(ctx context.Context) (traceparent, tracestate string) {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return "", ""
	}
	c := propagation.MapCarrier{}
	propagator.Inject(ctx, c)
	return c["traceparent"], c["tracestate"]
}

// ContextWithTrace returns ctx carrying the remote span context that
// traceparent and tracestate describe. Empty or malformed values (they
// come from another process) leave ctx as it was.
func ContextWithTrace(ctx context.Context, traceparent, tracestate string) context.Context {
	if traceparent == "" {
		return ctx
	}
	c := propagation.MapCarrier{"traceparent": traceparent}
	if tracestate != "" {
		c["tracestate"] = tracestate
	}
	return propagator.Extract(ctx, c)
}

// Message describes one Kafka record for a producer or consumer span. Its
// fields are ids and codes only.
type Message struct {
	Topic         string
	EventID       string
	EventType     string
	AggregateType string
	Sequence      int64
	Partition     int32 // consumer only
	Offset        int64 // consumer only
	Group         string
}

// StartPublish starts the producer span of one outbox record, child of the
// trace context the record was written with. It returns nil if tp is nil.
// The caller sends the span's TraceHeaders with the record and ends it once
// Kafka has answered.
func StartPublish(ctx context.Context, tp trace.TracerProvider, traceparent, tracestate string, m Message) (context.Context, trace.Span) {
	if tp == nil {
		return ctx, nil
	}
	ctx = ContextWithTrace(ctx, traceparent, tracestate)
	return tp.Tracer(ScopeName).Start(ctx, "send "+m.Topic, trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "kafka"),
			attribute.String("messaging.operation.type", "send"),
			attribute.String("messaging.operation.name", "send"),
			attribute.String("messaging.destination.name", m.Topic),
			attribute.String("messaging.message.id", m.EventID),
			attribute.String(AttrEventType, m.EventType),
			attribute.String(AttrAggregateType, m.AggregateType),
			attribute.Int64(AttrSequence, m.Sequence),
		))
}

// StartProcess starts the consumer span of one inbox record. Its parent is
// the producer's span from the envelope's trace context, so the consumer's
// work (and any event it writes in turn) continues the producer's trace; the
// producer's span is also recorded as a link. Without a trace context the
// span starts a new trace. It returns nil if tp is nil.
func StartProcess(ctx context.Context, tp trace.TracerProvider, traceparent, tracestate string, m Message) (context.Context, trace.Span) {
	if tp == nil {
		return ctx, nil
	}
	ctx = ContextWithTrace(ctx, traceparent, tracestate)
	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "kafka"),
			attribute.String("messaging.operation.type", "process"),
			attribute.String("messaging.operation.name", "process"),
			attribute.String("messaging.destination.name", m.Topic),
			attribute.String("messaging.destination.partition.id", strconv.Itoa(int(m.Partition))),
			attribute.Int64("messaging.kafka.offset", m.Offset),
			attribute.String("messaging.consumer.group.name", m.Group),
		),
	}
	if m.EventID != "" {
		opts = append(opts, trace.WithAttributes(
			attribute.String("messaging.message.id", m.EventID),
			attribute.String(AttrEventType, m.EventType),
			attribute.String(AttrAggregateType, m.AggregateType),
			attribute.Int64(AttrSequence, m.Sequence),
		))
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
	}
	return tp.Tracer(ScopeName).Start(ctx, "process "+m.Topic, opts...)
}

// EndSpan ends span (nil is fine) with an error status if err is not nil.
// Only the error's Go type is recorded: messages are free text.
func EndSpan(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "")
	}
	span.End()
}
