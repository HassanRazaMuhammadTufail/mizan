package prove

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// The phase 4 gate scenario (plan task P4.6): the outbox publisher's leader
// is killed again and again while events are written, and a consumer group
// applies them through the inbox.
//
// No service on develop writes to an outbox yet (wiring every service's
// outbox is P4.3), so the producer here is a test aggregate: a row in a
// table of its own whose every change writes one event in the same
// transaction, exactly as a service would through outbox.Write. The
// publisher (internal/platform/outbox) and the consumer
// (internal/platform/inbox) are the real packages, against a real Kafka.

// KafkaImage is the broker the phase 4 scenario runs: the same Kafka
// version as compose, in the GraalVM native build, which starts in seconds
// and needs a fraction of the JVM's memory (as the outbox and inbox tests).
const KafkaImage = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"

const (
	p46Out        = "p46out" // the producer's schema: outbox and the test aggregate
	p46In         = "p46in"  // the consumer's schema: inbox and what it applied
	p46Topic      = "mizan.prove.p46"
	p46Group      = "prove.p46"
	p46Aggregates = 10
	p46Writers    = 8
	p46PerRound   = 5 // events per writer per round
)

// appliedEvent is one event as a consumer applied it, in apply order.
type appliedEvent struct {
	EventID string
	Agg     string
	Seq     int64
}

// committedEvent is one event as the outbox committed it.
type committedEvent struct {
	EventID string
	Agg     string
	Seq     int64
}

// checkAppliedOnce is the effectively-once check: every committed event
// applied exactly once, nothing else applied, and each aggregate's events
// applied in sequence order 1, 2, 3 ...
func checkAppliedOnce(s *sc, who string, committed []committedEvent, applied []appliedEvent) {
	want := map[string]committedEvent{}
	for _, c := range committed {
		want[c.EventID] = c
	}
	seen := map[string]int{}
	var twice, unknown, wrong []string
	for _, a := range applied {
		seen[a.EventID]++
		if seen[a.EventID] == 2 {
			twice = append(twice, a.EventID)
		}
		c, ok := want[a.EventID]
		switch {
		case !ok:
			unknown = append(unknown, a.EventID)
		case c.Agg != a.Agg || c.Seq != a.Seq:
			wrong = append(wrong, a.EventID)
		}
	}
	var missing []string
	for _, c := range committed {
		if seen[c.EventID] == 0 {
			missing = append(missing, c.EventID)
		}
	}
	s.check(who+": every committed event applied", "", len(missing) == 0, "%d of %d committed events never applied %s",
		len(missing), len(committed), sample(missing))
	s.check(who+": no event applied twice", "", len(twice) == 0, "%d events applied more than once (%d applications for %d events) %s",
		len(twice), len(applied), len(seen), sample(twice))
	s.check(who+": nothing applied that the outbox did not commit", "", len(unknown) == 0 && len(wrong) == 0,
		"%d unknown events, %d applied with another aggregate or sequence %s", len(unknown), len(wrong), sample(append(unknown, wrong...)))
	// Order: per aggregate, the first application of each event must come
	// in sequence order with no gap.
	next := map[string]int64{}
	var order []string
	first := map[string]bool{}
	for _, a := range applied {
		if first[a.EventID] {
			continue
		}
		first[a.EventID] = true
		if a.Seq != next[a.Agg]+1 && len(order) < maxCounterexamples {
			order = append(order, fmt.Sprintf("%s: %d after %d", a.Agg, a.Seq, next[a.Agg]))
		}
		next[a.Agg] = a.Seq
	}
	s.check(who+": per-aggregate order kept (n+1 after n)", "", len(order) == 0, "%d out-of-order applications %v", len(order), order)
}

func sample(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	if len(ids) > 5 {
		return fmt.Sprintf("%v ...", ids[:5])
	}
	return fmt.Sprint(ids)
}

// quietLogger passes on only errors: the kills make the publishers warn on
// every one, which is the point and not news.
func quietLogger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return slog.New(levelFilter{l.Handler(), slog.LevelError})
}

