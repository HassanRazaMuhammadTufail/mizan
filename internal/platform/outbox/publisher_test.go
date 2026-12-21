package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

const (
	pgImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	// Same Kafka version as compose (P4.1), in the GraalVM native build,
	// which starts in seconds and needs a fraction of the JVM's memory.
	kafkaImage = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"
	pw         = "test-only-password"
	partitions = 4
)

var ident = db.Identity{Service: "payments", Actor: "system:outbox-test"}

// One Postgres and one Kafka for the whole package (Docker memory is
// tight); every test gets its own schema, roles and topic.
var (
	infraOnce sync.Once
	infra     struct {
		super   *pgxpool.Pool
		pgAddr  string
		brokers []string
		err     error
	}
	cleanups  []func()
	schemaSeq atomic.Int32
)

func TestMain(m *testing.M) {
	code := m.Run()
	for i := len(cleanups) - 1; i >= 0; i-- {
		cleanups[i]()
	}
	os.Exit(code)
}

func startInfra() error {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, pgImage,
		tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"),
		// WithWaitStrategy replaces BasicWaitStrategies, so wait for both: the
		// second "ready" line (the first comes from the temporary init server,
		// which would answer 57P03) and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if pg != nil {
		cleanups = append(cleanups, func() { _ = testcontainers.TerminateContainer(pg) })
	}
	if err != nil {
		return fmt.Errorf("start postgres (is Docker reachable?): %w", err)
	}
	if infra.pgAddr, err = pg.PortEndpoint(ctx, "5432/tcp", ""); err != nil {
		return err
	}
	if infra.super, err = db.Open(ctx, db.Config{DSN: dsn("test", "test"), AllowInsecureForTests: true}); err != nil {
		return err
	}
	cleanups = append(cleanups, infra.super.Close)

	// Kafka occasionally exits during start-up on a busy runner; a start is
	// tried up to three times, and a failure carries the end of Kafka's log.
	var kc testcontainers.Container
	for attempt := 1; ; attempt++ {
		kc, err = startKafka(ctx)
		if err == nil {
			break
		}
		if kc != nil {
			err = fmt.Errorf("%w; kafka log: %s", err, containerLogTail(ctx, kc))
			_ = testcontainers.TerminateContainer(kc)
		}
		if attempt == 3 {
			return fmt.Errorf("start kafka: %w", err)
		}
	}
	cleanups = append(cleanups, func() { _ = testcontainers.TerminateContainer(kc) })
	ep, err := kc.PortEndpoint(ctx, "9093/tcp", "")
	if err != nil {
		return err
	}
	infra.brokers = []string{ep}
	return nil
}

// startKafka runs the single-node test broker. Kafka must advertise the
// address the test reaches it at, which is known only once the port is
// mapped: the entrypoint waits for it.
func startKafka(ctx context.Context) (testcontainers.Container, error) {
	return testcontainers.Run(ctx, kafkaImage,
		testcontainers.WithExposedPorts("9093/tcp"),
		testcontainers.WithEnv(map[string]string{
			"KAFKA_NODE_ID":                                  "1",
			"KAFKA_PROCESS_ROLES":                            "broker,controller",
			"KAFKA_LISTENERS":                                "PLAINTEXT://0.0.0.0:9093,BROKER://0.0.0.0:9092,CONTROLLER://0.0.0.0:9094",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":           "BROKER:PLAINTEXT,PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT",
			"KAFKA_INTER_BROKER_LISTENER_NAME":               "BROKER",
			"KAFKA_CONTROLLER_LISTENER_NAMES":                "CONTROLLER",
			"KAFKA_CONTROLLER_QUORUM_VOTERS":                 "1@localhost:9094",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":         "1",
			"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR": "1",
			"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":            "1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":         "0",
			"KAFKA_AUTO_CREATE_TOPICS_ENABLE":                "false",
			"KAFKA_OPTS":                                     "-Xmx256m",
		}),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) { hc.Memory = 640 << 20 }),
		testcontainers.WithEntrypoint("bash", "-c",
			`while [ ! -f /tmp/advertised ]; do sleep 0.1; done; export KAFKA_ADVERTISED_LISTENERS="$(cat /tmp/advertised)"; exec /etc/kafka/docker/run`),
		testcontainers.WithLifecycleHooks(testcontainers.ContainerLifecycleHooks{
			PostStarts: []testcontainers.ContainerHook{func(ctx context.Context, c testcontainers.Container) error {
				if err := wait.ForMappedPort("9093/tcp").WaitUntilReady(ctx, c); err != nil {
					return err
				}
				ep, err := c.PortEndpoint(ctx, "9093/tcp", "PLAINTEXT")
				if err != nil {
					return err
				}
				if err := c.CopyToContainer(ctx, []byte(ep+",BROKER://localhost:9092"), "/tmp/advertised", 0o644); err != nil {
					return err
				}
				return wait.ForLog("Kafka Server started").WithStartupTimeout(2*time.Minute).WaitUntilReady(ctx, c)
			}},
		}),
	)
}

