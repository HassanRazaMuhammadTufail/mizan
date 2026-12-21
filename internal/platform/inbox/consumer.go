package inbox

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Defaults of Config.
const (
	DefaultGapTimeout   = 2 * time.Minute
	DefaultRetryBackoff = 200 * time.Millisecond
	MaxRetryBackoff     = 10 * time.Second
	DefaultPollRecords  = 100
	MaxPollRecords      = 1000
)

const (
	pollWait      = 500 * time.Millisecond // how often an idle consumer looks at its gaps
	commitTimeout = 10 * time.Second
	maxErrorText  = 2000
)

// Event is what a Handler gets: the decoded envelope and where it was read.
type Event struct {
	Envelope  *eventsv1.Envelope
	EventID   uuid.UUID
	Topic     string
	Partition int32
	Offset    int64
}

// Handler applies one event. Everything it changes must go through tx, the
// transaction that also records the event as applied: that is what makes the
// effect happen once. It must not commit or roll back tx. A nil error
// commits; Permanent(err) dead-letters the event and moves on; any other
// error rolls back and the event is retried.
type Handler func(ctx context.Context, tx pgx.Tx, ev Event) error

type permanentError struct{ err error }

func (e permanentError) Error() string { return "permanent: " + e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks a handler error as one that retrying cannot fix (the
// event is malformed for this handler, refers to something that will never
// exist, ...). The event is dead-lettered and its stream continues.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// Config describes a consumer.
type Config struct {
	// Service is the consuming service, for example "aml". The database
	// identity of every transaction carries it.
	Service string
	// Group is the Kafka consumer group id; it must start with Service and a
	// dot ("aml.alerts"), the prefix the broker's ACLs grant.
	Group string
	// Topics to consume.
	Topics []string
	// Schema is where inbox.SQL was applied.
	Schema string
	// Pool connects as a member of mizan_<schema>_app.
	Pool *pgxpool.Pool
	// Actor is the identity's actor; empty means "system:inbox:<group>".
	Actor string
	// Handler applies events.
	Handler Handler
	// Kafka configures the client: seed brokers, TLS, SASL, group timeouts.
	// The consumer sets the group, topics, offset reset and committing
	// itself.
	Kafka []kgo.Opt
	// GapTimeout is how long a gap may stay open before it is reported (and
	// reported again); 0 means DefaultGapTimeout.
	GapTimeout time.Duration
	// PollRecords bounds the records processed between two chances to
	// rebalance; 0 means DefaultPollRecords. Rebalances wait while a poll is
	// processed, so PollRecords times the slowest handler must stay well
	// under the group's rebalance timeout (kgo.RebalanceTimeout, 60 s by
	// default), or the member is dropped from the group: still correct (its
	// commits are refused and its partitions re-read elsewhere), but wasted.
	PollRecords int
	// RetryBackoff is the first wait after a transient error; it doubles up
	// to MaxRetryBackoff. 0 means DefaultRetryBackoff.
	RetryBackoff time.Duration
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// TracerProvider, if set, gives each record a consumer span, child of
	// the producer's span from the envelope's trace context, and runs the
	// handler under it: events the handler writes to its own outbox then
	// continue the same trace. Nil (the default, and otel.Provider's
	// TracerProvider while tracing is off) traces nothing.
	TracerProvider trace.TracerProvider
}

// Stats is a snapshot of one consumer's counters.
type Stats struct {
	Applied      int64 // events applied by this consumer
	Duplicates   int64 // events skipped as already applied (s <= n)
	Gaps         int64 // records not applied because s > n+1
	GapsOpen     int64 // streams waiting for a missing event now
	GapsStuck    int64 // reports of gaps older than GapTimeout
	DeadLettered int64 // records written to the dead-letter table
	Errors       int64 // transient failures, fetch and commit errors
	Lag          int64 // records behind the high watermarks at the last poll
}

// Consumer applies a group's share of its topics. Run one or more per group
// (in one process or many); Kafka spreads the partitions over them.
type Consumer struct {
	cfg  Config
	id   db.Identity
	log  *slog.Logger
	vars *groupVars

	applied, duplicates, gaps, gapsStuck, dead, errs atomic.Int64
	gapsOpen, lag                                    atomic.Int64

	mu    sync.Mutex
	parts map[topicPartition]*partState

	finished int // records finished, for the test hooks
	hooks    testHooks
}

type testHooks struct {
	// crash, if it returns true after a record's database commit, makes Run
	// stop dead there, as if the process were killed: no offset commit.
	crash func(stage string, finished int) bool
}

const stageAfterDBCommit = "after-db-commit"

var errCrashed = errors.New("inbox: consumer crashed (test hook)")

type topicPartition struct {
	topic     string
	partition int32
}

// partState is what the consumer knows about one partition it owns.
type partState struct {
	next      kgo.EpochOffset // after the last finished record; Offset -1 if none
	committed int64           // last offset committed by this consumer, -1 if none
	hwm       int64           // high watermark at the last fetch, -1 if unknown
	gaps      map[streamKey]*gap
}

type streamKey struct{ producer, aggType, aggID string }

// gap is a stream waiting for a missing event. The partition's committed
// offset stays at offset until the stream has applied seq.
type gap struct {
	epoch    int32
	offset   int64  // first gap record of the stream
	seq      uint64 // highest sequence seen in the gap
	last     uint64 // the stream's position, as last reported by the database
	since    time.Time
	reported time.Time
}

var (
	serviceRE = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	groupRE   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,249}$`)
	aggTypeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	topicRE   = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,249}$`)
)