type levelFilter struct {
	slog.Handler
	min slog.Level
}

func (f levelFilter) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= f.min && f.Handler.Enabled(ctx, l)
}
func (f levelFilter) WithAttrs(a []slog.Attr) slog.Handler {
	return levelFilter{f.Handler.WithAttrs(a), f.min}
}
func (f levelFilter) WithGroup(n string) slog.Handler {
	return levelFilter{f.Handler.WithGroup(n), f.min}
}

// superPool connects to dbname as the container's superuser.
func (e *Embedded) superPool(ctx context.Context, dbname string) (*pgxpool.Pool, error) {
	dsn, err := e.ctr.ConnectionString(ctx, "sslmode=disable", "dbname="+dbname)
	if err != nil {
		return nil, err
	}
	p, err := db.Open(ctx, db.Config{DSN: dsn, AllowInsecureForTests: true, MaxConns: 8})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, p.Close)
	return p, nil
}

// dsn is a connection string for a login of this run.
func (e *Embedded) dsn(user, dbname string) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable&application_name=%s", user, e.pgPassword, e.pgHostPort, dbname, user)
}

// login creates a login role with the run's password, a plain member of
// the given group roles.
func (e *Embedded) login(ctx context.Context, super *pgxpool.Pool, name string, groups ...string) error {
	var stmt string
	q := `SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', $1::text, $2::text)`
	if err := super.QueryRow(ctx, q, name, e.pgPassword).Scan(&stmt); err != nil {
		return err
	}
	if _, err := super.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("create role %s: %w", name, err)
	}
	for _, g := range groups {
		if _, err := super.Exec(ctx, fmt.Sprintf("GRANT %s TO %s", pgx.Identifier{g}.Sanitize(), pgx.Identifier{name}.Sanitize())); err != nil {
			return fmt.Errorf("grant %s to %s: %w", g, name, err)
		}
	}
	return nil
}

func (e *Embedded) openAs(ctx context.Context, user, dbname string, maxConns int32) (*pgxpool.Pool, error) {
	p, err := db.Open(ctx, db.Config{DSN: e.dsn(user, dbname), AllowInsecureForTests: true, MaxConns: maxConns})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, p.Close)
	return p, nil
}

func execAll(ctx context.Context, p *pgxpool.Pool, qs ...string) error {
	for _, q := range qs {
		if _, err := p.Exec(ctx, q); err != nil {
			return fmt.Errorf("%.80s: %w", q, err)
		}
	}
	return nil
}

