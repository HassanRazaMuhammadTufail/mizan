package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
)

// Capture keeps every line a logger writes, so a test can check that a
// service never logged a given value: the redaction guarantee each service
// that holds personal data proves for itself (docs/design/customers.md, "PII
// protection"). It is safe for concurrent writers.
type Capture struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// NewCapture returns a logger built exactly as New builds it (JSON, the
// service tag, sensitive keys masked) at debug level, writing to a Capture.
func NewCapture(service string) (*slog.Logger, *Capture) {
	c := &Capture{}
	return New(c, service, slog.LevelDebug), c
}

// Write implements io.Writer.
func (c *Capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

// String returns everything written so far.
func (c *Capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// Leaks returns the values that appear anywhere in the captured output,
// compared case-insensitively, in the order given. Empty values are
// ignored. A nil result means none leaked.
func (c *Capture) Leaks(values ...string) []string {
	out := strings.ToLower(c.String())
	var found []string
	for _, v := range values {
		if v != "" && strings.Contains(out, strings.ToLower(v)) {
			found = append(found, v)
		}
	}
	return found
}
