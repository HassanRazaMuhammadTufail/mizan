package inbox_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// Broker-down tests (phase 4): the outbox decouples the service's writes
// from Kafka. The broker is paused (docker pause: the process is frozen, its
// port stays mapped and its log intact, so a resume continues on the same
// address and nothing has to be re-advertised; a stop/start would remap the
// port and make the broker unreachable at the address the clients know).
// Connections stay open but unanswered, so every client sees timeouts, the
// failure mode that needs back-off, rather than an instant refusal.

const (
	downBatch       = 20
	downDelivery    = 3 * time.Second // publisher's DeliveryTimeout
	downLeaseRetry  = 300 * time.Millisecond
	downAggregates  = 6
	downRecoverWait = 60 * time.Second
)

// pauseKafka freezes the broker and returns the resume function (idempotent;
// also run at cleanup so a failed test cannot leave the shared broker frozen).
func pauseKafka(t *testing.T) (resume func()) {
	t.Helper()
	cli, err := testcontainers.NewDockerClientWithOpts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	id := infra.kafka.GetContainerID()
	if _, err := cli.ContainerPause(context.Background(), id, client.ContainerPauseOptions{}); err != nil {
		t.Fatalf("pause kafka: %v", err)
	}
	var once sync.Once
	resume = func() {
		once.Do(func() {
			if _, err := cli.ContainerUnpause(context.Background(), id, client.ContainerUnpauseOptions{}); err != nil {
				t.Errorf("unpause kafka: %v", err)
			}
			_ = cli.Close()
		})
	}
	t.Cleanup(resume)
	return resume
}

// syncBuf is a log sink safe for concurrent use.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// downEnv is a producing service (outbox schema ob) plus a consuming one
// (e, with the topic and the applied table).
type downEnv struct {
	ob     string
	obApp  *pgxpool.Pool
	e      *env
	nWrite atomic.Int64
}

func newDownEnv(t *testing.T) *downEnv {
	t.Helper()
	needInfra(t)
	ob := fmt.Sprintf("ob%d", seq.Add(1))
	exec(t, infra.super,
		fmt.Sprintf("CREATE ROLE mizan_%s_app NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE mizan_%s_publisher NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE mizan_%s_auditor NOLOGIN", ob),
		fmt.Sprintf("CREATE ROLE %s_owner LOGIN PASSWORD '%s'", ob, pw),
		fmt.Sprintf("CREATE ROLE %s_svc LOGIN PASSWORD '%s' IN ROLE mizan_%s_app", ob, pw, ob),
		fmt.Sprintf("CREATE ROLE %s_pub LOGIN PASSWORD '%s' IN ROLE mizan_%s_publisher", ob, pw, ob),
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s_owner", ob, ob),
	)
	frag, err := outbox.SQL(ob)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, open(t, ob+"_owner"), frag)
	return &downEnv{ob: ob, obApp: open(t, ob+"_svc"), e: newEnv(t, 4)}
}

// write commits one event for a random aggregate; it must never fail or
// stall because of the broker.
func (d *downEnv) write(ctx context.Context, rnd *rand.Rand) error {
	n := d.nWrite.Add(1)
	return db.WithIdentity(ctx, d.obApp, db.Identity{Service: "payments", Actor: "system:broker-down"}, func(tx pgx.Tx) error {
		_, err := outbox.Write(ctx, tx, d.ob, outbox.Event{
			Topic: d.e.topic, AggregateType: "account", AggregateID: fmt.Sprintf("acc-%d", rnd.Intn(downAggregates)),
			Type: "account.changed", Payload: wrapperspb.String(fmt.Sprintf("e%d", n)),
		})
		return err
	})
}

