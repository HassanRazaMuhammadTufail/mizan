// Package outbox is the transactional outbox shared by every service that
// publishes events (ADR-003).
//
// A service migration includes the SQL rendered by SQL, between the markers
// that CheckBlock looks for. Write then records an event in the caller's
// transaction, so the event commits or rolls back with the change it
// describes: there is no window in which one happened without the other. A
// Publisher, one active per schema at a time, sends the committed events to
// Kafka and marks them published.
//
// # Delivery
//
// At least once. A row is marked published only after Kafka has acknowledged
// it (acks from all in-sync replicas, idempotent producer), so a publisher
// that dies at any point leaves unacknowledged rows unmarked and the next
// publisher sends them again. Duplicates are therefore possible and missing
// events are not. Consumers deduplicate on the envelope's event_id.
//
// # Ordering
//
// Per aggregate, not global. outbox_write takes the aggregate's counter row
// lock before inserting and holds it to commit, so an aggregate's events get
// gap-free sequences 1, 2, 3 ... in commit order, and every snapshot holds a
// prefix of them. One publisher sends them in that order, keyed by
// aggregate_id, so they reach one partition in order, and Kafka's idempotent
// producer keeps that order across its own retries.
//
// Where it can break, so consumers apply sequence n+1 after n, skip anything
// at or below n and wait for redelivery on a gap:
//
//   - A batch that fails part-way (some records acknowledged, a later one of
//     the same aggregate not, or an earlier one not and a later one yes) is
//     marked only up to each aggregate's first failure and sent again from
//     there. A consumer can then see 1 2 4 3 4: an event above n+1 before the
//     missing one arrives.
//   - When the lease changes hands, records the old publisher had in flight
//     can still land after the new publisher has re-sent them: duplicates,
//     each publisher's own records in order.
//   - Adding partitions to a topic moves keys between partitions; an
//     aggregate's events before and after the change can then be read in
//     either order. Do not add partitions to an outbox topic in place.
//
// Payloads carry ids only, never personal data (ADR-007).
package outbox

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

//go:embed outbox.sql.tmpl
var sqlTemplate string

var tmpl = template.Must(template.New("outbox").Parse(sqlTemplate))

var schemaRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// ValidateSchema checks a schema name: a lower-case identifier, not "public"
// or a pg_ name. Unlike the audit log, the ledger may use it. Validated
// names are safe to splice into SQL unquoted.
func ValidateSchema(schema string) error {
	if !schemaRE.MatchString(schema) {
		return fmt.Errorf("outbox: invalid schema name %q", schema)
	}
	if schema == "public" || strings.HasPrefix(schema, "pg_") {
		return fmt.Errorf("outbox: schema name %q is reserved", schema)
	}
	return nil
}

// LeaseKey is the session advisory lock key that the active publisher of
// schema holds.
//
// It is the first six bytes of SHA-256("mizan.outbox." + schema) under a
// fixed 0x4D4F prefix: deterministic, always positive, distinct from the
// audit keys (prefix 0x4D5A, audit.LockKey) and far above the ledger's
// 7243001-7243003. Two schemas whose keys collided (about 2^-48 per pair)
// would share one publisher lease: both outboxes would still be published,
// one after the other, never in parallel.
func LeaseKey(schema string) int64 {
	sum := sha256.Sum256([]byte("mizan.outbox." + schema))
	return int64(0x4D4F)<<48 | int64(binary.BigEndian.Uint32(sum[:4]))<<16 | int64(binary.BigEndian.Uint16(sum[4:6]))
}

// SQL renders the migration fragment that creates the outbox in schema. It
// contains goose statement markers, so it can be pasted into a goose SQL
// migration as is. The schema must exist and the roles mizan_<schema>_app,
// mizan_<schema>_publisher and mizan_<schema>_auditor must exist.
func SQL(schema string) (string, error) {
	if err := ValidateSchema(schema); err != nil {
		return "", err
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, struct {
		Schema   string
		LeaseKey int64
	}{schema, LeaseKey(schema)}); err != nil {
		return "", err
	}
	return b.String(), nil
}

// BlockMarkers returns the comment lines that enclose the rendered fragment
// in a service migration.
func BlockMarkers(schema string) (begin, end string) {
	return fmt.Sprintf("-- BEGIN outbox.SQL(%q)\n", schema), fmt.Sprintf("-- END outbox.SQL(%q)\n", schema)
}