// New checks cfg and returns a consumer; nothing connects until Run.
func New(cfg Config) (*Consumer, error) {
	if !serviceRE.MatchString(cfg.Service) {
		return nil, fmt.Errorf("inbox: invalid service name %q", cfg.Service)
	}
	if !groupRE.MatchString(cfg.Group) || !strings.HasPrefix(cfg.Group, cfg.Service+".") || len(cfg.Group) == len(cfg.Service)+1 {
		return nil, fmt.Errorf("inbox: group %q must be %q followed by a name (the broker grants groups by service prefix)", cfg.Group, cfg.Service+".")
	}
	if len(cfg.Topics) == 0 {
		return nil, errors.New("inbox: no topics")
	}
	for _, t := range cfg.Topics {
		if !topicRE.MatchString(t) {
			return nil, fmt.Errorf("inbox: invalid topic %q", t)
		}
	}
	if err := ValidateSchema(cfg.Schema); err != nil {
		return nil, err
	}
	if cfg.Pool == nil || cfg.Handler == nil {
		return nil, errors.New("inbox: a pool and a handler are required")
	}
	if cfg.Actor == "" {
		cfg.Actor = "system:inbox:" + cfg.Group
	}
	if cfg.GapTimeout <= 0 {
		cfg.GapTimeout = DefaultGapTimeout
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = DefaultRetryBackoff
	}
	switch {
	case cfg.PollRecords == 0:
		cfg.PollRecords = DefaultPollRecords
	case cfg.PollRecords < 0 || cfg.PollRecords > MaxPollRecords:
		return nil, fmt.Errorf("inbox: poll records must be 1..%d", MaxPollRecords)
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Consumer{
		cfg: cfg, id: db.Identity{Service: cfg.Service, Actor: cfg.Actor},
		log:   log.With("component", "inbox-consumer", "group", cfg.Group, "schema", cfg.Schema),
		vars:  varsFor(cfg.Group),
		parts: map[topicPartition]*partState{},
	}, nil
}

// Stats returns this consumer's counters.
func (c *Consumer) Stats() Stats {
	return Stats{
		Applied: c.applied.Load(), Duplicates: c.duplicates.Load(), Gaps: c.gaps.Load(),
		GapsOpen: c.gapsOpen.Load(), GapsStuck: c.gapsStuck.Load(), DeadLettered: c.dead.Load(),
		Errors: c.errs.Load(), Lag: c.lag.Load(),
	}
}

// Run consumes until ctx ends, then commits what is safe, leaves the group
// and returns nil. It returns an error only if the Kafka client cannot be
// built; everything else is retried.
func (c *Consumer) Run(ctx context.Context) error {
	opts := append(append([]kgo.Opt{}, c.cfg.Kafka...),
		kgo.ConsumerGroup(c.cfg.Group),
		kgo.ConsumeTopics(c.cfg.Topics...),
		// A new group reads the topics from the start: events the topic
		// still holds are not lost to a consumer that came late.
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsRevoked(c.drop),
		kgo.OnPartitionsLost(c.drop),
	)
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return fmt.Errorf("inbox: kafka client: %w", err)
	}
	defer func() {
		client.AllowRebalance()
		client.Close() // leaves the group; with autocommit off it commits nothing
	}()
	for {
		pctx, cancel := context.WithTimeout(ctx, pollWait)
		fs := client.PollRecords(pctx, c.cfg.PollRecords)
		cancel()
		if fs.IsClientClosed() {
			return nil
		}
		fs.EachError(func(topic string, partition int32, err error) {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return
			}
			c.fail()
			c.log.Warn("inbox fetch failed", "topic", topic, "partition", partition, "err", err)
		})
		var stop error
		fs.EachPartition(func(p kgo.FetchTopicPartition) {
			for _, r := range p.Records {
				if stop != nil {
					return
				}
				stop = c.process(ctx, r)
			}
			if stop == nil && len(p.Records) > 0 {
				c.setHighWatermark(p.Topic, p.Partition, p.HighWatermark)
			}
		})
		if errors.Is(stop, errCrashed) {
			return stop // killed: no offset commit
		}
		c.checkGaps()
		c.commit(client)
		if stop != nil || ctx.Err() != nil {
			return nil
		}
		client.AllowRebalance()
	}
}

