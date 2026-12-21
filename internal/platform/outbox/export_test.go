package outbox

import (
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Test-only access to fault injection.

// ErrCrashed is what Run returns when a crash hook fired.
var ErrCrashed = errCrashed

// Crash stages for SetCrash.
const (
	StageAfterMark    = stageAfterMark
	StageAfterProduce = stageAfterProduce
)

// SetCrash makes p stop dead at a stage when f returns true. Call before Run.
func SetCrash(p *Publisher, f func(stage string, batch int) bool) { p.hooks.crash = f }

// SetMarkBeforeAck turns p into the broken variant that marks rows before
// sending them. Call before Run.
func SetMarkBeforeAck(p *Publisher) { p.hooks.markBeforeAck = true }

// BackendPID is the database backend of p's lease session (valid while it
// leads).
func BackendPID(p *Publisher) uint32 { return p.pid.Load() }

// Record builds the Kafka record of a sample outbox row that was written
// with this trace context.
func Record(traceparent, tracestate string) (*kgo.Record, error) {
	r := row{
		id: 1, eventID: "01900000-0000-7000-8000-000000000001", topic: "mizan.t", aggType: "account", aggID: "a1",
		evType: "account.changed", seq: 1, version: 1, producer: "payments", occurredAt: time.Unix(1700000000, 0),
		payloadType: "type.googleapis.com/google.protobuf.StringValue", traceparent: traceparent, tracestate: tracestate,
	}
	return r.record()
}
