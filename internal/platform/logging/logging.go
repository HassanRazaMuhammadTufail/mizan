// Package logging builds the structured logger every Mizan service uses.
//
// Logs leave the service, so they must not carry personal or secret data
// (ADR-007). The logger masks the values of known sensitive attributes,
// wherever they appear, including inside groups. Masking by key is a safety
// net, not the main control: services should not log such values at all.
package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// Masked replaces the value of a sensitive attribute.
const Masked = "[masked]"

// sensitive lists attribute keys whose values are never written. Keys are
// compared case-insensitively, after removing '_' and '-'.
var sensitive = map[string]bool{
	"password":      true,
	"secret":        true,
	"token":         true,
	"accesstoken":   true,
	"refreshtoken":  true,
	"authorization": true,
	"apikey":        true,
	"emiratesid":    true,
	"idnumber":      true,
	"passport":      true,
	"pan":           true,
	"cardnumber":    true,
	"cvv":           true,
	"iban":          true,
	"dateofbirth":   true,
	"phone":         true,
	"mobile":        true,
	"msisdn":        true,
	"email":         true,
	"fullname":      true,
}

// IsSensitive reports whether an attribute with this key is masked.
func IsSensitive(key string) bool {
	k := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
	return sensitive[k]
}

// New returns a JSON logger that writes to w, tags every record with the
// service name, and masks sensitive attributes.
func New(w io.Writer, service string, level slog.Leveler) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if IsSensitive(a.Key) && a.Value.Kind() != slog.KindGroup {
				return slog.String(a.Key, Masked)
			}
			return a
		},
	})
	return slog.New(h).With(slog.String("service", service))
}

// WithTrace returns a logger that adds trace_id and span_id to every record
// logged with a context (InfoContext, LogAttrs ...) that carries a valid
// span, so a log line can be found from its trace and back. Records
// without one are written exactly as by l, with no extra allocation. The
// ids are attributes of the record, so they land inside any group opened
// with WithGroup.
func WithTrace(l *slog.Logger) *slog.Logger {
	return slog.New(traceHandler{l.Handler()})
}

type traceHandler struct{ next slog.Handler }

func (h traceHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.next.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{h.next.WithAttrs(attrs)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{h.next.WithGroup(name)}
}
