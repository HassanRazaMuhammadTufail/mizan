package otel

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Attribute keys the outbox and inbox spans use, besides the messaging
// semantic-convention ones.
const (
	AttrEventType     = "mizan.event_type"
	AttrAggregateType = "mizan.aggregate_type"
	AttrSequence      = "mizan.event_sequence"
	AttrOutcome       = "mizan.inbox.outcome"
	AttrAttempts      = "mizan.inbox.attempts"
	// The AML triage worker: the rule code, what became of the alert
	// (drafted, refused, deferred, superseded, failed) and the refusal or
	// deferral code. Never the alert's id, which contains the customer's.
	AttrAlertRule     = "mizan.alert_rule"
	AttrTriageOutcome = "mizan.triage.outcome"
	AttrTriageCode    = "mizan.triage.code"
)

// AllowedAttributes are the only attribute keys a span may carry when it
// leaves the process. Each names a code, an id or a network endpoint, never
// text a person typed. Add a key here only after checking that every value
// it can take is of that kind.
var AllowedAttributes = map[attribute.Key]bool{
	// gRPC (otelgrpc, semantic conventions v1.45).
	"rpc.system":           true,
	"rpc.system.name":      true,
	"rpc.service":          true,
	"rpc.method":           true,
	"rpc.status_code":      true,
	"rpc.grpc.status_code": true,
	"error.type":           true,
	"server.address":       true,
	"server.port":          true,
	"network.peer.address": true,
	"network.peer.port":    true,
	"network.transport":    true,
	"network.type":         true,
	// HTTP (HTTPTransport, HTTPHandler): method, status and endpoint, never the
	// URL. http.route is one of the constants the service names, not the path.
	"http.request.method":       true,
	"http.response.status_code": true,
	"http.route":                true,
	// Kafka (outbox publisher, inbox consumer).
	"messaging.system":                   true,
	"messaging.operation.type":           true,
	"messaging.operation.name":           true,
	"messaging.destination.name":         true,
	"messaging.destination.partition.id": true,
	"messaging.consumer.group.name":      true,
	"messaging.kafka.offset":             true,
	"messaging.message.id":               true,
	AttrEventType:                        true,
	AttrAggregateType:                    true,
	AttrSequence:                         true,
	AttrOutcome:                          true,
	AttrAttempts:                         true,
	// AML triage: rule and outcome codes; the model call's provider and
	// configured model name and its token counts, never the prompt or answer.
	AttrAlertRule:                true,
	AttrTriageOutcome:            true,
	AttrTriageCode:               true,
	"gen_ai.operation.name":      true,
	"gen_ai.provider.name":       true,
	"gen_ai.request.model":       true,
	"gen_ai.usage.input_tokens":  true,
	"gen_ai.usage.output_tokens": true,
	// Errors: the Go type, not the message.
	"exception.type": true,
}

// AllowedEvents are the only span event names kept. Event names are free
// text to the API, so an unknown one is dropped with its attributes.
var AllowedEvents = map[string]bool{
	"exception": true, // span.RecordError; exception.message is dropped
	"retry":     true, // inbox: an attempt failed and will be retried
}

// Scrub wraps exp so that every span it exports has been through the
// allow-lists: see the package comment.
func Scrub(exp sdktrace.SpanExporter) sdktrace.SpanExporter { return scrubber{exp} }

type scrubber struct{ next sdktrace.SpanExporter }

func (s scrubber) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, sp := range spans {
		stub := tracetest.SpanStubFromReadOnlySpan(sp)
		scrubStub(&stub)
		out[i] = stub.Snapshot()
	}
	return s.next.ExportSpans(ctx, out)
}

func (s scrubber) Shutdown(ctx context.Context) error { return s.next.Shutdown(ctx) }

func scrubStub(s *tracetest.SpanStub) {
	var dropped int
	s.Attributes, dropped = allowed(s.Attributes)
	s.DroppedAttributes += dropped
	events := s.Events[:0:0]
	for _, e := range s.Events {
		if !AllowedEvents[e.Name] {
			s.DroppedEvents++
			continue
		}
		e.Attributes, dropped = allowed(e.Attributes)
		e.DroppedAttributeCount += dropped
		events = append(events, e)
	}
	s.Events = events
	for i := range s.Links {
		s.Links[i].Attributes, dropped = allowed(s.Links[i].Attributes)
		s.Links[i].DroppedAttributeCount += dropped
	}
	// Status descriptions are error messages: free text.
	if s.Status.Code == codes.Error {
		s.Status.Description = ""
	}
}

func allowed(attrs []attribute.KeyValue) ([]attribute.KeyValue, int) {
	var out []attribute.KeyValue
	for _, a := range attrs {
		if AllowedAttributes[a.Key] {
			out = append(out, a)
		}
	}
	return out, len(attrs) - len(out)
}
