package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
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
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

const (
	pgImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	// As the outbox tests: the compose Kafka version, GraalVM native build.
	kafkaImage = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"
	pw         = "test-only-password"
)

// One Postgres and one Kafka for the whole package (Docker memory is
// tight); every test gets its own schema, roles, topic and group.
var (
	infraOnce sync.Once
	infra     struct {
		super   *pgxpool.Pool
		pgAddr  string
		brokers []string
		kafka   testcontainers.Container // the one broker, for the broker-down tests
		err     error
	}
	cleanups []func()
	seq      atomic.Int32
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
		// The second "ready" line (the first is the temporary init server,
		// which answers 57P03) and the port.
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

	kc, err := testcontainers.Run(ctx, kafkaImage,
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
	if kc != nil {
		cleanups = append(cleanups, func() { _ = testcontainers.TerminateContainer(kc) })
	}
	if err != nil {
		return fmt.Errorf("start kafka: %w", err)
	}
	ep, err := kc.PortEndpoint(ctx, "9093/tcp", "")
	if err != nil {
		return err
	}
	infra.brokers = []string{ep}
	infra.kafka = kc
	return nil
}

func dsn(user, pass string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/postgres?sslmode=disable", user, pass, infra.pgAddr)
}

func needInfra(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	infraOnce.Do(func() { infra.err = startInfra() })
	if infra.err != nil {
		t.Fatal(infra.err)
	}
}

func exec(t *testing.T, p *pgxpool.Pool, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if _, err := p.Exec(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func open(t *testing.T, user string) *pgxpool.Pool {
	t.Helper()
	p, err := db.Open(context.Background(), db.Config{DSN: dsn(user, pw), AllowInsecureForTests: true, MaxConns: 12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// env is one consuming service: a schema with inbox.SQL applied, its app
// and auditor logins, a business table the handler writes, and a topic.
type env struct {
	schema, topic string
	owner, app    *pgxpool.Pool
	aud           *pgxpool.Pool
	flaky         sync.Map // event id -> *atomic.Int32 failures so far
}

func newEnv(t *testing.T, partitions int32) *env {
	t.Helper()
	needInfra(t)
	n := seq.Add(1)
	s := fmt.Sprintf("ib%d", n)
	e := &env{schema: s, topic: "mizan." + s}
	exec(t, infra.super,
		fmt.Sprintf("CREATE ROLE mizan_%s_app NOLOGIN", s),
		fmt.Sprintf("CREATE ROLE mizan_%s_auditor NOLOGIN", s),
		fmt.Sprintf("CREATE ROLE %s_owner LOGIN PASSWORD '%s'", s, pw),
		fmt.Sprintf("CREATE ROLE %s_svc LOGIN PASSWORD '%s' IN ROLE mizan_%s_app", s, pw, s),
		fmt.Sprintf("CREATE ROLE %s_aud LOGIN PASSWORD '%s' IN ROLE mizan_%s_auditor", s, pw, s),
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s_owner", s, s),
	)
	e.owner, e.app, e.aud = open(t, s+"_owner"), open(t, s+"_svc"), open(t, s+"_aud")
	frag, err := inbox.SQL(s)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, e.owner, frag, fmt.Sprintf(`CREATE TABLE %[1]s.applied (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, consumer_group text NOT NULL,
		event_id uuid NOT NULL, agg text NOT NULL, seq bigint NOT NULL, payload text NOT NULL);
		GRANT SELECT, INSERT ON %[1]s.applied TO mizan_%[1]s_app`, s))
	createTopic(t, e.topic, partitions)
	return e
}

func createTopic(t *testing.T, topic string, partitions int32) {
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

// handler records each event in the business table. Payload "poison"
// writes and then fails permanently (the write must roll back); "flaky"
// fails transiently twice before it applies; slow delays every event.
func (e *env) handler(group string, slow time.Duration) inbox.Handler {
	return func(ctx context.Context, tx pgx.Tx, ev inbox.Event) error {
		var sv wrapperspb.StringValue
		if err := ev.Envelope.GetPayload().UnmarshalTo(&sv); err != nil {
			return inbox.Permanent(err)
		}
		if slow > 0 {
			time.Sleep(slow)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO "+e.schema+".applied (consumer_group, event_id, agg, seq, payload) VALUES ($1, $2, $3, $4, $5)",
			group, ev.EventID, ev.Envelope.GetAggregateId(), int64(ev.Envelope.GetSequence()), sv.GetValue()); err != nil { // #nosec G115 -- test sequences are small
			return err
		}
		switch sv.GetValue() {
		case "poison":
			return inbox.Permanent(errors.New("handler cannot use this event"))
		case "flaky":
			v, _ := e.flaky.LoadOrStore(ev.EventID, new(atomic.Int32))
			if v.(*atomic.Int32).Add(1) <= 2 {
				return errors.New("transient failure")
			}
		}
		return nil
	}
}

type runner struct {
	c      *inbox.Consumer
	stop   func() error
	exited chan struct{}
	err    error
}

var groupKafkaOpts = []kgo.Opt{
	kgo.SessionTimeout(6 * time.Second), kgo.HeartbeatInterval(300 * time.Millisecond),
	kgo.RebalanceTimeout(20 * time.Second), kgo.FetchMaxWait(200 * time.Millisecond),
}

func (e *env) start(t *testing.T, group string, slow time.Duration, mod func(*inbox.Config), setup func(*inbox.Consumer)) *runner {
	t.Helper()
	cfg := inbox.Config{
		Service: "aml", Group: group, Topics: []string{e.topic}, Schema: e.schema, Pool: e.app,
		Handler: e.handler(group, slow), Kafka: append([]kgo.Opt{kgo.SeedBrokers(infra.brokers...)}, groupKafkaOpts...),
		RetryBackoff: 20 * time.Millisecond,
	}
	if mod != nil {
		mod(&cfg)
	}
	c, err := inbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{c: c, exited: make(chan struct{})}
	go func() {
		r.err = c.Run(ctx)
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

func group(e *env, name string) string { return "aml." + e.schema + "-" + name }

func eventID(agg string, s uint64) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf("mizan-test/%s/%d", agg, s)))
}

func envelope(agg string, s uint64, payload string) *eventsv1.Envelope {
	body, err := anypb.New(wrapperspb.String(payload))
	if err != nil {
		panic(err)
	}
	return &eventsv1.Envelope{
		EventId: eventID(agg, s).String(), AggregateType: "account", AggregateId: agg, Sequence: s,
		EventType: "account.changed", OccurredAt: timestamppb.Now(), Producer: "payments", SchemaVersion: 1,
		Payload: body,
	}
}

type rec struct {
	key   string
	value []byte
}

func ev(agg string, s uint64, payload string) rec {
	v, err := proto.Marshal(envelope(agg, s, payload))
	if err != nil {
		panic(err)
	}
	return rec{agg, v}
}

// produce sends the records one at a time, so they land in this order.
func produce(t *testing.T, topic string, recs ...rec) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(infra.brokers...), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, r := range recs {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := cl.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte(r.key), Value: r.value}).FirstErr()
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

type appliedRow struct {
	eventID uuid.UUID
	agg     string
	seq     int64
	payload string
}

func (e *env) applied(t *testing.T, grp string) []appliedRow {
	t.Helper()
	rows, err := infra.super.Query(context.Background(),
		"SELECT event_id, agg, seq, payload FROM "+e.schema+".applied WHERE consumer_group = $1 ORDER BY id", grp)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []appliedRow
	for rows.Next() {
		var r appliedRow
		if err := rows.Scan(&r.eventID, &r.agg, &r.seq, &r.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := infra.super.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// exactlyOnceInOrder checks that every aggregate's events were applied
// once each, in sequence order 1..want[agg], and nothing else.
func exactlyOnceInOrder(t *testing.T, got []appliedRow, want map[string]int64) {
	t.Helper()
	next := map[string]int64{}
	seen := map[uuid.UUID]bool{}
	for _, r := range got {
		if seen[r.eventID] {
			t.Fatalf("event %s (%s/%d) applied twice", r.eventID, r.agg, r.seq)
		}
		seen[r.eventID] = true
		next[r.agg]++
		if r.seq != next[r.agg] {
			t.Fatalf("%s: applied sequence %d at position %d", r.agg, r.seq, next[r.agg])
		}
	}
	for agg, n := range want {
		if next[agg] != n {
			t.Fatalf("%s: applied %d events, want %d", agg, next[agg], n)
		}
	}
	if len(next) != len(want) {
		t.Fatalf("applied %d aggregates, want %d", len(next), len(want))
	}
}

func pgCode(err error) string {
	pe, _ := db.AsPgError(err)
	return pe.Code
}

var amlIdent = db.Identity{Service: "aml", Actor: "system:inbox-test"}

func applySQL(ctx context.Context, tx pgx.Tx, s, grp string, id uuid.UUID, agg string, sq int64, outcome string) (string, int64, error) {
	var o string
	var last int64
	err := tx.QueryRow(ctx, "SELECT o_outcome, o_last_sequence FROM "+s+".inbox_apply($1, $2, 'payments', 'account', $3, $4, 'account.changed', 'mizan.t', 0, 0, $5)",
		grp, id, agg, sq, outcome).Scan(&o, &last)
	return o, last, err
}

func TestInboxGrantsGuardsAndRules(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	s := e.schema
	call := func(grp, agg string, sq int64) (string, int64) {
		t.Helper()
		var o string
		var last int64
		err := db.WithIdentity(ctx, e.app, amlIdent, func(tx pgx.Tx) error {
			var err error
			o, last, err = applySQL(ctx, tx, s, grp, eventID(agg, uint64(sq)), agg, sq, "applied") // #nosec G115 -- small
			return err
		})
		if err != nil {
			t.Fatalf("inbox_apply %s/%d: %v", agg, sq, err)
		}
		return o, last
	}
	// The rule: n+1 applies, <= n is a duplicate, > n+1 is a gap.
	for _, c := range []struct {
		sq   int64
		want string
		last int64
	}{{1, "applied", 1}, {1, "duplicate", 1}, {3, "gap", 1}, {2, "applied", 2}, {3, "applied", 3}, {2, "duplicate", 3}} {
		if o, last := call("g1", "a", c.sq); o != c.want || last != c.last {
			t.Fatalf("seq %d: %s %d, want %s %d", c.sq, o, last, c.want, c.last)
		}
	}
	// Groups are independent.
	if o, _ := call("g2", "a", 1); o != "applied" {
		t.Fatalf("second group: %s", o)
	}
	// Eight concurrent appliers of one event: exactly one applies.
	var wg sync.WaitGroup
	var appliedN atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if o, _ := call("g1", "b", 1); o == "applied" {
				appliedN.Add(1)
			}
		}()
	}
	wg.Wait()
	if appliedN.Load() != 1 {
		t.Fatalf("concurrent appliers: %d applied, want 1", appliedN.Load())
	}
	// An event id already recorded at another position is refused.
	err := db.WithIdentity(ctx, e.app, amlIdent, func(tx pgx.Tx) error {
		_, _, err := applySQL(ctx, tx, s, "g1", eventID("a", 1), "a", 4, "applied")
		return err
	})
	if pgCode(err) != "MI002" {
		t.Fatalf("reused event id: %v", err)
	}
	// No identity, no apply.
	tx, err := e.app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = applySQL(ctx, tx, s, "g1", eventID("c", 1), "c", 1, "applied")
	_ = tx.Rollback(ctx)
	if pgCode(err) != "ML017" {
		t.Fatalf("no identity: %v", err)
	}

	for _, c := range []struct {
		pool *pgxpool.Pool
		q    string
		want string
	}{
		{e.app, "SELECT count(*) FROM " + s + ".inbox", "42501"},
		{e.app, "UPDATE " + s + ".inbox_position SET last_sequence = 99", "42501"},
		{e.app, "INSERT INTO " + s + ".inbox_dead_letter (consumer_group, topic, kafka_partition, kafka_offset, reason, error, consumer) VALUES ('g', 't', 0, 0, 'invalid', '', 'x')", "42501"},
		{e.app, "SELECT " + s + ".inbox_skip('g1', 'payments', 'account', 'a', 9, 'x')", "42501"},
		{e.app, "SELECT " + s + ".inbox_resolve_dead_letter(1, 'x')", "42501"},
		{e.app, "SELECT " + s + ".inbox_reap('1 day')", "MI002"},
		{e.aud, "SELECT " + s + ".inbox_reap('8 days')", "42501"},
		{e.aud, "DELETE FROM " + s + ".inbox", "42501"},
		{e.owner, "UPDATE " + s + ".inbox SET outcome = 'dead_lettered'", "MI001"},
		{e.owner, "DELETE FROM " + s + ".inbox", "MI001"},
		{e.owner, "TRUNCATE " + s + ".inbox", "MI001"},
		{e.owner, "UPDATE " + s + ".inbox_position SET last_sequence = last_sequence - 1", "MI001"},
		{e.owner, "UPDATE " + s + ".inbox_position SET aggregate_id = 'z'", "MI001"},
		{e.owner, "DELETE FROM " + s + ".inbox_position", "MI001"},
		{e.owner, "TRUNCATE " + s + ".inbox_position", "MI001"},
		{e.owner, "SELECT " + s + ".inbox_skip('g1', 'payments', 'account', 'a', 2, 'backwards')", "MI002"},
	} {
		if _, err := c.pool.Exec(ctx, c.q); pgCode(err) != c.want {
			t.Errorf("%s: err = %v, want %s", c.q, err, c.want)
		}
	}
	for _, tbl := range []string{"inbox", "inbox_position", "inbox_dead_letter", "inbox_skip"} {
		if _, err := e.aud.Exec(ctx, "SELECT count(*) FROM "+s+"."+tbl); err != nil {
			t.Errorf("auditor cannot read %s: %v", tbl, err)
		}
	}
	var n int64
	if err := e.app.QueryRow(ctx, "SELECT "+s+".inbox_reap('7 days')").Scan(&n); err != nil || n != 0 {
		t.Errorf("reap: %d %v", n, err)
	}
	// The operator's skip moves a waiting stream on, and says who and why.
	if _, err := e.owner.Exec(ctx, "SELECT "+s+".inbox_skip('g1', 'payments', 'account', 'a', 4, 'sequence 4 confirmed absent from the payments outbox')"); err != nil {
		t.Fatal(err)
	}
	if o, last := call("g1", "a", 5); o != "applied" || last != 5 {
		t.Fatalf("after skip: %s %d", o, last)
	}
	if e.count(t, "SELECT count(*) FROM "+s+".inbox_skip WHERE from_sequence = 3 AND to_sequence = 4 AND skipped_by = $1", s+"_owner") != 1 {
		t.Fatal("skip not recorded")
	}
	if _, err := e.owner.Exec(ctx, "UPDATE "+s+".inbox_skip SET reason = 'x'"); pgCode(err) != "MI001" {
		t.Errorf("skip edited: %v", err)
	}
}

func TestDuplicatesAndRedeliveriesApplyOnce(t *testing.T) {
	e := newEnv(t, 2)
	// Each event sent two or three times, some long after.
	produce(t, e.topic, ev("a", 1, "x"), ev("a", 2, "x"), ev("a", 2, "x"), ev("b", 1, "x"), ev("a", 1, "x"),
		ev("a", 3, "x"), ev("b", 2, "x"), ev("b", 1, "x"), ev("a", 3, "x"), ev("b", 2, "x"), ev("a", 2, "x"))
	g := group(e, "dups")
	r := e.start(t, g, 0, nil, nil)
	eventually(t, 60*time.Second, "5 applied", func() bool { return r.c.Stats().Applied == 5 })
	eventually(t, 10*time.Second, "6 duplicates", func() bool { return r.c.Stats().Duplicates == 6 })
	// Later redeliveries are still recognised.
	produce(t, e.topic, ev("a", 1, "x"), ev("b", 2, "x"), ev("a", 4, "x"))
	eventually(t, 30*time.Second, "a/4 applied", func() bool { return r.c.Stats().Applied == 6 })
	eventually(t, 10*time.Second, "8 duplicates", func() bool { return r.c.Stats().Duplicates == 8 })
	exactlyOnceInOrder(t, e.applied(t, g), map[string]int64{"a": 4, "b": 2})
	if st := r.c.Stats(); st.Gaps != 0 || st.DeadLettered != 0 || st.GapsOpen != 0 {
		t.Fatalf("stats = %+v", st)
	}
	// A second group in the same schema applies the stream independently.
	g2 := group(e, "other")
	r2 := e.start(t, g2, 0, nil, nil)
	eventually(t, 60*time.Second, "second group applied all", func() bool { return r2.c.Stats().Applied == 6 })
	exactlyOnceInOrder(t, e.applied(t, g2), map[string]int64{"a": 4, "b": 2})
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
}

// TestPartialRetryOrder12434 is the publisher's partial-batch retry: 4 is
// read before 3, then 3 and 4 again. "Ignore anything older" would apply 4
// and drop 3; the n+1 rule applies 1 2 3 4.
func TestPartialRetryOrder12434(t *testing.T) {
	e := newEnv(t, 1)
	produce(t, e.topic, ev("a", 1, "x"), ev("b", 1, "x"), ev("a", 2, "x"), ev("a", 4, "x"), ev("b", 2, "x"),
		ev("a", 3, "x"), ev("b", 3, "x"), ev("a", 4, "x"))
	g := group(e, "order")
	r := e.start(t, g, 0, nil, nil)
	eventually(t, 60*time.Second, "7 applied", func() bool { return r.c.Stats().Applied == 7 })
	exactlyOnceInOrder(t, e.applied(t, g), map[string]int64{"a": 4, "b": 3})
	if st := r.c.Stats(); st.Gaps != 1 || st.Duplicates != 0 || st.GapsOpen != 0 {
		t.Fatalf("stats = %+v, want 1 gap, closed", st)
	}
}

// TestGapIsHeldReportedAndFilled: a gap that stays open is reported, the
// offset is held (a restarted member re-reads the gap record), and the
// redelivery fills it.
func TestGapIsHeldReportedAndFilled(t *testing.T) {
	e := newEnv(t, 1)
	produce(t, e.topic, ev("a", 1, "x"), ev("a", 3, "x"), ev("b", 1, "x"))
	g := group(e, "gap")
	fast := func(c *inbox.Config) { c.GapTimeout = 500 * time.Millisecond }
	r := e.start(t, g, 0, fast, nil)
	eventually(t, 60*time.Second, "gap reported", func() bool { return r.c.Stats().GapsStuck >= 1 })
	if st := r.c.Stats(); st.Applied != 2 || st.Gaps != 1 || st.GapsOpen != 1 {
		t.Fatalf("stats = %+v", st) // b, on the same partition, was not held up
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// The offset was held at a/3: a new member re-reads it (and b/1, a
	// duplicate) but not a/1.
	r2 := e.start(t, g, 0, fast, nil)
	eventually(t, 60*time.Second, "gap re-read", func() bool { return r2.c.Stats().Gaps == 1 && r2.c.Stats().Duplicates == 1 })
	// The publisher's resend: 2, then 3 again.
	produce(t, e.topic, ev("a", 2, "x"), ev("a", 3, "x"))
	eventually(t, 30*time.Second, "gap filled", func() bool { return r2.c.Stats().Applied == 2 && r2.c.Stats().GapsOpen == 0 })
	if err := r2.stop(); err != nil {
		t.Fatal(err)
	}
	exactlyOnceInOrder(t, e.applied(t, g), map[string]int64{"a": 3, "b": 1})
	// Now the offset is past everything: a new member reads nothing.
	r3 := e.start(t, g, 0, nil, nil)
	time.Sleep(4 * time.Second)
	if st := r3.c.Stats(); st.Applied+st.Duplicates+st.Gaps != 0 {
		t.Fatalf("offset not advanced after the gap closed: %+v", st)
	}
}

// TestKilledAfterDBCommitBeforeOffsetCommit: the consumer dies after its
// database commits and before any offset commit; the restart re-reads and
// applies nothing twice.
func TestKilledAfterDBCommitBeforeOffsetCommit(t *testing.T) {
	e := newEnv(t, 1)
	var recs []rec
	want := map[string]int64{}
	for i := 0; i < 40; i++ {
		agg := fmt.Sprintf("acc-%d", i%4)
		want[agg]++
		recs = append(recs, ev(agg, uint64(want[agg]), "x")) // #nosec G115 -- small
	}
	produce(t, e.topic, recs...)
	g := group(e, "kill")
	first := e.start(t, g, 0, nil, func(c *inbox.Consumer) {
		inbox.SetCrash(c, func(stage string, finished int) bool { return stage == inbox.StageAfterDBCommit && finished == 25 })
	})
	select {
	case <-first.exited:
		if !errors.Is(first.err, inbox.ErrCrashed) {
			t.Fatalf("first consumer: %v, want a crash", first.err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("first consumer did not crash")
	}
	if n := len(e.applied(t, g)); n != 25 {
		t.Fatalf("applied before the crash = %d, want 25", n)
	}
	second := e.start(t, g, 0, nil, nil)
	eventually(t, 60*time.Second, "everything applied", func() bool { return len(e.applied(t, g)) == 40 })
	time.Sleep(time.Second)
	exactlyOnceInOrder(t, e.applied(t, g), want)
	st := second.c.Stats()
	t.Logf("after the crash: applied %d, duplicates %d", st.Applied, st.Duplicates)
	if st.Applied != 15 || st.Duplicates < 1 {
		t.Fatalf("second consumer stats = %+v, want 15 applied and the re-read records skipped", st)
	}
}

// TestRebalanceAppliesEverythingOnce: a second member joins mid-stream and
// the first leaves mid-stream.
func TestRebalanceAppliesEverythingOnce(t *testing.T) {
	e := newEnv(t, 4)
	var recs []rec
	want := map[string]int64{}
	for i := 0; i < 360; i++ {
		agg := fmt.Sprintf("acc-%d", i%12)
		want[agg]++
		recs = append(recs, ev(agg, uint64(want[agg]), "x")) // #nosec G115 -- small
	}
	produce(t, e.topic, recs...)
	g := group(e, "rebalance")
	small := func(c *inbox.Config) { c.PollRecords = 20 }
	a := e.start(t, g, 8*time.Millisecond, small, nil)
	eventually(t, 60*time.Second, "a under way", func() bool { return a.c.Stats().Applied >= 40 })
	b := e.start(t, g, 8*time.Millisecond, small, nil)
	eventually(t, 60*time.Second, "b takes a share", func() bool { return b.c.Stats().Applied >= 20 })
	if err := a.stop(); err != nil {
		t.Fatal(err)
	}
	eventually(t, 90*time.Second, "everything applied", func() bool { return len(e.applied(t, g)) >= 360 })
	time.Sleep(time.Second)
	exactlyOnceInOrder(t, e.applied(t, g), want)
	sa, sb := a.c.Stats(), b.c.Stats()
	t.Logf("rebalance: a applied %d (dups %d), b applied %d (dups %d)", sa.Applied, sa.Duplicates, sb.Applied, sb.Duplicates)
	if sa.Applied+sb.Applied != 360 {
		t.Fatalf("applied %d + %d, want 360", sa.Applied, sb.Applied)
	}
}

func TestPoisonIsDeadLetteredAndTheStreamContinues(t *testing.T) {
	e := newEnv(t, 1)
	bad, _ := proto.Marshal(&eventsv1.Envelope{EventId: "not-a-uuid", AggregateType: "account", AggregateId: "a", Sequence: 9, Producer: "payments", EventType: "account.changed"})
	produce(t, e.topic,
		ev("a", 1, "x"),
		rec{"a", []byte{0x0a, 0x05, 'a'}}, // truncated protobuf
		rec{"a", bad},                     // decodes, but no event id
		ev("b", 1, "poison"),              // handler refuses it permanently
		ev("a", 2, "x"), ev("b", 2, "x"),
		ev("c", 1, "flaky"), // fails twice, then applies
	)
	g := group(e, "poison")
	r := e.start(t, g, 0, nil, nil)
	eventually(t, 60*time.Second, "stream through", func() bool { return r.c.Stats().Applied == 4 })
	st := r.c.Stats()
	if st.DeadLettered != 3 || st.Errors < 2 {
		t.Fatalf("stats = %+v, want 3 dead-lettered and the flaky retries counted", st)
	}
	got := e.applied(t, g)
	exactlyOnceInOrder(t, []appliedRow{got[0], got[1], got[3]}, map[string]int64{"a": 2, "c": 1})
	for _, row := range got {
		if row.payload == "poison" {
			t.Fatal("the poison event's handler write was committed")
		}
	}
	if len(got) != 4 || got[2].agg != "b" || got[2].seq != 2 {
		t.Fatalf("applied = %+v", got)
	}
	s := e.schema
	if n := e.count(t, "SELECT count(*) FROM "+s+".inbox_dead_letter WHERE consumer_group = $1", g); n != 3 {
		t.Fatalf("dead letters = %d", n)
	}
	for reason, n := range map[string]int{"undecodable": 1, "invalid": 1, "handler": 1} {
		if got := e.count(t, "SELECT count(*) FROM "+s+".inbox_dead_letter WHERE reason = $1 AND record_value IS NOT NULL", reason); got != n {
			t.Errorf("%s dead letters = %d", reason, got)
		}
	}
	if n := e.count(t, "SELECT count(*) FROM "+s+".inbox WHERE aggregate_id = 'b' AND sequence = 1 AND outcome = 'dead_lettered'"); n != 1 {
		t.Fatal("b/1 not recorded as dead-lettered")
	}
	// The operator resolves one, once.
	ctx := context.Background()
	if _, err := e.owner.Exec(ctx, "SELECT "+s+".inbox_resolve_dead_letter(id, 'replayed by hand') FROM "+s+".inbox_dead_letter WHERE reason = 'handler'"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Exec(ctx, "SELECT "+s+".inbox_resolve_dead_letter(id, 'again') FROM "+s+".inbox_dead_letter WHERE reason = 'handler'"); pgCode(err) != "MI001" {
		t.Fatalf("resolved twice: %v", err)
	}
	if _, err := e.owner.Exec(ctx, "DELETE FROM "+s+".inbox_dead_letter"); pgCode(err) != "MI001" {
		t.Fatalf("dead letter deleted: %v", err)
	}
}

// TestEndToEndWithOutboxPublisher: the real outbox publisher, its leader
// killed repeatedly while services write, two consumers in one group
// applying. Every committed event is applied exactly once, in order.
func TestEndToEndWithOutboxPublisher(t *testing.T) {
	needInfra(t)
	ctx := context.Background()
	n := seq.Add(1)
	ob := fmt.Sprintf("ob%d", n)
	exec(t, infra.super,
		fmt.Sprintf("CREATE ROLE mizan_%s_app NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE mizan_%s_publisher NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE mizan_%s_auditor NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE %s_owner LOGIN PASSWORD '%s'", ob, pw),
		fmt.Sprintf("CREATE ROLE %s_svc LOGIN PASSWORD '%s' IN ROLE mizan_%s_app", ob, pw, ob),
		fmt.Sprintf("CREATE ROLE %s_pub LOGIN PASSWORD '%s' IN ROLE mizan_%s_publisher", ob, pw, ob),
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s_owner", ob, ob),
	)
	obOwner, obApp := open(t, ob+"_owner"), open(t, ob+"_svc")
	frag, err := outbox.SQL(ob)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, obOwner, frag)
	e := newEnv(t, 4)

	startPublisher := func() func() {
		p, err := outbox.New(outbox.Config{
			Schema: ob, DSN: dsn(ob+"_pub", pw), AllowInsecureForTests: true,
			Kafka:     []kgo.Opt{kgo.SeedBrokers(infra.brokers...)},
			BatchSize: 25, PollInterval: 20 * time.Millisecond, LeaseRetry: 100 * time.Millisecond, DeliveryTimeout: 20 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = p.Run(pctx); close(done) }()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		return stop
	}
	startPublisher()
	startPublisher()
	g := group(e, "e2e")
	a := e.start(t, g, 0, nil, nil)
	b := e.start(t, g, 0, nil, nil)

	// Kill whichever publisher holds the lease, every 300ms.
	stopKiller := make(chan struct{})
	kills := make(chan int, 1)
	go func() {
		k := 0
		defer func() { kills <- k }()
		for {
			select {
			case <-stopKiller:
				return
			case <-time.After(300 * time.Millisecond):
			}
			var killed bool
			if err := infra.super.QueryRow(ctx, `SELECT coalesce(bool_or(pg_terminate_backend(pid)), false) FROM pg_locks
				WHERE locktype = 'advisory' AND granted AND ((classid::bigint << 32) | objid::bigint) = $1`,
				outbox.LeaseKey(ob)).Scan(&killed); err == nil && killed {
				k++
			}
		}
	}()
	ident := db.Identity{Service: "payments", Actor: "system:inbox-e2e"}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(w))) // #nosec G404 -- test data
			for i := 0; i < 40; i++ {
				err := db.WithIdentity(ctx, obApp, ident, func(tx pgx.Tx) error {
					_, err := outbox.Write(ctx, tx, ob, outbox.Event{
						Topic: e.topic, AggregateType: "account", AggregateID: fmt.Sprintf("acc-%d", rnd.Intn(10)),
						Type: "account.changed", Payload: wrapperspb.String(fmt.Sprintf("w%d/%d", w, i)),
					})
					return err
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// Keep killing for a while after the writes, then let it drain.
	time.Sleep(time.Second)
	close(stopKiller)
	k := <-kills

	type orow struct {
		id  uuid.UUID
		agg string
		sq  int64
	}
	var outboxRows []orow
	rows, err := infra.super.Query(ctx, "SELECT event_id, aggregate_id, sequence FROM "+ob+".outbox ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var r orow
		if err := rows.Scan(&r.id, &r.agg, &r.sq); err != nil {
			t.Fatal(err)
		}
		outboxRows = append(outboxRows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(outboxRows) != 320 {
		t.Fatalf("outbox rows = %d", len(outboxRows))
	}
	eventually(t, 120*time.Second, "every event applied", func() bool { return len(e.applied(t, g)) >= 320 })
	time.Sleep(2 * time.Second)
	got := e.applied(t, g)
	want := map[string]int64{}
	byID := map[uuid.UUID]orow{}
	for _, r := range outboxRows {
		want[r.agg] = max(want[r.agg], r.sq)
		byID[r.id] = r
	}
	exactlyOnceInOrder(t, got, want)
	for _, r := range got {
		if o, ok := byID[r.eventID]; !ok || o.sq != r.seq || o.agg != r.agg {
			t.Fatalf("applied %s %s/%d, not what the outbox holds", r.eventID, r.agg, r.seq)
		}
	}
	sa, sb := a.c.Stats(), b.c.Stats()
	t.Logf("end to end: leader killed %d times; %d events; applied %d+%d, duplicates %d+%d, gaps %d+%d",
		k, len(outboxRows), sa.Applied, sb.Applied, sa.Duplicates, sb.Duplicates, sa.Gaps, sb.Gaps)
	if k == 0 {
		t.Fatal("no publisher was killed")
	}
	if sa.Applied+sb.Applied != 320 || sa.DeadLettered+sb.DeadLettered != 0 {
		t.Fatalf("stats a=%+v b=%+v", sa, sb)
	}
}