// startKafka runs a single-node broker for one scenario. Kafka must
// advertise the address the harness reaches it at, which is known only once
// the port is mapped: the entrypoint waits for it. A start is tried up to
// three times (Kafka occasionally exits during start-up on a busy host).
func startKafka(ctx context.Context) (testcontainers.Container, []string, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		kc, err := testcontainers.Run(ctx, KafkaImage,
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
		if err == nil {
			ep, perr := kc.PortEndpoint(ctx, "9093/tcp", "")
			if perr == nil {
				return kc, []string{ep}, nil
			}
			err = perr
		}
		if kc != nil {
			_ = testcontainers.TerminateContainer(kc)
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, nil, fmt.Errorf("start kafka: %w", lastErr)
}

func createTopic(ctx context.Context, brokers []string, topic string, partitions int32) error {
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		return err
	}
	defer cl.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	rt := kmsg.NewCreateTopicsRequestTopic()
	rt.Topic, rt.NumPartitions, rt.ReplicationFactor = topic, partitions, 1
	req.Topics = append(req.Topics, rt)
	req.TimeoutMillis = 30000
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := req.RequestWith(cctx, cl)
	if err != nil {
		return fmt.Errorf("create topic: %w", err)
	}
	if err := kerr.ErrorForCode(resp.Topics[0].ErrorCode); err != nil {
		return fmt.Errorf("create topic: %w", err)
	}
	return nil
}

// readTopic reads every record of topic from the start until nothing new
// arrives for a moment, decoding each envelope.
func readTopic(ctx context.Context, brokers []string, topic string) ([]*eventsv1.Envelope, error) {
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	var out []*eventsv1.Envelope
	start := time.Now()
	for time.Since(start) < 2*time.Minute {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		fs := cl.PollFetches(pctx)
		cancel()
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		for _, fe := range fs.Errors() {
			if !errors.Is(fe.Err, context.DeadlineExceeded) {
				return out, fmt.Errorf("read topic: %w", fe.Err)
			}
		}
		n := 0
		var derr error
		fs.EachRecord(func(r *kgo.Record) {
			n++
			var env eventsv1.Envelope
			if err := proto.Unmarshal(r.Value, &env); err != nil && derr == nil {
				derr = fmt.Errorf("decode envelope at %s/%d@%d: %w", r.Topic, r.Partition, r.Offset, err)
			}
			out = append(out, &env)
		})
		if derr != nil {
			return out, derr
		}
		if n == 0 && (len(out) > 0 || time.Since(start) > 30*time.Second) {
			return out, nil
		}
	}
	return out, errors.New("read topic: still reading after 2 minutes")
}

type p46Env struct {
	e                 *Embedded
	super, prod, cons *pgxpool.Pool
	brokers           []string
	log               *slog.Logger
}

func (p *p46Env) setUp(ctx context.Context) error {
	e := p.e
	for _, g := range []string{"mizan_" + p46Out + "_app", "mizan_" + p46Out + "_publisher", "mizan_" + p46Out + "_auditor",
		"mizan_" + p46In + "_app", "mizan_" + p46In + "_auditor"} {
		if err := execAll(ctx, p.super, "CREATE ROLE "+g+" NOLOGIN"); err != nil {
			return err
		}
	}
	for _, l := range [][]string{
		{p46Out + "_owner"}, {p46Out + "_svc", "mizan_" + p46Out + "_app"}, {p46Out + "_pub", "mizan_" + p46Out + "_publisher"},
		{p46In + "_owner"}, {p46In + "_svc", "mizan_" + p46In + "_app"},
	} {
		if err := e.login(ctx, p.super, l[0], l[1:]...); err != nil {
			return err
		}
	}
	if err := execAll(ctx, p.super,
		"CREATE SCHEMA "+p46Out+" AUTHORIZATION "+p46Out+"_owner",
		"CREATE SCHEMA "+p46In+" AUTHORIZATION "+p46In+"_owner"); err != nil {
		return err
	}
	outOwner, err := e.openAs(ctx, p46Out+"_owner", "postgres", 2)
	if err != nil {
		return err
	}
	inOwner, err := e.openAs(ctx, p46In+"_owner", "postgres", 2)
	if err != nil {
		return err
	}
	ofrag, err := outbox.SQL(p46Out)
	if err != nil {
		return err
	}
	ifrag, err := inbox.SQL(p46In)
	if err != nil {
		return err
	}
	if err := execAll(ctx, outOwner, ofrag, fmt.Sprintf(`CREATE TABLE %[1]s.aggregates (id text PRIMARY KEY, version bigint NOT NULL);
		GRANT SELECT, INSERT, UPDATE ON %[1]s.aggregates TO mizan_%[1]s_app`, p46Out)); err != nil {
		return fmt.Errorf("producer schema: %w", err)
	}
	if err := execAll(ctx, inOwner, ifrag, fmt.Sprintf(`
		CREATE TABLE %[1]s.applied (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		  event_id uuid NOT NULL, agg text NOT NULL, seq bigint NOT NULL);
		CREATE TABLE %[1]s.naive_applied (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		  event_id uuid NOT NULL, agg text NOT NULL, seq bigint NOT NULL);
		GRANT SELECT, INSERT ON %[1]s.applied, %[1]s.naive_applied TO mizan_%[1]s_app`, p46In)); err != nil {
		return fmt.Errorf("consumer schema: %w", err)
	}
	if p.prod, err = e.openAs(ctx, p46Out+"_svc", "postgres", 12); err != nil {
		return err
	}
	if p.cons, err = e.openAs(ctx, p46In+"_svc", "postgres", 8); err != nil {
		return err
	}
	return createTopic(ctx, p.brokers, p46Topic, 4)
}

var p46Ident = db.Identity{Service: "prove", Actor: "system:prove-p46"}

// write changes one test aggregate and records its event, in one
// transaction, as a service does.
func (p *p46Env) write(ctx context.Context, agg string, n int) error {
	return db.WithIdentity(ctx, p.prod, p46Ident, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO `+p46Out+`.aggregates AS a VALUES ($1, 1)
			ON CONFLICT (id) DO UPDATE SET version = a.version + 1`, agg); err != nil {
			return err
		}
		_, err := outbox.Write(ctx, tx, p46Out, outbox.Event{
			Topic: p46Topic, AggregateType: "test_aggregate", AggregateID: agg, Type: "test_aggregate.changed",
			Payload: wrapperspb.String(fmt.Sprintf("%s/%d", agg, n)),
		})
		return err
	})
}

func (p *p46Env) startPublisher(ctx context.Context) (func(), error) {
	pub, err := outbox.New(outbox.Config{
		Schema: p46Out, DSN: p.e.dsn(p46Out+"_pub", "postgres"), AllowInsecureForTests: true,
		Kafka:     []kgo.Opt{kgo.SeedBrokers(p.brokers...)},
		BatchSize: 25, PollInterval: 20 * time.Millisecond, LeaseRetry: 100 * time.Millisecond, DeliveryTimeout: 20 * time.Second,
		Logger: p.log,
	})
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = pub.Run(pctx) }()
	return func() { cancel(); <-done }, nil
}

func (p *p46Env) startConsumer(ctx context.Context) (*inbox.Consumer, func(), error) {
	c, err := inbox.New(inbox.Config{
		Service: "prove", Group: p46Group, Topics: []string{p46Topic}, Schema: p46In, Pool: p.cons,
		Handler: func(ctx context.Context, tx pgx.Tx, ev inbox.Event) error {
			_, err := tx.Exec(ctx, "INSERT INTO "+p46In+".applied (event_id, agg, seq) VALUES ($1, $2, $3)",
				ev.EventID, ev.Envelope.GetAggregateId(), int64(ev.Envelope.GetSequence())) // #nosec G115 -- outbox sequences are small
			return err
		},
		Kafka: []kgo.Opt{kgo.SeedBrokers(p.brokers...), kgo.SessionTimeout(6 * time.Second), kgo.HeartbeatInterval(300 * time.Millisecond),
			kgo.RebalanceTimeout(20 * time.Second), kgo.FetchMaxWait(200 * time.Millisecond)},
		RetryBackoff: 20 * time.Millisecond, Logger: p.log,
	})
	if err != nil {
		return nil, nil, err
	}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(cctx) }()
	return c, func() { cancel(); <-done }, nil
}

func (p *p46Env) committed(ctx context.Context) ([]committedEvent, error) {
	rows, err := p.super.Query(ctx, "SELECT event_id::text, aggregate_id, sequence FROM "+p46Out+".outbox ORDER BY id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (committedEvent, error) {
		var c committedEvent
		err := r.Scan(&c.EventID, &c.Agg, &c.Seq)
		return c, err
	})
}

func (p *p46Env) applied(ctx context.Context, table string) ([]appliedEvent, error) {
	rows, err := p.super.Query(ctx, "SELECT event_id::text, agg, seq FROM "+p46In+"."+table+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (appliedEvent, error) {
		var a appliedEvent
		err := r.Scan(&a.EventID, &a.Agg, &a.Seq)
		return a, err
	})
}

func (p *p46Env) count(ctx context.Context, q string) (int64, error) {
	var n int64
	err := p.super.QueryRow(ctx, q).Scan(&n)
	return n, err
}

// killLeader terminates the database session that holds the publisher
// lease: the leader loses its lease and connection mid-whatever, as when
// its process dies, and a standby takes over.
func (p *p46Env) killLeader(ctx context.Context) (bool, error) {
	var killed bool
	err := p.super.QueryRow(ctx, `SELECT coalesce(bool_or(pg_terminate_backend(pid)), false) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND ((classid::bigint << 32) | objid::bigint) = $1`,
		outbox.LeaseKey(p46Out)).Scan(&killed)
	return killed, err
}

func waitUntil(ctx context.Context, d time.Duration, f func() (bool, error)) error {
	deadline := time.Now().Add(d)
	for {
		ok, err := f()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not reached after %s", d)
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func scenarioPublisherKill(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, "", errors.New("needs the embedded Postgres")
	}
	s.check("producer: a test aggregate (no service on develop writes an outbox yet, P4.3); publisher and inbox are the real packages",
		"", true, "")
	kc, brokers, err := startKafka(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = testcontainers.TerminateContainer(kc) }()
	super, err := e.superPool(ctx, "postgres")
	if err != nil {
		return nil, "", err
	}
	p := &p46Env{e: e, super: super, brokers: brokers, log: quietLogger(e.log)}
	if err := p.setUp(ctx); err != nil {
		return nil, "", err
	}

	// Two publishers (replicas: one leads, one waits) and two consumers in
	// one group.
	var stops []func()
	defer func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}()
	for range 2 {
		stop, err := p.startPublisher(ctx)
		if err != nil {
			return nil, "", err
		}
		stops = append(stops, stop)
	}
	var consumers []*inbox.Consumer
	for range 2 {
		c, stop, err := p.startConsumer(ctx)
		if err != nil {
			return nil, "", err
		}
		consumers = append(consumers, c)
		stops = append(stops, stop)
	}
	dups := func() int64 {
		var n int64
		for _, c := range consumers {
			n += c.Stats().Duplicates
		}
		return n
	}

	// Kill whichever publisher leads, every 200ms, while 8 writers write in
	// rounds. Keep going until at least three kills have landed under load
	// and the consumers have seen a redelivered event: a run with no kill
	// mid-batch proves nothing about redelivery.
	var kills atomic.Int64
	stopKiller := make(chan struct{})
	killerDone := make(chan struct{})
	go func() {
		defer close(killerDone)
		for {
			select {
			case <-stopKiller:
				return
			case <-time.After(200 * time.Millisecond):
			}
			if ok, err := p.killLeader(ctx); err == nil && ok {
				kills.Add(1)
			}
		}
	}()
	rounds := 0
	var werr error
	for ; rounds < 120 && werr == nil && ctx.Err() == nil; rounds++ {
		if rounds >= 6 && kills.Load() >= 3 && dups() > 0 {
			break
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		for w := range p46Writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rnd := rand.New(rand.NewSource(int64(rounds*p46Writers + w))) // #nosec G404 -- test data
				for i := range p46PerRound {
					if err := p.write(ctx, fmt.Sprintf("agg-%d", rnd.Intn(p46Aggregates)), rounds*1000+w*p46PerRound+i); err != nil {
						mu.Lock()
						werr = err
						mu.Unlock()
						return
					}
				}
			}()
		}
		wg.Wait()
		sleepCtx(ctx, 50*time.Millisecond)
	}
	sleepCtx(ctx, time.Second) // keep killing a little after the writes
	close(stopKiller)
	<-killerDone
	if werr != nil {
		return nil, "", fmt.Errorf("write: %w", werr)
	}

	committed, err := p.committed(ctx)
	if err != nil {
		return nil, "", err
	}
	if err := waitUntil(ctx, 90*time.Second, func() (bool, error) {
		n, err := p.count(ctx, "SELECT count(*) FROM "+p46Out+".outbox WHERE published_at IS NULL")
		return n == 0, err
	}); err != nil {
		s.check("the outbox drained after the kills", "", false, "%v", err)
	}
	if err := waitUntil(ctx, 120*time.Second, func() (bool, error) {
		n, err := p.count(ctx, "SELECT count(DISTINCT event_id) FROM "+p46In+".applied")
		return n >= int64(len(committed)), err
	}); err != nil {
		s.check("the consumers caught up", "", false, "%v", err)
	}
	sleepCtx(ctx, 2*time.Second) // anything still in flight lands now, so a late double-apply is seen

	inKafka, err := readTopic(ctx, brokers, p46Topic)
	if err != nil {
		return nil, "", err
	}
	distinct := map[string]bool{}
	for _, env := range inKafka {
		distinct[env.GetEventId()] = true
	}
	var missing []string
	for _, c := range committed {
		if !distinct[c.EventID] {
			missing = append(missing, c.EventID)
		}
	}
	s.check("the publisher's leader was killed repeatedly under load", "", kills.Load() >= 3,
		"%d leader kills over %d rounds of writes (%d events)", kills.Load(), rounds, len(committed))
	s.check("every committed event reached Kafka at least once (I8)", "I8", len(missing) == 0,
		"%d of %d committed events not in the topic %s", len(missing), len(committed), sample(missing))
	s.check("the kills caused redelivery (duplicates in Kafka)", "", len(inKafka) > len(distinct),
		"%d records for %d distinct events", len(inKafka), len(distinct))
	var st inbox.Stats
	for _, c := range consumers {
		x := c.Stats()
		st.Applied += x.Applied
		st.Duplicates += x.Duplicates
		st.DeadLettered += x.DeadLettered
		st.Gaps += x.Gaps
	}
	s.check("the inbox skipped redelivered events and dead-lettered none", "", st.Duplicates > 0 && st.DeadLettered == 0,
		"applied %d, duplicates skipped %d, gap records held %d, dead-lettered %d", st.Applied, st.Duplicates, st.Gaps, st.DeadLettered)
	applied, err := p.applied(ctx, "applied")
	if err != nil {
		return nil, "", err
	}
	checkAppliedOnce(s, "inbox consumer", committed, applied)
	// The events describe the committed changes: each aggregate's version
	// is its number of events.
	var mismatched int64
	if err := super.QueryRow(ctx, `SELECT count(*) FROM `+p46Out+`.aggregates a
		WHERE a.version <> (SELECT max(sequence) FROM `+p46Out+`.outbox o WHERE o.aggregate_id = a.id)`).Scan(&mismatched); err != nil {
		return nil, "", err
	}
	s.check("each aggregate's last version equals its last event's sequence", "", mismatched == 0, "%d aggregates differ", mismatched)

	// Negative control: a consumer without the inbox applies every record
	// it reads. Over the same topic, the effectively-once check must fail.
	if err := p.naiveApply(ctx, inKafka); err != nil {
		return nil, "", err
	}
	naive, err := p.applied(ctx, "naive_applied")
	if err != nil {
		return nil, "", err
	}
	ctl := control("a consumer without dedupe applies every record of the same topic; the applied-exactly-once check must fail",
		func(cs *sc) { checkAppliedOnce(cs, "naive consumer", committed, naive) })
	return ctl, "", nil
}

// naiveApply applies every record, as a consumer without an inbox would.
func (p *p46Env) naiveApply(ctx context.Context, recs []*eventsv1.Envelope) error {
	return db.WithIdentity(ctx, p.cons, db.Identity{Service: "prove", Actor: "system:prove-naive"}, func(tx pgx.Tx) error {
		for _, env := range recs {
			id, err := uuid.Parse(env.GetEventId())
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO "+p46In+".naive_applied (event_id, agg, seq) VALUES ($1, $2, $3)",
				id, env.GetAggregateId(), int64(env.GetSequence())); err != nil { // #nosec G115 -- small
				return err
			}
		}
		return nil
	})
}