func (d *downEnv) writeN(t *testing.T, n int) {
	t.Helper()
	rnd := rand.New(rand.NewSource(1)) // #nosec G404 -- test data
	for i := 0; i < n; i++ {
		if err := d.write(context.Background(), rnd); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
}

func (d *downEnv) publisher(t *testing.T, logs *syncBuf) (p *outbox.Publisher, exited <-chan struct{}) {
	t.Helper()
	p, err := outbox.New(outbox.Config{
		Schema: d.ob, DSN: dsn(d.ob+"_pub", pw), AllowInsecureForTests: true,
		Kafka: []kgo.Opt{kgo.SeedBrokers(infra.brokers...),
			kgo.ProduceRequestTimeout(2 * time.Second), kgo.RequestTimeoutOverhead(time.Second)},
		BatchSize: downBatch, PollInterval: 20 * time.Millisecond, LeaseRetry: downLeaseRetry, DeliveryTimeout: downDelivery,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return p, done
}

func (d *downEnv) count(t *testing.T, where string) int {
	t.Helper()
	return d.e.count(t, "SELECT count(*) FROM "+d.ob+".outbox WHERE "+where)
}

// wantSeqs is each aggregate's highest sequence in the outbox.
func (d *downEnv) wantSeqs(t *testing.T) map[string]int64 {
	t.Helper()
	rows, err := infra.super.Query(context.Background(), "SELECT aggregate_id, max(sequence) FROM "+d.ob+".outbox GROUP BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]int64{}
	for rows.Next() {
		var a string
		var n int64
		if err := rows.Scan(&a, &n); err != nil {
			t.Fatal(err)
		}
		want[a] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return want
}

// drained waits until the publisher has marked everything and reports its
// lag as zero, and returns how long that took.
func (d *downEnv) drained(t *testing.T, p *outbox.Publisher, bound time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	eventually(t, bound, "outbox drained and publisher lag 0", func() bool {
		return d.count(t, "published_at IS NULL") == 0 && p.Stats().LagRows == 0
	})
	return time.Since(start)
}

// TestBrokerDownOutageKeepsWritingThenDeliversAll: events flow, the broker
// freezes for longer than every producer timeout while writes continue, then
// it resumes. Writes never fail or stall, the publisher backs off, nothing is
// marked that was not acknowledged, and afterwards every event is applied
// once, in order per aggregate, with the publisher's lag back to 0.
func TestBrokerDownOutageKeepsWritingThenDeliversAll(t *testing.T) {
	d := newDownEnv(t)
	var logs syncBuf
	p, _ := d.publisher(t, &logs)
	g := group(d.e, "down")
	c := d.e.start(t, g, 0, nil, nil)

	d.writeN(t, 60)
	eventually(t, 30*time.Second, "first events applied", func() bool { return len(d.e.applied(t, g)) == 60 })

	resume := pauseKafka(t)
	pausedAt := time.Now()

	// Writers keep going through the outage; every write must succeed
	// quickly.
	stopW := make(chan struct{})
	var wg sync.WaitGroup
	var maxWrite atomic.Int64
	werr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		rnd := rand.New(rand.NewSource(2)) // #nosec G404 -- test data
		for {
			select {
			case <-stopW:
				return
			case <-time.After(40 * time.Millisecond):
			}
			s := time.Now()
			if err := d.write(context.Background(), rnd); err != nil {
				werr <- err
				return
			}
			if el := int64(time.Since(s)); el > maxWrite.Load() {
				maxWrite.Store(el)
			}
		}
	}()

	// Let the batch that was in flight at the freeze fail or finish, then
	// measure the outage window.
	time.Sleep(downDelivery + 3*time.Second)
	s1 := p.Stats()
	pub1 := d.count(t, "published_at IS NOT NULL")
	// The lag gauge refreshes once per round, and a failed round takes up to
	// the delivery timeout plus a request timeout: 12s always holds one.
	time.Sleep(12 * time.Second)
	s2 := p.Stats()
	pub2 := d.count(t, "published_at IS NOT NULL")
	outage := time.Since(pausedAt)

	select {
	case err := <-werr:
		t.Fatalf("a write failed during the outage: %v", err)
	default:
	}
	unpub := d.count(t, "published_at IS NULL")
	t.Logf("outage %s: published %d->%d, errors %d->%d, lag rows %d->%d, unpublished %d, slowest write %s",
		outage.Round(time.Second), s1.Published, s2.Published, s1.Errors, s2.Errors, s1.LagRows, s2.LagRows, unpub, time.Duration(maxWrite.Load()))
	if s2.Published != s1.Published || pub2 != pub1 || int64(pub2) != s2.Published {
		t.Fatalf("rows marked published during the outage: stat %d->%d, db %d->%d", s1.Published, s2.Published, pub1, pub2)
	}
	if int64(pub2) != 60 {
		t.Fatalf("published rows = %d, want the 60 acknowledged before the freeze", pub2)
	}
	if s2.LagRows <= s1.LagRows || unpub < 100 {
		t.Fatalf("backlog did not accumulate: lag rows %d->%d, unpublished %d", s1.LagRows, s2.LagRows, unpub)
	}
	if time.Duration(maxWrite.Load()) > 3*time.Second {
		t.Fatalf("a write took %s during the outage; the outbox must decouple writes from Kafka", time.Duration(maxWrite.Load()))
	}
	if !p.Leading() {
		t.Fatal("publisher gave up its lease because of the broker")
	}
	// Bounded retries: a failed round waits for the delivery timeout and the
	// back-off, and counts at most one error per record of the batch. A busy
	// loop would count orders of magnitude more.
	maxRounds := int64(outage/(downDelivery+downLeaseRetry)) + 2
	if s2.Errors < 1 {
		t.Fatalf("publisher counted no errors during the outage")
	}
	if s2.Errors > maxRounds*downBatch {
		t.Fatalf("errors = %d over %s, want at most %d (%d rounds of %d): retrying too fast", s2.Errors, outage.Round(time.Second), maxRounds*downBatch, maxRounds, downBatch)
	}

	resume()
	close(stopW)
	wg.Wait()
	select {
	case err := <-werr:
		t.Fatalf("a write failed: %v", err)
	default:
	}
	took := d.drained(t, p, 40*time.Second)
	total := int(d.nWrite.Load())
	eventually(t, downRecoverWait, "every event applied", func() bool { return len(d.e.applied(t, g)) >= total })
	time.Sleep(time.Second)
	exactlyOnceInOrder(t, d.e.applied(t, g), d.wantSeqs(t))
	sc := c.c.Stats()
	t.Logf("recovered: %d events, drained in %s, lag rows %d, applied %d, duplicates dropped %d, publisher errors %d",
		total, took.Round(100*time.Millisecond), p.Stats().LagRows, sc.Applied, sc.Duplicates, p.Stats().Errors)
	if sc.DeadLettered != 0 {
		t.Fatalf("dead-lettered %d", sc.DeadLettered)
	}
	if st := p.Stats(); st.Published != int64(total) {
		t.Fatalf("published %d, want %d", st.Published, total)
	}
}

// TestBrokerDownAtPublisherStartup: the publisher starts while the broker is
// unreachable. It keeps running, logs, retries with back-off and marks
// nothing; when the broker returns it delivers everything.
func TestBrokerDownAtPublisherStartup(t *testing.T) {
	d := newDownEnv(t)
	resume := pauseKafka(t)
	d.writeN(t, 50) // the service works without a broker
	var logs syncBuf
	p, exited := d.publisher(t, &logs)

	eventually(t, 30*time.Second, "publisher to report a failed round", func() bool { return p.Stats().Errors > 0 })
	time.Sleep(6 * time.Second)
	select {
	case <-exited:
		t.Fatal("publisher exited while the broker was down")
	default:
	}
	st := p.Stats()
	t.Logf("start-up outage: leading %v, published %d, errors %d, lag rows %d", st.Leading, st.Published, st.Errors, st.LagRows)
	if !st.Leading || st.Published != 0 || st.LagRows != 50 || d.count(t, "published_at IS NOT NULL") != 0 {
		t.Fatalf("stats during start-up outage: %+v", st)
	}
	if limit := int64(8*time.Second/(downDelivery+downLeaseRetry)+2) * downBatch; st.Errors > limit {
		t.Fatalf("errors = %d, want at most %d: retrying too fast", st.Errors, limit)
	}
	if out := logs.String(); !bytes.Contains([]byte(out), []byte("outbox batch partly failed; resending")) {
		t.Fatalf("publisher did not log the failure; log:\n%s", out)
	}

	resume()
	took := d.drained(t, p, 40*time.Second)
	g := group(d.e, "downstart")
	d.e.start(t, g, 0, nil, nil)
	eventually(t, downRecoverWait, "every event applied", func() bool { return len(d.e.applied(t, g)) >= 50 })
	time.Sleep(time.Second)
	exactlyOnceInOrder(t, d.e.applied(t, g), d.wantSeqs(t))
	t.Logf("start-up outage recovered: drained in %s", took.Round(100*time.Millisecond))
}
