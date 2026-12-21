package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// outboxRow is one ledger outbox row as the superuser reads it.
type outboxRow struct {
	eventID, aggType, aggID, evType, producer string
	seq                                       int64
	payload                                   *anypb.Any
}

func outboxRows(t *testing.T, root *pgxpool.Pool, where string, args ...any) []outboxRow {
	t.Helper()
	rs, err := root.Query(context.Background(), `SELECT event_id::text, aggregate_type, aggregate_id, event_type, producer,
		sequence, payload_type, payload FROM ledger.outbox WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []outboxRow
	for rs.Next() {
		var r outboxRow
		var typ string
		var body []byte
		if err := rs.Scan(&r.eventID, &r.aggType, &r.aggID, &r.evType, &r.producer, &r.seq, &typ, &body); err != nil {
			t.Fatal(err)
		}
		r.payload = &anypb.Any{TypeUrl: typ, Value: body}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func unpack[T proto.Message](t *testing.T, a *anypb.Any, m T) T {
	t.Helper()
	if err := a.UnmarshalTo(m); err != nil {
		t.Fatalf("payload %s: %v", a.GetTypeUrl(), err)
	}
	return m
}

func openPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	p, err := db.Open(context.Background(), db.Config{DSN: dsn, AllowInsecureForTests: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// TestOutbox checks that every ledger change writes its event in its own
// transaction (none on rollback, exactly one on commit), what each event
// carries, and that the publisher delivers them to Kafka as envelopes.
func TestOutbox(t *testing.T) {
	env := newStoreEnv(t)
	s, ctx := env.store, context.Background()
	root, app := openPool(t, env.root), openPool(t, env.app)
	settle := settlement(t, s)
	a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
	b := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
	credit(t, s, a, settle, 10_000)

	t.Run("a posting writes exactly one TransactionPosted", func(t *testing.T) {
		p := txn(sqlcgen.LedgerTxnKindPosted, "transfer", "ob-transfer-"+uuid.NewString())
		p.ExternalRef = pgText("pay-1")
		p.Description = pgText("rent for the flat")
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: p, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 1_000), leg(b, sqlcgen.LedgerEntrySideCredit, 1_000),
		}}); err != nil {
			t.Fatal(err)
		}
		rows := outboxRows(t, root, "aggregate_id = $1", p.ID.String())
		if len(rows) != 1 || rows[0].evType != store.TypeTransactionPosted || rows[0].aggType != "transaction" ||
			rows[0].seq != 1 || rows[0].producer != "payments" {
			t.Fatalf("rows = %+v", rows)
		}
		ev := unpack(t, rows[0].payload, &eventsv1.TransactionPosted{})
		if ev.GetTransactionId() != p.ID.String() || ev.GetCode() != "transfer" || ev.GetExternalRef() != "pay-1" ||
			ev.GetInitiatedService() != "payments" || len(ev.GetEntries()) != 2 || ev.GetEntries()[0].GetAmountMinor() != 1_000 ||
			ev.GetEntries()[0].GetSide() != eventsv1.LedgerEntrySide_LEDGER_ENTRY_SIDE_DEBIT || ev.GetEffectiveDate() == nil {
			t.Fatalf("payload = %v", ev)
		}
	})

	t.Run("a refused posting writes nothing", func(t *testing.T) {
		p := txn(sqlcgen.LedgerTxnKindPosted, "transfer", "ob-broke-"+uuid.NewString())
		_, err := s.Post(ctx, payments, store.PostParams{Txn: p, Legs: []store.Leg{
			leg(b, sqlcgen.LedgerEntrySideDebit, 1_000_000), leg(a, sqlcgen.LedgerEntrySideCredit, 1_000_000),
		}})
		requireReason(t, err, "INSUFFICIENT_FUNDS")
		if rows := outboxRows(t, root, "aggregate_id = $1", p.ID.String()); len(rows) != 0 {
			t.Fatalf("rolled-back posting left %d outbox rows", len(rows))
		}
	})

	t.Run("a hold's events share its stream: created, then settled", func(t *testing.T) {
		h := txn(sqlcgen.LedgerTxnKindPending, "card_auth", "ob-hold-"+uuid.NewString())
		h.ExpiresAt.Time, h.ExpiresAt.Valid = time.Now().Add(time.Hour), true
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: h, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 500), leg(settle, sqlcgen.LedgerEntrySideCredit, 500),
		}}); err != nil {
			t.Fatal(err)
		}
		st := txn(sqlcgen.LedgerTxnKindPostPending, "card_auth", "ob-settle-"+uuid.NewString())
		st.PendingID = pgUUID(h.ID)
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: st, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 300), leg(settle, sqlcgen.LedgerEntrySideCredit, 300),
		}}); err != nil {
			t.Fatal(err)
		}
		rows := outboxRows(t, root, "aggregate_type = 'hold' AND aggregate_id = $1", h.ID.String())
		if len(rows) != 2 || rows[0].evType != store.TypeHoldCreated || rows[0].seq != 1 ||
			rows[1].evType != store.TypeHoldSettled || rows[1].seq != 2 {
			t.Fatalf("rows = %+v", rows)
		}
		if c := unpack(t, rows[0].payload, &eventsv1.HoldCreated{}); c.GetExpiresAt() == nil || len(c.GetEntries()) != 2 {
			t.Fatalf("created = %v", c)
		}
		if se := unpack(t, rows[1].payload, &eventsv1.HoldSettled{}); se.GetTransactionId() != st.ID.String() ||
			se.GetEntries()[0].GetAmountMinor() != 300 {
			t.Fatalf("settled = %v", se)
		}
	})

	t.Run("an expired hold's void writes HoldVoided, reason expired", func(t *testing.T) {
		h := txn(sqlcgen.LedgerTxnKindPending, "card_auth", "ob-exp-"+uuid.NewString())
		h.ExpiresAt.Time, h.ExpiresAt.Valid = time.Now().Add(time.Hour), true
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: h, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 100), leg(settle, sqlcgen.LedgerEntrySideCredit, 100),
		}}); err != nil {
			t.Fatal(err)
		}
		// Move the ledger clock past the expiry (ledger.test_clock, owner only).
		if _, err := root.Exec(ctx, `INSERT INTO ledger.test_clock (at) VALUES (now() + interval '2 hours')`); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = root.Exec(ctx, `DELETE FROM ledger.test_clock`) }()
		var n int
		if err := db.WithIdentity(ctx, app, db.Identity{Service: "ledger", Actor: "system:hold-expiry"}, func(tx pgx.Tx) (err error) {
			n, err = store.ExpireHolds(ctx, tx, 100)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if n < 1 {
			t.Fatalf("expired %d holds", n)
		}
		rows := outboxRows(t, root, "aggregate_type = 'hold' AND aggregate_id = $1", h.ID.String())
		if len(rows) != 2 || rows[1].evType != store.TypeHoldVoided || rows[1].seq != 2 || rows[1].producer != "ledger" {
			t.Fatalf("rows = %+v", rows)
		}
		if v := unpack(t, rows[1].payload, &eventsv1.HoldVoided{}); v.GetReason() != eventsv1.HoldVoidReason_HOLD_VOID_REASON_EXPIRED ||
			v.GetCode() != "hold_expiry" {
			t.Fatalf("voided = %v", v)
		}
	})

	t.Run("a product posting also writes its contract event", func(t *testing.T) {
		product := db.Identity{Service: "product", Actor: "system:product-engine"}
		contract := uuid.New()
		expense, err := s.GetAccountByCode(ctx, payments, "expense:profit:AED")
		if err != nil {
			t.Fatal(err)
		}
		payable := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		for _, part := range []string{"accrual:2027-01-05", "payout:2027-01"} {
			p := txn(sqlcgen.LedgerTxnKindPosted, "profit_accrual", "wakala_savings:"+contract.String()+":"+part)
			p.ExternalRef = pgText(contract.String())
			if _, err := s.Post(ctx, product, store.PostParams{Txn: p, Legs: []store.Leg{
				leg(expense, sqlcgen.LedgerEntrySideDebit, 42), leg(payable, sqlcgen.LedgerEntrySideCredit, 42),
			}}); err != nil {
				t.Fatal(err)
			}
			if rows := outboxRows(t, root, "aggregate_id = $1", p.ID.String()); len(rows) != 1 {
				t.Fatalf("%s: %d TransactionPosted rows", part, len(rows))
			}
		}
		rows := outboxRows(t, root, "aggregate_type = 'contract' AND aggregate_id = $1", contract.String())
		if len(rows) != 2 || rows[0].evType != "contract.accrual_posted" || rows[1].evType != "contract.profit_distributed" ||
			rows[0].seq != 1 || rows[1].seq != 2 {
			t.Fatalf("rows = %+v", rows)
		}
		acc := unpack(t, rows[0].payload, &eventsv1.ProfitAccrualPosted{})
		if acc.GetKind() != eventsv1.AccrualKind_ACCRUAL_KIND_DAILY || acc.GetPeriod() != "2027-01-05" || acc.GetAmountMinor() != 42 ||
			acc.GetProductCode() != "wakala_savings" || acc.GetCurrency() != "AED" {
			t.Fatalf("accrual = %v", acc)
		}
		if d := unpack(t, rows[1].payload, &eventsv1.ProfitDistributed{}); d.GetPeriod() != "2027-01" || d.GetAmountMinor() != 42 {
			t.Fatalf("distributed = %v", d)
		}
	})

	t.Run("closing a day: rolled back leaves no event, committed leaves one", func(t *testing.T) {
		day, err := s.GetBusinessDay(ctx, payments, nil)
		if err != nil {
			t.Fatal(err)
		}
		eod := db.Identity{Service: "ledger", Actor: "system:day-close"}
		errRollback := errors.New("roll back")
		err = db.WithIdentity(ctx, app, eod, func(tx pgx.Tx) error {
			closed, err := store.CloseBusinessDate(ctx, tx, day.BusinessDate)
			if err != nil || !closed {
				return fmt.Errorf("close (closed=%v): %w", closed, err)
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			t.Fatal(err)
		}
		if rows := outboxRows(t, root, "aggregate_type = 'business_day'"); len(rows) != 0 {
			t.Fatalf("rolled-back close left %d outbox rows", len(rows))
		}
		if closed, err := s.CloseBusinessDay(ctx, eod, day.BusinessDate); err != nil || !closed {
			t.Fatalf("close: %v %v", closed, err)
		}
		// Closing it again closes nothing and writes nothing.
		if closed, err := s.CloseBusinessDay(ctx, eod, day.BusinessDate); err != nil || closed {
			t.Fatalf("close again: %v %v", closed, err)
		}
		rows := outboxRows(t, root, "aggregate_type = 'business_day'")
		if len(rows) != 1 || rows[0].evType != store.TypeBusinessDayClosed || rows[0].aggID != "ledger" {
			t.Fatalf("rows = %+v", rows)
		}
		ev := unpack(t, rows[0].payload, &eventsv1.BusinessDayClosed{})
		y, m, d := day.BusinessDate.Date()
		if bd := ev.GetBusinessDate(); bd.GetYear() != int32(y) || bd.GetMonth() != int32(m) || bd.GetDay() != int32(d) || //nolint:gosec // small
			ev.GetClosedByService() != "ledger" {
			t.Fatalf("closed = %v", ev)
		}
	})

	t.Run("the publisher delivers every event to Kafka as an envelope", func(t *testing.T) {
		brokers := startKafka(t)
		createTopic(t, brokers, store.Topic)
		want := outboxRows(t, root, "true")
		pub, err := outbox.New(outbox.Config{Schema: store.Schema, DSN: env.pub, AllowInsecureForTests: true,
			Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...)}, LeaseRetry: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		pctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- pub.Run(pctx) }()
		got := consume(t, brokers, store.Topic, len(want))
		stop()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		byID := map[string]*eventsv1.Envelope{}
		for _, e := range got {
			byID[e.GetEventId()] = e
		}
		for _, r := range want {
			e := byID[r.eventID]
			if e == nil {
				t.Fatalf("event %s (%s) not delivered", r.eventID, r.evType)
			}
			if e.GetAggregateId() != r.aggID || e.GetEventType() != r.evType || int64(e.GetSequence()) != r.seq || //nolint:gosec // small
				e.GetProducer() != r.producer || e.GetPayload().GetTypeUrl() != r.payload.GetTypeUrl() {
				t.Fatalf("envelope %v, row %+v", e, r)
			}
		}
		if n := outboxRows(t, root, "published_at IS NULL"); len(n) != 0 {
			t.Fatalf("%d rows left unpublished", len(n))
		}
	})
}

// Kafka, as the outbox and inbox tests run it: the compose version in its
// GraalVM native build, one broker, plaintext.
const kafkaImage = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"

func startKafka(t *testing.T) []string {
	t.Helper()
	ctx := context.Background()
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
		t.Cleanup(func() { _ = testcontainers.TerminateContainer(kc) })
	}
	if err != nil {
		t.Fatalf("start kafka: %v", err)
	}
	ep, err := kc.PortEndpoint(ctx, "9093/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	return []string{ep}
}

func createTopic(t *testing.T, brokers []string, topic string) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	rt := kmsg.NewCreateTopicsRequestTopic()
	rt.Topic, rt.NumPartitions, rt.ReplicationFactor = topic, 3, 1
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

// consume reads topic from the start until it holds want distinct events.
func consume(t *testing.T, brokers []string, topic string, want int) []*eventsv1.Envelope {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	var out []*eventsv1.Envelope
	seen := map[string]bool{}
	deadline := time.Now().Add(90 * time.Second)
	for len(seen) < want && time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		fs := cl.PollFetches(pctx)
		cancel()
		fs.EachRecord(func(r *kgo.Record) {
			var e eventsv1.Envelope
			if err := proto.Unmarshal(r.Value, &e); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if string(r.Key) != e.GetAggregateId() {
				t.Fatalf("record key %q, aggregate %q", r.Key, e.GetAggregateId())
			}
			seen[e.GetEventId()] = true
			out = append(out, &e)
		})
	}
	if len(seen) < want {
		t.Fatalf("consumed %d of %d events", len(seen), want)
	}
	return out
}

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }
