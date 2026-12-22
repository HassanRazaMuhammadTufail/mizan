package triage

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// startAlert starts the root span of one alert's triage, a trace of its own.
// It names the rule, not the alert: an alert id contains the customer's id (the
// log line "triage: draft stored" has the alert id and the trace id). The
// returned end records what became of the alert. Off: ctx and a no-op.
func (w *Worker) startAlert(ctx context.Context, a store.Alert) (context.Context, func(store.TriageOutcome, error)) {
	if w.o.TracerProvider == nil {
		return ctx, func(store.TriageOutcome, error) {}
	}
	ctx, span := w.o.TracerProvider.Tracer(otel.ScopeName).Start(ctx, "triage alert", trace.WithNewRoot(),
		trace.WithAttributes(attribute.String(otel.AttrAlertRule, a.Rule)))
	return ctx, func(out store.TriageOutcome, err error) {
		outcome, code := string(out), ""
		var stop errStop
		switch {
		case errors.As(err, &stop):
			outcome, code = "deferred", stop.why
		case errors.Is(err, ErrTransient):
			outcome, code = "deferred", "transient"
		case err != nil:
			outcome = "failed"
		case out == "":
			outcome = "superseded" // another worker stored this version's draft first
		}
		span.SetAttributes(attribute.String(otel.AttrTriageOutcome, outcome))
		if code != "" {
			span.SetAttributes(attribute.String(otel.AttrTriageCode, code))
		}
		otel.EndSpan(span, err)
	}
}

// complete makes one model call under a client span: the provider, the model
// asked for, how it ended and the token counts. Never the prompt, the answer,
// the provider's error text or the model name it answers with (text from
// outside). The provider is outside the bank, so no trace header is sent: the
// adapters use plain HTTP clients and nothing here injects the context.
func (w *Worker) complete(ctx context.Context, r Request) (Response, error) {
	if w.o.TracerProvider == nil {
		return w.o.Model.Complete(ctx, r)
	}
	provider, model, ok := strings.Cut(w.o.Model.Name(), "/")
	if !ok {
		model = provider
	}
	ctx, span := w.o.TracerProvider.Tracer(otel.ScopeName).Start(ctx, "chat", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("gen_ai.operation.name", "chat"),
			attribute.String("gen_ai.provider.name", provider),
			attribute.String("gen_ai.request.model", model),
		))
	defer span.End()
	resp, err := w.o.Model.Complete(ctx, r)
	if err != nil {
		kind := "provider"
		switch {
		case errors.Is(err, ErrRejected):
			kind = "rejected"
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			kind = "timeout"
		case errors.Is(err, ErrTransient):
			kind = "transient"
		}
		span.SetStatus(codes.Error, "")
		span.SetAttributes(attribute.String("error.type", kind))
		return resp, err
	}
	span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", resp.PromptTokens),
		attribute.Int("gen_ai.usage.output_tokens", resp.CompletionTokens))
	return resp, nil
}
