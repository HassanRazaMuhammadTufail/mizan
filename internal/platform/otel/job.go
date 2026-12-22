package otel

import "context"

// StartJob starts the root span name (a constant) of a one-shot job, so that
// every call the job makes lands in one trace, and returns the function that
// ends it with the job's error: nil is fine, and only the error's Go type is
// recorded. Disabled: ctx unchanged and an end that does nothing.
func StartJob(ctx context.Context, p *Provider, name string) (context.Context, func(error)) {
	if !p.Enabled() {
		return ctx, func(error) {}
	}
	ctx, span := p.sdk.Tracer(ScopeName).Start(ctx, name)
	return ctx, func(err error) { EndSpan(span, err) }
}
