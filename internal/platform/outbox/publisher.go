package outbox

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// ContentType is the content-type header of every published record.
const ContentType = "application/x-protobuf; messageType=mizan.events.v1.Envelope"

// Defaults and limits of Config.
const (
	DefaultBatchSize       = 100
	MaxBatchSize           = 1000
	DefaultPollInterval    = 100 * time.Millisecond // ADR-003
	DefaultLeaseRetry      = time.Second
	DefaultDeliveryTimeout = 30 * time.Second
)

// Config describes a publisher.
type Config struct {
	// Schema is the service schema whose outbox is published.
	Schema string
	// DSN is the database connection, as a member of mizan_<schema>_publisher.
	// The publisher holds one dedicated session (its lease) for as long as
	// it leads, and polls and marks on that same session.
	DSN string
	// AllowInsecureForTests permits a DSN without sslmode=verify-full
	// (ADR-007); only tests against a throwaway container may set it.
	AllowInsecureForTests bool
	// Kafka configures the client: seed brokers, TLS, SASL. The publisher
	// then sets acks from all in-sync replicas, the key partitioner and the
	// delivery timeout itself; idempotent writes must stay enabled.
	Kafka []kgo.Opt
	// BatchSize bounds the rows read and sent per round; 0 means
	// DefaultBatchSize, at most MaxBatchSize.
	BatchSize int
	// PollInterval is the wait after a round that found nothing.
	PollInterval time.Duration
	// LeaseRetry is how often a standby tries to take the lease, and the
	// back-off after an error.
	LeaseRetry time.Duration
	// DeliveryTimeout bounds how long one batch may wait for Kafka.
	DeliveryTimeout time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// TracerProvider, if set, gives each record written with a trace
	// context a producer span, child of that context, whose own context is
	// what the record carries. Nil (the default, and otel.Provider's
	// TracerProvider while tracing is off) sends the stored context as is.
	TracerProvider trace.TracerProvider
}

// Stats is a snapshot of one publisher's counters.
type Stats struct {
	Leading    bool
	Published  int64   // rows marked published by this publisher
	Errors     int64   // failed rounds, lost leases and failed records
	LagRows    int64   // unpublished rows at the last poll
	LagSeconds float64 // age of the oldest unpublished row at the last poll
}

// Publisher sends one schema's outbox to Kafka. Run it in every replica of
// the service: one holds the lease and publishes, the others wait.
type Publisher struct {
	cfg    Config
	key    int64
	connCf *pgx.ConnConfig
	log    *slog.Logger
	vars   *schemaVars

	leading   atomic.Bool
	pid       atomic.Uint32
	published atomic.Int64
	errs      atomic.Int64
	lagRows   atomic.Int64
	lagMicros atomic.Int64

	batches int
	hooks   testHooks
}

// testHooks inject faults in tests (export_test.go). Zero in production.
type testHooks struct {
	// markBeforeAck makes the publisher mark rows before sending them: the
	// wrong order, kept as a negative control for the delivery check.
	markBeforeAck bool
	// crash, if it returns true at a stage, makes the publisher stop dead
	// there, as if the process were killed: no marks, no flush, its database
	// session torn down.
	crash func(stage string, batch int) bool
}

// Crash stages.
const (
	stageAfterMark    = "after-mark"    // markBeforeAck only: marked, nothing sent
	stageAfterProduce = "after-produce" // sent and acknowledged, not marked
)

var errCrashed = errors.New("outbox: publisher crashed (test hook)")