// outcome of one record.
const (
	outApplied      = "applied"
	outDuplicate    = "duplicate"
	outGap          = "gap"
	outDeadLettered = "dead_lettered" // a decoded event, recorded in the inbox
	outDeadRaw      = "dead_raw"      // an undecodable or invalid record
)

type result struct {
	outcome string
	last    uint64 // the stream's position after the call
}

var errNothingToCommit = errors.New("inbox: nothing to commit")

// process finishes one record: applied, skipped, held as a gap or
// dead-lettered. Transient errors are retried here until ctx ends, so the
// partition never moves past an unfinished record. It returns ctx's error
// if ctx ended first.
func (c *Consumer) process(ctx context.Context, r *kgo.Record) (perr error) {
	ev, reason, derr := decode(r)
	var outcome string // for the span
	var attempts int
	if c.cfg.TracerProvider != nil {
		var span trace.Span
		ctx, span = c.startSpan(ctx, r, ev, derr)
		defer func() {
			span.SetAttributes(attribute.String(otel.AttrOutcome, outcome), attribute.Int(otel.AttrAttempts, attempts))
			otel.EndSpan(span, perr)
		}()
	}
	backoff := c.cfg.RetryBackoff
	for attempt := 1; ; attempt++ {
		var res result
		var err error
		if derr != nil {
			res.outcome = outDeadRaw
			err = db.WithIdentity(ctx, c.cfg.Pool, c.id, func(tx pgx.Tx) error {
				return c.deadLetter(ctx, tx, r, ev, reason, derr)
			})
		} else {
			res, err = c.apply(ctx, r, ev)
		}
		outcome, attempts = res.outcome, attempt
		if err == nil {
			c.finish(r, ev, res, derr)
			c.finished++
			if c.hooks.crash != nil && c.hooks.crash(stageAfterDBCommit, c.finished) {
				return errCrashed
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.fail()
		trace.SpanFromContext(ctx).AddEvent("retry") // a no-op without a span
		c.log.Warn("inbox: record not applied; retrying", "topic", r.Topic, "partition", r.Partition,
			"offset", r.Offset, "attempt", attempt, "err", err)
		if !sleep(ctx, backoff) {
			return ctx.Err()
		}
		backoff = min(backoff*2, MaxRetryBackoff)
	}
}

// startSpan starts the record's consumer span (StartProcess).
func (c *Consumer) startSpan(ctx context.Context, r *kgo.Record, ev Event, derr error) (context.Context, trace.Span) {
	m := otel.Message{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Group: c.cfg.Group}
	var tp, ts string
	if derr == nil {
		e := ev.Envelope
		m.EventID, m.EventType, m.AggregateType = ev.EventID.String(), e.GetEventType(), e.GetAggregateType()
		m.Sequence = int64(e.GetSequence()) // #nosec G115 -- decode refuses sequences above MaxInt64
		tp, ts = e.GetTrace().GetTraceparent(), e.GetTrace().GetTracestate()
	}
	return otel.StartProcess(ctx, c.cfg.TracerProvider, tp, ts, m)
}

// apply runs inbox_apply and, if the event is next in its stream, the
// handler, in one transaction. A permanent handler error rolls that back and
// records the event as dead-lettered instead, in a second transaction.
func (c *Consumer) apply(ctx context.Context, r *kgo.Record, ev Event) (result, error) {
	var res result
	err := db.WithIdentity(ctx, c.cfg.Pool, c.id, func(tx pgx.Tx) error {
		var err error
		if res, err = c.inboxApply(ctx, tx, ev, outApplied); err != nil {
			return err
		}
		if res.outcome != outApplied {
			return errNothingToCommit
		}
		return c.cfg.Handler(ctx, tx, ev)
	})
	switch {
	case err == nil || errors.Is(err, errNothingToCommit):
		return res, nil
	case !IsPermanent(err):
		return res, err
	}
	herr := err
	c.log.Error("inbox: handler refused the event permanently; dead-lettering it", "event_id", ev.EventID,
		"event_type", ev.Envelope.GetEventType(), "producer", ev.Envelope.GetProducer(),
		"aggregate_type", ev.Envelope.GetAggregateType(), "aggregate_id", ev.Envelope.GetAggregateId(),
		"sequence", ev.Envelope.GetSequence(), "err", herr)
	err = db.WithIdentity(ctx, c.cfg.Pool, c.id, func(tx pgx.Tx) error {
		var err error
		if res, err = c.inboxApply(ctx, tx, ev, outDeadLettered); err != nil {
			return err
		}
		if res.outcome != outDeadLettered {
			return errNothingToCommit // applied meanwhile by another member
		}
		return c.deadLetter(ctx, tx, r, ev, "handler", herr)
	})
	if errors.Is(err, errNothingToCommit) {
		err = nil
	}
	return res, err
}

func (c *Consumer) inboxApply(ctx context.Context, tx pgx.Tx, ev Event, outcome string) (result, error) {
	e := ev.Envelope
	var res result
	var last int64
	err := tx.QueryRow(ctx, "SELECT o_outcome, o_last_sequence FROM "+c.cfg.Schema+
		".inbox_apply($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
		c.cfg.Group, ev.EventID, e.GetProducer(), e.GetAggregateType(), e.GetAggregateId(),
		int64(e.GetSequence()), // #nosec G115 -- decode refuses sequences above MaxInt64
		e.GetEventType(), ev.Topic, ev.Partition, ev.Offset, outcome).Scan(&res.outcome, &last)
	if err != nil {
		return result{}, fmt.Errorf("inbox: inbox_apply: %w", err)
	}
	res.last = uint64(last) // #nosec G115 -- CHECK (last_sequence >= 0)
	return res, nil
}

func (c *Consumer) deadLetter(ctx context.Context, tx pgx.Tx, r *kgo.Record, ev Event, reason string, cause error) error {
	var eventID *uuid.UUID
	var producer, aggType, aggID, evType *string
	var seq *int64
	if e := ev.Envelope; e != nil {
		if ev.EventID != uuid.Nil {
			eventID = &ev.EventID
		}
		producer, aggType, aggID, evType = clip(e.GetProducer()), clip(e.GetAggregateType()), clip(e.GetAggregateId()), clip(e.GetEventType())
		if s := e.GetSequence(); s > 0 && s <= math.MaxInt64 {
			v := int64(s) // #nosec G115 -- bounded above
			seq = &v
		}
	}
	msg := cause.Error()
	if len(msg) > maxErrorText {
		msg = strings.ToValidUTF8(msg[:maxErrorText], "")
	}
	_, err := tx.Exec(ctx, "SELECT "+c.cfg.Schema+".inbox_dead_letter($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)",
		c.cfg.Group, r.Topic, r.Partition, r.Offset, r.Key, r.Value, eventID, producer, aggType, aggID, seq, evType, reason, msg)
	if err != nil {
		return fmt.Errorf("inbox: dead-letter: %w", err)
	}
	return nil
}

// clip keeps a dead letter's descriptive fields printable and short.
func clip(s string) *string {
	if s == "" {
		return nil
	}
	s = strings.ToValidUTF8(s, "?")
	if len(s) > 256 {
		s = strings.ToValidUTF8(s[:256], "")
	}
	return &s
}

// decode turns a record into an Event, or says why it cannot be applied.
func decode(r *kgo.Record) (Event, string, error) {
	ev := Event{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset}
	var env eventsv1.Envelope
	if err := proto.Unmarshal(r.Value, &env); err != nil {
		return ev, "undecodable", fmt.Errorf("decode envelope: %w", err)
	}
	ev.Envelope = &env
	id, err := uuid.Parse(env.GetEventId())
	if err != nil || id == uuid.Nil {
		return ev, "invalid", fmt.Errorf("event_id %q is not a UUID", env.GetEventId())
	}
	ev.EventID = id
	switch {
	case !aggTypeRE.MatchString(env.GetAggregateType()):
		return ev, "invalid", fmt.Errorf("invalid aggregate_type %q", env.GetAggregateType())
	case env.GetAggregateId() == "" || len(env.GetAggregateId()) > 128 || !utf8.ValidString(env.GetAggregateId()):
		return ev, "invalid", errors.New("aggregate_id must be 1 to 128 bytes of UTF-8")
	case string(r.Key) != env.GetAggregateId():
		// The key decides the partition, and per-stream order holds only
		// within one partition.
		return ev, "invalid", errors.New("record key is not the aggregate_id")
	case env.GetProducer() == "" || len(env.GetProducer()) > 63 || !utf8.ValidString(env.GetProducer()):
		return ev, "invalid", errors.New("producer must be 1 to 63 bytes of UTF-8")
	case env.GetSequence() < 1 || env.GetSequence() > math.MaxInt64:
		return ev, "invalid", fmt.Errorf("sequence %d out of range", env.GetSequence())
	case env.GetEventType() == "" || len(env.GetEventType()) > 200 || !utf8.ValidString(env.GetEventType()):
		return ev, "invalid", errors.New("event_type must be 1 to 200 bytes of UTF-8")
	}
	return ev, "", nil
}

func keyOf(ev Event) streamKey {
	e := ev.Envelope
	return streamKey{e.GetProducer(), e.GetAggregateType(), e.GetAggregateId()}
}

// part returns the state of a partition, creating it. Call with c.mu held.
func (c *Consumer) part(topic string, partition int32) *partState {
	k := topicPartition{topic, partition}
	ps := c.parts[k]
	if ps == nil {
		ps = &partState{next: kgo.EpochOffset{Epoch: -1, Offset: -1}, committed: -1, hwm: -1, gaps: map[streamKey]*gap{}}
		c.parts[k] = ps
	}
	return ps
}

// finish records a finished record: counters, the partition's next offset,
// and its gaps.
func (c *Consumer) finish(r *kgo.Record, ev Event, res result, derr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ps := c.part(r.Topic, r.Partition)
	ps.next = kgo.EpochOffset{Epoch: r.LeaderEpoch, Offset: r.Offset + 1}
	switch res.outcome {
	case outApplied:
		c.applied.Add(1)
		c.vars.applied.Add(1)
	case outDuplicate:
		c.duplicates.Add(1)
		c.vars.duplicates.Add(1)
	case outGap:
		c.gaps.Add(1)
		c.vars.gaps.Add(1)
	case outDeadLettered, outDeadRaw:
		c.dead.Add(1)
		c.vars.dead.Add(1)
	}
	if derr != nil {
		c.log.Error("inbox: record cannot be decoded; dead-lettered", "topic", r.Topic, "partition", r.Partition,
			"offset", r.Offset, "err", derr)
		return
	}
	k := keyOf(ev)
	g := ps.gaps[k]
	if res.outcome == outGap {
		seq := ev.Envelope.GetSequence()
		if g == nil {
			now := time.Now()
			g = &gap{epoch: r.LeaderEpoch, offset: r.Offset, seq: seq, since: now, reported: now}
			ps.gaps[k] = g
			c.log.Warn("inbox: gap; holding the offset and waiting for the missing event", "producer", k.producer,
				"aggregate_type", k.aggType, "aggregate_id", k.aggID, "awaiting", res.last+1, "got", seq,
				"topic", r.Topic, "partition", r.Partition, "offset", r.Offset)
		}
		g.seq = max(g.seq, seq)
	}
	if g != nil {
		g.last = res.last
		if res.last >= g.seq {
			delete(ps.gaps, k)
			c.log.Info("inbox: gap closed", "producer", k.producer, "aggregate_type", k.aggType,
				"aggregate_id", k.aggID, "position", res.last, "waited", time.Since(g.since).Round(time.Millisecond))
		}
	}
	c.updateGapsOpenLocked()
}

func (c *Consumer) updateGapsOpenLocked() {
	var n int64
	for _, ps := range c.parts {
		n += int64(len(ps.gaps))
	}
	c.vars.gapsOpen.Add(n - c.gapsOpen.Swap(n))
}

// checkGaps reports gaps that have outlived GapTimeout, and again every
// GapTimeout while they stay open.
func (c *Consumer) checkGaps() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for tp, ps := range c.parts {
		for k, g := range ps.gaps {
			if now.Sub(g.since) < c.cfg.GapTimeout || now.Sub(g.reported) < c.cfg.GapTimeout {
				continue
			}
			g.reported = now
			c.gapsStuck.Add(1)
			c.vars.gapsStuck.Add(1)
			c.log.Error("inbox: gap not filled; offset held, nothing skipped. Operator: check the producer's publisher and outbox (inbox package doc)",
				"producer", k.producer, "aggregate_type", k.aggType, "aggregate_id", k.aggID,
				"awaiting", g.last+1, "highest_seen", g.seq, "topic", tp.topic, "partition", tp.partition,
				"held_offset", g.offset, "open_for", now.Sub(g.since).Round(time.Second))
		}
	}
}

func (c *Consumer) setHighWatermark(topic string, partition int32, hwm int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.part(topic, partition).hwm = hwm
	c.updateLagLocked()
}

func (c *Consumer) updateLagLocked() {
	var n int64
	for _, ps := range c.parts {
		if ps.hwm >= 0 && ps.next.Offset >= 0 && ps.hwm > ps.next.Offset {
			n += ps.hwm - ps.next.Offset
		}
	}
	c.vars.lag.Add(n - c.lag.Swap(n))
}

// commit commits, per owned partition, the offset after the last finished
// record, or the first record of the earliest open gap if that is lower.
// Every record below it has been applied, skipped or dead-lettered in a
// committed database transaction. A failed commit is only logged: the next
// one covers it, and until then a restart merely re-reads more.
func (c *Consumer) commit(client *kgo.Client) {
	c.mu.Lock()
	offsets := map[string]map[int32]kgo.EpochOffset{}
	for tp, ps := range c.parts {
		at := ps.next
		for _, g := range ps.gaps {
			if g.offset < at.Offset {
				at = kgo.EpochOffset{Epoch: g.epoch, Offset: g.offset}
			}
		}
		if at.Offset <= ps.committed {
			continue
		}
		if offsets[tp.topic] == nil {
			offsets[tp.topic] = map[int32]kgo.EpochOffset{}
		}
		offsets[tp.topic][tp.partition] = at
	}
	c.mu.Unlock()
	if len(offsets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), commitTimeout)
	defer cancel()
	client.CommitOffsetsSync(ctx, offsets, func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
		if err != nil {
			c.fail()
			c.log.Warn("inbox: offset commit failed; will retry", "err", err)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, t := range resp.Topics {
			for _, p := range t.Partitions {
				if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
					c.fail()
					c.log.Warn("inbox: offset commit refused; will retry", "topic", t.Topic, "partition", p.Partition, "err", err)
					continue
				}
				if ps := c.parts[topicPartition{t.Topic, p.Partition}]; ps != nil {
					ps.committed = offsets[t.Topic][p.Partition].Offset
				}
			}
		}
	})
}

