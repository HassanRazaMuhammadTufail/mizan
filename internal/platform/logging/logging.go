// Package logging builds the structured logger every Mizan service uses.
//
// Logs leave the service, so they must not carry personal or secret data
// (ADR-007). The logger masks the values of known sensitive attributes,
// wherever they appear, including inside groups. Masking by key is a safety
// net, not the main control: services should not log such values at all.
package logging

import (
	"io"
	"log/slog"
	"strings"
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