// New checks cfg and returns a publisher; nothing connects until Run.
func New(cfg Config) (*Publisher, error) {
	if err := ValidateSchema(cfg.Schema); err != nil {
		return nil, err
	}
	cc, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		// Do not wrap: the DSN holds a password.
		return nil, errors.New("outbox: invalid database DSN")
	}
	if !cfg.AllowInsecureForTests && !verifiesServer(cc) {
		return nil, errors.New("outbox: DSN must use sslmode=verify-full (ADR-007)")
	}
	cc.RuntimeParams["application_name"] = "mizan-outbox-publisher"
	switch {
	case cfg.BatchSize == 0:
		cfg.BatchSize = DefaultBatchSize
	case cfg.BatchSize < 0 || cfg.BatchSize > MaxBatchSize:
		return nil, fmt.Errorf("outbox: batch size must be 1..%d", MaxBatchSize)
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.LeaseRetry <= 0 {
		cfg.LeaseRetry = DefaultLeaseRetry
	}
	if cfg.DeliveryTimeout <= 0 {
		cfg.DeliveryTimeout = DefaultDeliveryTimeout
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Publisher{
		cfg: cfg, key: LeaseKey(cfg.Schema), connCf: cc,
		log: log.With("component", "outbox-publisher", "schema", cfg.Schema), vars: varsFor(cfg.Schema),
	}, nil
}

// verifiesServer mirrors db.verifiesServer: certificate and hostname
// checked, no plaintext fallback.
func verifiesServer(c *pgx.ConnConfig) bool {
	return c.TLSConfig != nil && !c.TLSConfig.InsecureSkipVerify && c.TLSConfig.ServerName != "" && len(c.Fallbacks) == 0
}

// Leading reports whether this publisher holds the lease now.
func (p *Publisher) Leading() bool { return p.leading.Load() }

// Stats returns this publisher's counters.
func (p *Publisher) Stats() Stats {
	return Stats{
		Leading: p.leading.Load(), Published: p.published.Load(), Errors: p.errs.Load(),
		LagRows: p.lagRows.Load(), LagSeconds: float64(p.lagMicros.Load()) / 1e6,
	}
}

// Run publishes until ctx ends. It waits for the lease, publishes while it
// holds it, and goes back to waiting if it loses it (its session dies) or
// hits a database error. When ctx ends it lets the batch in flight finish
// (bounded by DeliveryTimeout), marks what was acknowledged, releases the
// lease and returns nil.
func (p *Publisher) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := p.term(ctx)
		if errors.Is(err, errCrashed) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			p.fail()
			p.log.Warn("outbox publisher lost the lease or its database session; retrying", "err", err)
		}
		if !sleep(ctx, p.cfg.LeaseRetry) {
			return nil
		}
	}
}

func (p *Publisher) fail() {
	p.errs.Add(1)
	p.vars.errors.Add(1)
}

// term is one session: connect, wait for the lease, lead until an error.
func (p *Publisher) term(ctx context.Context) (err error) {
	conn, err := pgx.ConnectConfig(ctx, p.connCf)
	if err != nil {
		return fmt.Errorf("outbox: connect: %w", err)
	}
	defer func() {
		if errors.Is(err, errCrashed) {
			// A killed process: the socket just goes away.
			_ = conn.PgConn().Conn().Close()
		}
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cctx) // closing the session releases the lease
	}()
	for {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", p.key).Scan(&got); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("outbox: take lease: %w", err)
		}
		if got {
			break
		}
		if !sleep(ctx, p.cfg.LeaseRetry) {
			return nil
		}
	}
	opts := append(append([]kgo.Opt{}, p.cfg.Kafka...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)), // murmur2 of the key, as Kafka's Java client
		kgo.RecordDeliveryTimeout(p.cfg.DeliveryTimeout),
		// Without this, a batch whose request is in flight when the broker
		// stops answering can never be failed (the client must not give up
		// on a request that may have been written), so ProduceSync, the
		// delivery timeout and shutdown all wait for the broker to return.
		// With it the timeout fails the batch and the client re-creates its
		// producer id; the cost is a possible duplicate, which the
		// at-least-once contract already allows.
		kgo.AllowIdempotentProduceCancellation(),
	)
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return fmt.Errorf("outbox: kafka client: %w", err)
	}
	// Close fails anything still buffered; after a clean round there is
	// nothing, after a crash that is the point.
	defer client.Close()
	if off, _ := client.OptValue(kgo.DisableIdempotentWrite).(bool); off {
		return errors.New("outbox: idempotent writes must stay enabled")
	}

	p.pid.Store(conn.PgConn().PID())
	p.leading.Store(true)
	p.vars.leading.Add(1)
	p.log.Info("outbox publisher took the lease")
	defer func() {
		p.leading.Store(false)
		p.vars.leading.Add(-1)
	}()
	return p.lead(ctx, conn, client)
}