// containerLogTail returns the last 2 KB of a container's log, for errors.
func containerLogTail(ctx context.Context, c testcontainers.Container) string {
	rc, err := c.Logs(ctx)
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	defer func() { _ = rc.Close() }()
	b, _ := io.ReadAll(io.LimitReader(rc, 1<<20))
	if len(b) > 2048 {
		b = b[len(b)-2048:]
	}
	return string(b)
}

func dsn(user, pass string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/postgres?sslmode=disable", user, pass, infra.pgAddr)
}

type env struct {
	schema, topic string
	super         *pgxpool.Pool
	app           *pgxpool.Pool // member of mizan_<s>_app
	pub           *pgxpool.Pool // member of mizan_<s>_publisher
	owner         *pgxpool.Pool
}

// newEnv creates a schema with the roles the fragment expects, applies
// outbox.SQL as the schema owner, adds a business table, and creates a
// topic of the same name with several partitions.
func newEnv(t *testing.T) *env {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	infraOnce.Do(func() { infra.err = startInfra() })
	if infra.err != nil {
		t.Fatal(infra.err)
	}
	ctx := context.Background()
	s := fmt.Sprintf("ob%d", schemaSeq.Add(1))
	e := &env{schema: s, topic: "mizan." + s, super: infra.super}
	for _, q := range []string{
		fmt.Sprintf("CREATE ROLE mizan_%s_app NOLOGIN", s),
		fmt.Sprintf("CREATE ROLE mizan_%s_publisher NOLOGIN", s),
		fmt.Sprintf("CREATE ROLE mizan_%s_auditor NOLOGIN", s),
		fmt.Sprintf("CREATE ROLE %s_owner LOGIN PASSWORD '%s'", s, pw),
		fmt.Sprintf("CREATE ROLE %s_svc LOGIN PASSWORD '%s' IN ROLE mizan_%s_app", s, pw, s),
		fmt.Sprintf("CREATE ROLE %s_pub LOGIN PASSWORD '%s' IN ROLE mizan_%s_publisher", s, pw, s),
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s_owner", s, s),
	} {
		if _, err := e.super.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	open := func(user string) *pgxpool.Pool {
		p, err := db.Open(ctx, db.Config{DSN: dsn(user, pw), AllowInsecureForTests: true, MaxConns: 12})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	e.owner, e.app, e.pub = open(s+"_owner"), open(s+"_svc"), open(s+"_pub")
	frag, err := outbox.SQL(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Exec(ctx, frag); err != nil {
		t.Fatalf("apply fragment: %v", err)
	}
	if _, err := e.owner.Exec(ctx, fmt.Sprintf(`CREATE TABLE %[1]s.things (id text PRIMARY KEY, n int NOT NULL);
		GRANT INSERT ON %[1]s.things TO mizan_%[1]s_app`, s)); err != nil {
		t.Fatal(err)
	}
	createTopic(t, e.topic)
	return e
}

func createTopic(t *testing.T, topic string) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(infra.brokers...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	rt := kmsg.NewCreateTopicsRequestTopic()
	rt.Topic, rt.NumPartitions, rt.ReplicationFactor = topic, partitions, 1
	req.Topics = append(req.Topics, rt)
	req.TimeoutMillis = 30000
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := req.RequestWith(ctx, cl)
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	if err := kerr.ErrorForCode(resp.Topics[0].ErrorCode); err != nil {
		t.Fatalf("create topic: %v", err)
	}
}

// write commits one business row and one event for agg in one transaction.
func (e *env) write(ctx context.Context, agg string, n int) (outbox.Written, error) {
	var w outbox.Written
	err := db.WithIdentity(ctx, e.app, ident, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO "+e.schema+".things VALUES ($1, $2)", fmt.Sprintf("%s/%d/%d", agg, n, rand.Int63()), n); err != nil { // #nosec G404 -- test ids
			return err
		}
		var err error
		w, err = outbox.Write(ctx, tx, e.schema, outbox.Event{
			Topic: e.topic, AggregateType: "account", AggregateID: agg, Type: "account.changed",
			Payload: wrapperspb.String(fmt.Sprintf("%s/%d", agg, n)), TraceParent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		})
		return err
	})
	return w, err
}

// writeConcurrently runs 8 writers, each writing per events to aggregates
// picked at random from aggs.
func (e *env) writeConcurrently(t *testing.T, per, aggs int) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(g))) // #nosec G404 -- test data
			for i := 0; i < per; i++ {
				if _, err := e.write(context.Background(), fmt.Sprintf("acc-%d", r.Intn(aggs)), g*per+i); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

type running struct {
	p      *outbox.Publisher
	stop   func() error
	exited chan struct{} // closed when Run returns
	err    error         // Run's result, valid once exited is closed
}

// crashed waits for r's Run to return the crash hook's error.
func (r *running) crashed(t *testing.T) {
	t.Helper()
	select {
	case <-r.exited:
		if !errors.Is(r.err, outbox.ErrCrashed) {
			t.Fatalf("publisher: %v, want a crash", r.err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("publisher did not crash")
	}
}

func (e *env) start(t *testing.T, batch int, leaseRetry time.Duration, setup func(*outbox.Publisher)) *running {
	t.Helper()
	p, err := outbox.New(outbox.Config{
		Schema: e.schema, DSN: dsn(e.schema+"_pub", pw), AllowInsecureForTests: true,
		Kafka:     []kgo.Opt{kgo.SeedBrokers(infra.brokers...)},
		BatchSize: batch, PollInterval: 20 * time.Millisecond, LeaseRetry: leaseRetry, DeliveryTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(p)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{p: p, exited: make(chan struct{})}
	go func() {
		r.err = p.Run(ctx)
		close(r.exited)
	}()
	r.stop = func() error {
		cancel()
		<-r.exited
		return r.err
	}
	t.Cleanup(func() { _ = r.stop() })
	return r
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) unpublished(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.super.QueryRow(context.Background(), "SELECT count(*) FROM "+e.schema+".outbox WHERE published_at IS NULL").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type outboxRow struct {
	eventID, agg string
	seq          int64
}

func (e *env) outboxRows(t *testing.T) []outboxRow {
	t.Helper()
	rows, err := e.super.Query(context.Background(), "SELECT event_id::text, aggregate_id, sequence FROM "+e.schema+".outbox ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.eventID, &r.agg, &r.seq); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

type consumed struct {
	env       *eventsv1.Envelope
	key       string
	partition int32
}

// consume reads the topic from the start until it has seen want distinct
// events and then nothing new for a moment, or nothing new for idle.
func (e *env) consume(t *testing.T, want int, idle time.Duration) []consumed {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(infra.brokers...), kgo.ConsumeTopics(e.topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	var out []consumed
	distinct := map[string]bool{}
	start := time.Now()
	deadline := start.Add(90 * time.Second)
	for time.Now().Before(deadline) {
		wait := idle
		if len(distinct) >= want {
			wait = 500 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		fs := cl.PollFetches(ctx)
		cancel()
		if errs := fs.Errors(); len(errs) > 0 && !errors.Is(errs[0].Err, context.DeadlineExceeded) {
			t.Fatalf("consume: %v", errs[0].Err)
		}
		n := 0
		fs.EachRecord(func(r *kgo.Record) {
			n++
			var env eventsv1.Envelope
			if err := proto.Unmarshal(r.Value, &env); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			distinct[env.GetEventId()] = true
			out = append(out, consumed{env: &env, key: string(r.Key), partition: r.Partition})
		})
		// A quiet poll ends the read only once something has arrived, or after
		// 30s of nothing: under load the first fetch can be slower than idle,
		// and stopping then would report every event missing.
		if n == 0 && (len(out) > 0 || time.Since(start) > 30*time.Second) {
			return out
		}
	}
	t.Fatal("consume: deadline")
	return nil
}

// deliveryCheck compares what the outbox committed with what Kafka holds:
// the I8 check (ADR-008). missing must be 0; duplicates are allowed.
func deliveryCheck(rows []outboxRow, got []consumed) (missing []string, duplicates int) {
	seen := map[string]int{}
	for _, c := range got {
		seen[c.env.GetEventId()]++
	}
	for _, r := range rows {
		if seen[r.eventID] == 0 {
			missing = append(missing, r.eventID)
		}
	}
	return missing, len(got) - len(seen)
}

// applyInOrder replays the stream per aggregate the way ADR-003 asks
// consumers to: apply n+1 after n, skip at or below n, leave a gap for
// redelivery. It returns how far each aggregate got.
func applyInOrder(got []consumed) map[string]uint64 {
	last := map[string]uint64{}
	for _, c := range got {
		a := c.env.GetAggregateId()
		if c.env.GetSequence() == last[a]+1 {
			last[a]++
		}
	}
	return last
}

func maxSeq(rows []outboxRow) map[string]uint64 {
	m := map[string]uint64{}
	for _, r := range rows {
		if uint64(r.seq) > m[r.agg] { // #nosec G115 -- sequences are positive
			m[r.agg] = uint64(r.seq) // #nosec G115
		}
	}
	return m
}

func TestWriteCommitsWithTheBusinessChange(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w, err := e.write(ctx, "acc-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if w.Sequence != 1 || w.EventID.Version() != 7 {
		t.Fatalf("written = %+v", w)
	}
	// Rolled back: neither the business row nor the event exists, and the
	// sequence is not used up.
	boom := errors.New("boom")
	err = db.WithIdentity(ctx, e.app, ident, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO "+e.schema+".things VALUES ('rolled-back', 0)"); err != nil {
			return err
		}
		if _, err := outbox.Write(ctx, tx, e.schema, outbox.Event{Topic: e.topic, AggregateType: "account",
			AggregateID: "acc-1", Type: "account.changed", Payload: wrapperspb.String("x")}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if w, err = e.write(ctx, "acc-1", 2); err != nil || w.Sequence != 2 {
		t.Fatalf("after rollback: %+v %v", w, err)
	}
	var things, events int
	var producer string
	_ = e.super.QueryRow(ctx, "SELECT count(*) FROM "+e.schema+".things").Scan(&things)
	_ = e.super.QueryRow(ctx, "SELECT count(*), max(producer) FROM "+e.schema+".outbox").Scan(&events, &producer)
	if things != 2 || events != 2 || producer != "payments" {
		t.Fatalf("things=%d events=%d producer=%q, want 2 2 payments", things, events, producer)
	}
	// No identity, no event.
	tx, err := e.app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = outbox.Write(ctx, tx, e.schema, outbox.Event{Topic: e.topic, AggregateType: "account",
		AggregateID: "acc-1", Type: "account.changed", Payload: wrapperspb.String("x")})
	if pe, ok := db.AsPgError(err); !ok || pe.Code != "ML017" {
		t.Fatalf("no identity: %v", err)
	}
}

func TestGrantsAndGuards(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.write(ctx, "acc-1", 1); err != nil {
		t.Fatal(err)
	}
	s := e.schema
	code := func(err error) string {
		pe, _ := db.AsPgError(err)
		return pe.Code
	}
	for _, c := range []struct {
		pool *pgxpool.Pool
		q    string
		want string
	}{
		{e.app, "SELECT count(*) FROM " + s + ".outbox", "42501"},
		{e.app, "INSERT INTO " + s + ".outbox (event_id, topic, aggregate_type, aggregate_id, sequence, event_type, schema_version, producer, occurred_at, payload_type, payload) VALUES (gen_random_uuid(), 't', 'a', 'b', 9, 'a.b', 1, 'x', now(), 't', '')", "42501"},
		{e.app, "UPDATE " + s + ".outbox_sequence SET last_sequence = 9", "42501"},
		{e.pub, "UPDATE " + s + ".outbox SET payload = 'x'", "42501"},
		{e.pub, "DELETE FROM " + s + ".outbox", "42501"},
		{e.pub, "SELECT " + s + ".outbox_write(gen_random_uuid(), 't', 'a', 'b', 'a.b', 1, 't', '')", "42501"},
		{e.owner, "UPDATE " + s + ".outbox SET payload = 'x'", "MO001"},
		{e.owner, "DELETE FROM " + s + ".outbox", "MO002"},
		{e.owner, "TRUNCATE " + s + ".outbox", "MO002"},
		{e.pub, "SELECT " + s + ".outbox_reap('1 minute')", "MO002"},
	} {
		if _, err := c.pool.Exec(ctx, c.q); code(err) != c.want {
			t.Errorf("%s: err = %v, want %s", c.q, err, c.want)
		}
	}
	// The publisher sets published_at once, and only that.
	if _, err := e.pub.Exec(ctx, "UPDATE "+s+".outbox SET published_at = now()"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pub.Exec(ctx, "UPDATE "+s+".outbox SET published_at = now()"); code(err) != "MO001" {
		t.Errorf("second mark: %v", err)
	}
	var n int64
	if err := e.pub.QueryRow(ctx, "SELECT "+s+".outbox_reap('7 days')").Scan(&n); err != nil || n != 0 {
		t.Errorf("reap: %d %v", n, err)
	}
	// Not even a superuser moves published_at once set (short of
	// disabling triggers).
	if _, err := e.super.Exec(ctx, "UPDATE "+s+".outbox SET published_at = published_at - interval '8 days'"); code(err) != "MO001" {
		t.Errorf("superuser moved published_at: %v", err)
	}
}

func TestPerAggregateOrderUnderConcurrentWriters(t *testing.T) {
	e := newEnv(t)
	r := e.start(t, 50, 100*time.Millisecond, nil)
	e.writeConcurrently(t, 40, 5) // 320 events over 5 aggregates, publisher running
	eventually(t, 60*time.Second, "everything published", func() bool { return e.unpublished(t) == 0 })

	rows := e.outboxRows(t)
	if len(rows) != 320 {
		t.Fatalf("outbox rows = %d", len(rows))
	}
	// Sequences per aggregate are 1..n with no gaps, in id order.
	next := map[string]int64{}
	for _, row := range rows {
		next[row.agg]++
		if row.seq != next[row.agg] {
			t.Fatalf("%s: sequence %d at position %d", row.agg, row.seq, next[row.agg])
		}
	}

	got := e.consume(t, 320, 10*time.Second)
	missing, dups := deliveryCheck(rows, got)
	if len(missing) != 0 || dups != 0 {
		t.Fatalf("missing=%d duplicates=%d, want 0 0 (no faults)", len(missing), dups)
	}
	// Each aggregate's events arrive on one partition, exactly in sequence.
	seq := map[string]uint64{}
	part := map[string]int32{}
	for _, c := range got {
		a := c.env.GetAggregateId()
		if c.key != a {
			t.Fatalf("key %q for aggregate %q", c.key, a)
		}
		if p, ok := part[a]; ok && p != c.partition {
			t.Fatalf("%s on partitions %d and %d", a, p, c.partition)
		}
		part[a] = c.partition
		if c.env.GetSequence() != seq[a]+1 {
			t.Fatalf("%s: got sequence %d after %d", a, c.env.GetSequence(), seq[a])
		}
		seq[a]++
		if c.env.GetProducer() != "payments" || c.env.GetEventType() != "account.changed" ||
			c.env.GetPayload().GetTypeUrl() != "type.googleapis.com/google.protobuf.StringValue" ||
			c.env.GetTrace().GetTraceparent() == "" || c.env.GetSchemaVersion() != 1 || c.env.GetOccurredAt() == nil {
			t.Fatalf("envelope fields: %v", c.env)
		}
	}
	if st := r.p.Stats(); st.Published != 320 || !st.Leading || st.LagRows != 0 {
		t.Fatalf("stats = %+v", st)
	}
	if err := r.stop(); err != nil {
		t.Fatalf("clean shutdown: %v", err)
	}
	if r.p.Leading() {
		t.Fatal("still leading after shutdown")
	}
}

func TestOnlyOnePublisherLeadsAndStandbyTakesOver(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// a leads first; it retries slowly after losing its session, so the
	// standby, which retries fast, is the one that takes over.
	a := e.start(t, 20, 3*time.Second, nil)
	eventually(t, 10*time.Second, "a leads", a.p.Leading)
	b := e.start(t, 20, 50*time.Millisecond, nil)
	time.Sleep(500 * time.Millisecond)
	if b.p.Leading() {
		t.Fatal("two publishers lead")
	}
	holder := func() uint32 {
		var pid uint32
		err := e.super.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted
			AND ((classid::bigint << 32) | objid::bigint) = $1`, outbox.LeaseKey(e.schema)).Scan(&pid)
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}
	if holder() != outbox.BackendPID(a.p) {
		t.Fatal("lease not held by a's session")
	}
	for i := 0; i < 20; i++ {
		if _, err := e.write(ctx, fmt.Sprintf("acc-%d", i%3), i); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, 30*time.Second, "first events published", func() bool { return e.unpublished(t) == 0 })

	// Kill a's session: its lease goes with it.
	if _, err := e.super.Exec(ctx, "SELECT pg_terminate_backend($1)", outbox.BackendPID(a.p)); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "b takes over", b.p.Leading)
	eventually(t, 10*time.Second, "a notices", func() bool { return !a.p.Leading() })
	if holder() != outbox.BackendPID(b.p) {
		t.Fatal("lease not held by b's session")
	}
	for i := 20; i < 40; i++ {
		if _, err := e.write(ctx, fmt.Sprintf("acc-%d", i%3), i); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, 30*time.Second, "later events published", func() bool { return e.unpublished(t) == 0 })
	time.Sleep(3500 * time.Millisecond) // a has retried by now and stays standby
	if a.p.Leading() || !b.p.Leading() {
		t.Fatalf("a leading=%v b leading=%v", a.p.Leading(), b.p.Leading())
	}
	rows := e.outboxRows(t)
	missing, dups := deliveryCheck(rows, e.consume(t, len(rows), 10*time.Second))
	t.Logf("takeover: %d events, missing %d, duplicates %d", len(rows), len(missing), dups)
	if len(missing) != 0 {
		t.Fatalf("missing %d events", len(missing))
	}
	if a.p.Stats().Errors == 0 {
		t.Error("a did not count its lost lease")
	}
}

func TestPublisherKilledMidBatchRedelivers(t *testing.T) {
	e := newEnv(t)
	e.writeConcurrently(t, 25, 6) // 200 events, before any publisher runs
	// The first publisher dies after Kafka acknowledged its second batch and
	// before it marked it.
	first := e.start(t, 50, 100*time.Millisecond, func(p *outbox.Publisher) {
		outbox.SetCrash(p, func(stage string, batch int) bool { return stage == outbox.StageAfterProduce && batch == 2 })
	})
	first.crashed(t)
	if n := e.unpublished(t); n != 150 {
		t.Fatalf("unpublished after crash = %d, want 150", n)
	}
	e.start(t, 50, 100*time.Millisecond, nil)
	eventually(t, 60*time.Second, "everything published", func() bool { return e.unpublished(t) == 0 })

	rows := e.outboxRows(t)
	got := e.consume(t, len(rows), 10*time.Second)
	missing, dups := deliveryCheck(rows, got)
	t.Logf("killed mid-batch: %d events, %d records consumed, missing %d, duplicates %d", len(rows), len(got), len(missing), dups)
	if len(missing) != 0 {
		t.Fatalf("missing %d events", len(missing))
	}
	if dups != 50 {
		t.Fatalf("duplicates = %d, want 50 (the unmarked batch, sent twice)", dups)
	}
	// A consumer applying in sequence order still gets everything.
	want := maxSeq(rows)
	for a, n := range applyInOrder(got) {
		if n != want[a] {
			t.Fatalf("%s: applied up to %d of %d", a, n, want[a])
		}
	}
}

func TestLeaseKilledRepeatedlyUnderLoadLosesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.start(t, 25, 100*time.Millisecond, nil)
	b := e.start(t, 25, 100*time.Millisecond, nil)
	stop := make(chan struct{})
	done := make(chan struct{})
	var kills atomic.Int64
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			for _, r := range []*running{a, b} {
				if r.p.Leading() {
					if _, err := e.super.Exec(ctx, "SELECT pg_terminate_backend($1)", outbox.BackendPID(r.p)); err == nil {
						kills.Add(1)
					}
				}
			}
		}
	}()
	// Keep writing in waves until at least three leaders have been killed
	// mid-load: on a fast machine one burst of writes is published before the
	// first kill, and a run where no kill lands proves nothing.
	for round := 0; round < 10 || kills.Load() < 3; round++ {
		if round == 200 {
			t.Fatalf("only %d leader kills landed in %d rounds of writes", kills.Load(), round)
		}
		e.writeConcurrently(t, 5, 8) // 40 events per round
		time.Sleep(50 * time.Millisecond)
	}
	close(stop)
	<-done
	eventually(t, 60*time.Second, "everything published", func() bool { return e.unpublished(t) == 0 })
	rows := e.outboxRows(t)
	got := e.consume(t, len(rows), 10*time.Second)
	missing, dups := deliveryCheck(rows, got)
	t.Logf("lease killed %d times: %d events, %d records consumed, missing %d, duplicates %d", kills.Load(), len(rows), len(got), len(missing), dups)
	if len(missing) != 0 {
		t.Fatalf("missing %d events", len(missing))
	}
	want := maxSeq(rows)
	for agg, n := range applyInOrder(got) {
		if n != want[agg] {
			t.Fatalf("%s: applied up to %d of %d", agg, n, want[agg])
		}
	}
}

// TestMarkBeforeAckLosesEvents is the negative control: a publisher that
// marks rows before Kafka has them loses the batch it dies on, and the
// delivery check reports exactly those events missing.
func TestMarkBeforeAckLosesEvents(t *testing.T) {
	e := newEnv(t)
	e.writeConcurrently(t, 25, 6) // 200 events
	bad := e.start(t, 50, 100*time.Millisecond, func(p *outbox.Publisher) {
		outbox.SetMarkBeforeAck(p)
		outbox.SetCrash(p, func(stage string, batch int) bool { return stage == outbox.StageAfterMark && batch == 2 })
	})
	bad.crashed(t)
	e.start(t, 50, 100*time.Millisecond, nil)
	eventually(t, 60*time.Second, "everything marked", func() bool { return e.unpublished(t) == 0 })

	rows := e.outboxRows(t)
	got := e.consume(t, len(rows), 5*time.Second)
	missing, dups := deliveryCheck(rows, got)
	t.Logf("mark-before-ack: %d events, missing %d, duplicates %d", len(rows), len(missing), dups)
	if len(missing) != 50 {
		t.Fatalf("missing = %d, want 50: the check must catch the lost batch", len(missing))
	}
}