// CheckBlock is the keep-in-step check for a service migration: migration
// must contain exactly one block between BlockMarkers(schema), made of
// comment lines followed by SQL(schema) verbatim. A service test reads its
// migration file and fails on the error, so the pasted fragment cannot drift
// from this package. A merged migration is never edited: if the fragment
// changes, the service adds a migration that brings its outbox in line and
// points the check at the combined result.
func CheckBlock(migration, schema string) error {
	want, err := SQL(schema)
	if err != nil {
		return err
	}
	begin, end := BlockMarkers(schema)
	start := strings.Index(migration, begin)
	stop := strings.Index(migration, end)
	if start < 0 || stop < start || strings.Count(migration, begin) != 1 || strings.Count(migration, end) != 1 {
		return fmt.Errorf("outbox: want exactly one %q ... %q block", strings.TrimSpace(begin), strings.TrimSpace(end))
	}
	block := migration[start+len(begin) : stop]
	if !strings.HasSuffix(block, want) {
		return fmt.Errorf("outbox: the block differs from outbox.SQL(%q); render it again", schema)
	}
	head := strings.TrimSuffix(block[:len(block)-len(want)], "\n")
	if head == "" {
		return nil
	}
	for _, line := range strings.Split(head, "\n") {
		if !strings.HasPrefix(line, "--") {
			return fmt.Errorf("outbox: non-comment line before the rendered fragment: %q", line)
		}
	}
	return nil
}

// Event is one event to write.
type Event struct {
	// ID is the event id; zero means a new UUIDv7.
	ID uuid.UUID
	// Topic is the Kafka topic.
	Topic string
	// AggregateType and AggregateID name the stream the event belongs to,
	// for example "payment" and the payment's id. AggregateID is the Kafka
	// key.
	AggregateType string
	AggregateID   string
	// Type is "<aggregate>.<verb>", for example "payment.settled".
	Type string
	// SchemaVersion is the payload schema version; zero means 1.
	SchemaVersion uint32
	// Payload is the event body: ids only, never personal data.
	Payload proto.Message
	// TraceParent and TraceState are the W3C trace context, if any. When
	// both are empty, Write takes them from the span in its ctx, if there is
	// one (there is none while tracing is off).
	TraceParent, TraceState string
}

// Written is what Write assigned.
type Written struct {
	EventID  uuid.UUID
	Sequence int64
}

// Write records ev in tx, the caller's transaction, which must carry an
// identity (db.WithIdentity): the producer is taken from it. The event
// commits or rolls back with tx. It calls the schema-qualified
// <schema>.outbox_write, never an unqualified name.
//
// Writing events for several aggregates in one transaction locks their
// counters in the order written; write them in a consistent order (for
// example sorted by id) to avoid deadlocks with other writers.
func Write(ctx context.Context, tx pgx.Tx, schema string, ev Event) (Written, error) {
	if err := ValidateSchema(schema); err != nil {
		return Written{}, err
	}
	if ev.Payload == nil {
		return Written{}, errors.New("outbox: event has no payload")
	}
	if ev.Topic == "" || ev.AggregateType == "" || ev.AggregateID == "" || ev.Type == "" {
		return Written{}, errors.New("outbox: topic, aggregate type, aggregate id and event type are required")
	}
	id := ev.ID
	if id == uuid.Nil {
		var err error
		if id, err = uuid.NewV7(); err != nil {
			return Written{}, fmt.Errorf("outbox: event id: %w", err)
		}
	}
	version := ev.SchemaVersion
	if version == 0 {
		version = 1
	}
	if version > 1<<31-1 {
		return Written{}, errors.New("outbox: schema version too large")
	}
	traceparent, tracestate := ev.TraceParent, ev.TraceState
	if traceparent == "" && tracestate == "" {
		traceparent, tracestate = otel.TraceHeaders(ctx)
	}
	body, err := anypb.New(ev.Payload)
	if err != nil {
		return Written{}, fmt.Errorf("outbox: encode payload: %w", err)
	}
	var seq int64
	err = tx.QueryRow(ctx, "SELECT "+schema+".outbox_write($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		id, ev.Topic, ev.AggregateType, ev.AggregateID, ev.Type, int32(version), // #nosec G115 -- bounded above
		body.GetTypeUrl(), body.GetValue(), traceparent, tracestate).Scan(&seq)
	if err != nil {
		return Written{}, fmt.Errorf("outbox: write %s: %w", ev.Type, err)
	}
	return Written{EventID: id, Sequence: seq}, nil
}