// lead polls and publishes while the session lives.
func (p *Publisher) lead(ctx context.Context, conn *pgx.Conn, client *kgo.Client) error {
	for {
		rows, err := p.poll(ctx, conn)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if len(rows) == 0 {
			if !sleep(ctx, p.cfg.PollInterval) {
				return nil
			}
			continue
		}
		if err := p.publish(conn, client, rows); err != nil {
			if errors.Is(err, errCrashed) || errors.Is(err, errMark) {
				return err
			}
			// Kafka refused some records: keep the lease, back off, resend
			// from each aggregate's first unacknowledged event.
			p.fail()
			p.log.Warn("outbox batch partly failed; resending", "err", err)
			if !sleep(ctx, p.cfg.LeaseRetry) {
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

type row struct {
	id                            int64
	eventID                       string
	topic, aggType, aggID, evType string
	seq                           int64
	version                       int32
	producer                      string
	occurredAt                    time.Time
	payloadType                   string
	payload                       []byte
	traceparent, tracestate       string
}

func (p *Publisher) poll(ctx context.Context, conn *pgx.Conn) ([]row, error) {
	s := p.cfg.Schema
	var lagRows int64
	var lagSec float64
	if err := conn.QueryRow(ctx, `SELECT count(*), coalesce(extract(epoch FROM now() - min(occurred_at)), 0)::float8
		FROM `+s+`.outbox WHERE published_at IS NULL`).Scan(&lagRows, &lagSec); err != nil {
		return nil, fmt.Errorf("outbox: measure lag: %w", err)
	}
	p.lagRows.Store(lagRows)
	p.lagMicros.Store(int64(lagSec * 1e6))
	p.vars.lagRows.Set(lagRows)
	p.vars.lagSeconds.Set(lagSec)
	if lagRows == 0 {
		return nil, nil
	}
	// id order is each aggregate's sequence order (outbox_write takes the
	// aggregate's counter lock before inserting), and every snapshot holds
	// a gap-free prefix of each aggregate, so the lowest-id unpublished
	// rows never include an event without its predecessors. Ordering by id
	// rather than (aggregate, sequence) also keeps a busy aggregate from
	// starving the others.
	rs, err := conn.Query(ctx, `SELECT id, event_id::text, topic, aggregate_type, aggregate_id, sequence,
		event_type, schema_version, producer, occurred_at, payload_type, payload, traceparent, tracestate
		FROM `+s+`.outbox WHERE published_at IS NULL ORDER BY id LIMIT $1`, p.cfg.BatchSize)
	if err != nil {
		return nil, fmt.Errorf("outbox: poll: %w", err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.id, &r.eventID, &r.topic, &r.aggType, &r.aggID, &r.seq, &r.evType, &r.version,
			&r.producer, &r.occurredAt, &r.payloadType, &r.payload, &r.traceparent, &r.tracestate); err != nil {
			return nil, fmt.Errorf("outbox: poll: %w", err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("outbox: poll: %w", err)
	}
	return out, nil
}

var errMark = errors.New("outbox: mark published")

// publish sends one batch, waits for every acknowledgement, then marks the
// acknowledged rows: per aggregate only up to its first failure, so a
// failed event is resent together with everything after it.
func (p *Publisher) publish(conn *pgx.Conn, client *kgo.Client, rows []row) error {
	p.batches++
	spans := p.startSpans(rows)
	recs := make([]*kgo.Record, len(rows))
	for i := range rows {
		rec, err := rows[i].record()
		if err != nil {
			endSpans(spans, nil, err)
			return err
		}
		recs[i] = rec
	}
	if p.hooks.markBeforeAck {
		ids := make([]int64, len(rows))
		for i := range rows {
			ids[i] = rows[i].id
		}
		if err := p.mark(conn, ids); err != nil {
			return err
		}
		if p.hooks.crash != nil && p.hooks.crash(stageAfterMark, p.batches) {
			return errCrashed
		}
	}
	// Not the caller's ctx: on shutdown the batch in flight still finishes.
	pctx, cancel := context.WithTimeout(context.Background(), p.cfg.DeliveryTimeout+5*time.Second)
	results := client.ProduceSync(pctx, recs...)
	cancel()
	if p.hooks.crash != nil && p.hooks.crash(stageAfterProduce, p.batches) {
		return errCrashed
	}
	failed := make(map[*kgo.Record]error, len(results))
	var firstErr error
	for _, r := range results {
		if r.Err != nil {
			failed[r.Record] = r.Err
			if firstErr == nil {
				firstErr = r.Err
			}
		}
	}
	if spans != nil {
		endSpans(spans, func(i int) error { return failed[recs[i]] }, nil)
	}
	blocked := map[string]bool{}
	ids := make([]int64, 0, len(rows))
	for i := range rows {
		agg := rows[i].aggType + "\x00" + rows[i].aggID
		if blocked[agg] {
			continue
		}
		if failed[recs[i]] != nil {
			blocked[agg] = true
			continue
		}
		ids = append(ids, rows[i].id)
	}
	if !p.hooks.markBeforeAck {
		if err := p.mark(conn, ids); err != nil {
			return err
		}
	}
	if firstErr != nil {
		p.errs.Add(int64(len(failed)) - 1) // the caller counts one
		p.vars.errors.Add(int64(len(failed)) - 1)
		return fmt.Errorf("outbox: %d of %d records failed: %w", len(failed), len(recs), firstErr)
	}
	return nil
}

// startSpans starts a producer span for each row that has a trace context
// and replaces the row's context with the span's. Nil if tracing is off.
func (p *Publisher) startSpans(rows []row) []trace.Span {
	tp := p.cfg.TracerProvider
	if tp == nil {
		return nil
	}
	spans := make([]trace.Span, len(rows))
	for i := range rows {
		r := &rows[i]
		if r.traceparent == "" {
			continue
		}
		ctx, span := otel.StartPublish(context.Background(), tp, r.traceparent, r.tracestate, otel.Message{
			Topic: r.topic, EventID: r.eventID, EventType: r.evType, AggregateType: r.aggType, Sequence: r.seq,
		})
		spans[i] = span
		r.traceparent, r.tracestate = otel.TraceHeaders(ctx)
	}
	return spans
}

// endSpans ends the spans startSpans began: with each record's error from
// errOf if given, else with err.
func endSpans(spans []trace.Span, errOf func(i int) error, err error) {
	for i, s := range spans {
		e := err
		if errOf != nil {
			e = errOf(i)
		}
		otel.EndSpan(s, e)
	}
}

func (p *Publisher) mark(conn *pgx.Conn, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tag, err := conn.Exec(ctx, `UPDATE `+p.cfg.Schema+`.outbox SET published_at = now()
		WHERE id = ANY($1) AND published_at IS NULL`, ids)
	if err != nil {
		return fmt.Errorf("%w: %w", errMark, err)
	}
	p.published.Add(tag.RowsAffected())
	p.vars.published.Add(tag.RowsAffected())
	return nil
}

// record builds the Kafka record: the Envelope as value, the aggregate id
// as key, the ids and trace context also as headers for routing and
// tracing without decoding.
func (r *row) record() (*kgo.Record, error) {
	env := &eventsv1.Envelope{
		EventId:       r.eventID,
		AggregateType: r.aggType,
		AggregateId:   r.aggID,
		Sequence:      uint64(r.seq), // #nosec G115 -- CHECK (sequence > 0)
		EventType:     r.evType,
		OccurredAt:    timestamppb.New(r.occurredAt),
		Producer:      r.producer,
		SchemaVersion: uint32(r.version), // #nosec G115 -- CHECK (schema_version > 0)
		Payload:       &anypb.Any{TypeUrl: r.payloadType, Value: r.payload},
	}
	if r.traceparent != "" || r.tracestate != "" {
		env.Trace = &eventsv1.TraceContext{Traceparent: r.traceparent, Tracestate: r.tracestate}
	}
	value, err := proto.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("outbox: encode envelope %d: %w", r.id, err)
	}
	headers := []kgo.RecordHeader{
		{Key: "content-type", Value: []byte(ContentType)},
		{Key: "event-id", Value: []byte(r.eventID)},
		{Key: "event-type", Value: []byte(r.evType)},
		{Key: "aggregate-type", Value: []byte(r.aggType)},
		{Key: "sequence", Value: []byte(strconv.FormatInt(r.seq, 10))},
	}
	if r.traceparent != "" {
		headers = append(headers, kgo.RecordHeader{Key: "traceparent", Value: []byte(r.traceparent)})
	}
	if r.tracestate != "" {
		headers = append(headers, kgo.RecordHeader{Key: "tracestate", Value: []byte(r.tracestate)})
	}
	return &kgo.Record{Topic: r.topic, Key: []byte(r.aggID), Value: value, Headers: headers}, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Metrics, published by expvar under "mizan_outbox", one map per schema:
// published, errors (counters, summed over the publishers in the process),
// leading (publishers in this process holding the lease: 0 or 1), lag_rows
// and lag_seconds (backlog at the leader's last poll).
var (
	metrics   = expvar.NewMap("mizan_outbox")
	varsMu    sync.Mutex
	varsByKey = map[string]*schemaVars{}
)

type schemaVars struct {
	published, errors, leading, lagRows expvar.Int
	lagSeconds                          expvar.Float
}

func varsFor(schema string) *schemaVars {
	varsMu.Lock()
	defer varsMu.Unlock()
	if v, ok := varsByKey[schema]; ok {
		return v
	}
	v := &schemaVars{}
	m := new(expvar.Map).Init()
	m.Set("published", &v.published)
	m.Set("errors", &v.errors)
	m.Set("leading", &v.leading)
	m.Set("lag_rows", &v.lagRows)
	m.Set("lag_seconds", &v.lagSeconds)
	metrics.Set(schema, m)
	varsByKey[schema] = v
	return v
}