// drop forgets partitions that were revoked or lost. Offsets for them were
// committed before the rebalance was allowed (or cannot be, if lost); the
// new owner starts from the committed offset and its inbox_apply calls
// skip what this member applied.
func (c *Consumer) drop(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic, ps := range lost {
		for _, p := range ps {
			delete(c.parts, topicPartition{topic, p})
		}
	}
	c.updateGapsOpenLocked()
	c.updateLagLocked()
}

func (c *Consumer) fail() {
	c.errs.Add(1)
	c.vars.errors.Add(1)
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

// Metrics, published by expvar under "mizan_inbox", one map per group,
// summed over the group's consumers in this process.
var (
	metrics   = expvar.NewMap("mizan_inbox")
	varsMu    sync.Mutex
	varsByKey = map[string]*groupVars{}
)

type groupVars struct {
	applied, duplicates, gaps, gapsOpen, gapsStuck, dead, errors, lag expvar.Int
}

func varsFor(group string) *groupVars {
	varsMu.Lock()
	defer varsMu.Unlock()
	if v, ok := varsByKey[group]; ok {
		return v
	}
	v := &groupVars{}
	m := new(expvar.Map).Init()
	m.Set("applied", &v.applied)
	m.Set("duplicates", &v.duplicates)
	m.Set("gaps", &v.gaps)
	m.Set("gaps_open", &v.gapsOpen)
	m.Set("gaps_stuck", &v.gapsStuck)
	m.Set("dead_lettered", &v.dead)
	m.Set("errors", &v.errors)
	m.Set("lag", &v.lag)
	metrics.Set(group, m)
	varsByKey[group] = v
	return v
}
