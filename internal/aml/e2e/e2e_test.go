package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

const topic = "payments.events.v1"

// syncBuffer collects every log line the service writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// feed is the synthetic population as payments would publish it.
type feed struct {
	ds      *synth.Dataset
	records []*kgo.Record
	envs    []*eventsv1.Envelope
	names   []string // every name in the dataset, which must appear nowhere
}

// ref is how the feed names the other side: a Mizan account by its id, an
// account elsewhere by an opaque hash (the producer's keyed hash in real
// life), never by IBAN.
func newFeed(t *testing.T) *feed {
	t.Helper()
	ds, err := synth.Generate(synth.Config{Seed: 11, Customers: 120, Days: 60})
	if err != nil {
		t.Fatal(err)
	}
	f := &feed{ds: ds}
	acctByIBAN := map[string]string{}
	for _, a := range ds.Accounts {
		acctByIBAN[a.IBAN] = a.ID
	}
	payeeAt := map[string]time.Time{}
	for _, p := range ds.Payees {
		at, _ := time.Parse(time.RFC3339, p.CreatedAt)
		payeeAt[p.ID] = at
		f.names = append(f.names, p.Name)
	}
	for _, c := range ds.Customers {
		f.names = append(f.names, c.FullName)
	}
	other := func(iban string) *eventsv1.PaymentParty {
		if iban == "" {
			return &eventsv1.PaymentParty{}
		}
		if id, ok := acctByIBAN[iban]; ok {
			return &eventsv1.PaymentParty{AccountId: id}
		}
		h := sha256.Sum256([]byte("feed-key|" + iban))
		return &eventsv1.PaymentParty{ExternalRef: "ext-" + hex.EncodeToString(h[:8])}
	}
	for _, tx := range ds.Transactions {
		if tx.CounterpartyName != "" {
			f.names = append(f.names, tx.CounterpartyName)
		}
		at, err := time.Parse(time.RFC3339, tx.Timestamp)
		if err != nil {
			t.Fatal(err)
		}
		p := &eventsv1.PaymentSettled{PaymentId: tx.ID, AmountMinor: tx.AmountMinor, Currency: tx.Currency,
			SettledAt: timestamppb.New(at), Channel: eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER}
		switch tx.Channel {
		case "wps":
			p.Channel = eventsv1.PaymentChannel_PAYMENT_CHANNEL_PAYROLL
		case "card":
			p.Channel = eventsv1.PaymentChannel_PAYMENT_CHANNEL_CARD
		}
		own := &eventsv1.PaymentParty{CustomerId: tx.CustomerID, AccountId: tx.AccountID}
		if tx.Direction == "out" {
			p.Debtor, p.Creditor = own, other(tx.CounterpartyIBAN)
			if tx.PayeeID != "" {
				p.PayeeId, p.PayeeCreatedAt = tx.PayeeID, timestamppb.New(payeeAt[tx.PayeeID])
			}
		} else {
			p.Debtor, p.Creditor = other(tx.CounterpartyIBAN), own
		}
		f.add(t, p, 1)
	}
	return f
}

func (f *feed) add(t *testing.T, p *eventsv1.PaymentSettled, seq uint64) {
	t.Helper()
	payload, err := anypb.New(p)
	if err != nil {
		t.Fatal(err)
	}
	env := &eventsv1.Envelope{EventId: uuid.Must(uuid.NewV7()).String(), AggregateType: "payment",
		AggregateId: p.GetPaymentId(), Sequence: seq, EventType: consumer.EventPaymentSettled,
		OccurredAt: p.GetSettledAt(), Producer: "payments", SchemaVersion: 1, Payload: payload}
	v, err := proto.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	f.envs = append(f.envs, env)
	f.records = append(f.records, &kgo.Record{Topic: topic, Key: []byte(p.GetPaymentId()), Value: v})
}

// expected runs the rules directly over the same movements, in the order
// the engine evaluates them.
func (f *feed) expected(t *testing.T) []rules.Alert {
	t.Helper()
	var ms []store.Movement
	for _, env := range f.envs {
		m, err := consumer.Movements(env)
		if err != nil {
			t.Fatal(err)
		}
		ms = append(ms, m...)
	}
	sort.Slice(ms, func(i, j int) bool {
		if !ms[i].OccurredAt.Equal(ms[j].OccurredAt) {
			return ms[i].OccurredAt.Before(ms[j].OccurredAt)
		}
		return ms[i].ID < ms[j].ID
	})
	evs := make([]rules.Event, len(ms))
	for i, m := range ms {
		evs[i] = engine.Event(m)
	}
	alerts, _, err := rules.Run(rules.DefaultConfig(), evs)
	if err != nil {
		t.Fatal(err)
	}
	return alerts
}

type running struct {
	stop func()
	done chan struct{}
}

func start(run func(ctx context.Context) error) *running {
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{done: make(chan struct{})}
	go func() { _ = run(ctx); close(r.done) }()
	r.stop = func() { cancel(); <-r.done }
	return r
}

func count(t *testing.T, p *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestEndToEnd: synthetic payments through Kafka become exactly the alerts
// the rules raise over the same stream; an engine
// restarted mid-stream rebuilds itself; redelivery and replays add nothing;
// late movements are kept but not evaluated; staff review through gRPC;
// and no name reaches the database or the logs.
func TestEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	d := amltest.New(t)
	brokers := startKafka(t)
	createTopic(t, brokers, topic, 3)
	ctx := context.Background()

	logs := &syncBuffer{}
	log := logging.New(logs, "aml", slog.LevelDebug)
	t.Cleanup(func() {
		if t.Failed() {
			l := logs.String()
			t.Logf("last service log lines:\n%s", l[max(0, len(l)-4000):])
		}
	})
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	lag, err := consumer.NewLag(consumer.DefaultGroup, []string{topic}, kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	defer lag.Close()
	newEngine := func(batch int) *engine.Engine {
		e, err := engine.New(engine.Options{Store: st, Rules: rules.DefaultConfig(),
			Identity: db.Identity{Service: "aml", Actor: "system:aml-engine"}, Batch: batch,
			Interval: 50 * time.Millisecond, Quiet: time.Second, Lag: lag, Logger: log})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	cons, err := inbox.New(inbox.Config{Service: "aml", Group: consumer.DefaultGroup, Topics: []string{topic},
		Schema: store.Schema, Pool: d.App, Actor: "system:aml-consumer", Handler: consumer.Handler(st, consumer.DefaultGroup),
		Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...), kgo.SessionTimeout(6 * time.Second),
			kgo.HeartbeatInterval(300 * time.Millisecond), kgo.FetchMaxWait(200 * time.Millisecond)},
		RetryBackoff: 20 * time.Millisecond, Logger: log})
	if err != nil {
		t.Fatal(err)
	}

	f := newFeed(t)
	want := f.expected(t)
	t.Logf("%d payments, %d expected alerts", len(f.records), len(want))
	produce(t, brokers, f.records)

	cr := start(cons.Run)
	defer cr.stop()
	// A first engine with small batches, stopped part-way: its successor
	// starts with empty memory and must rebuild it by replay.
	e1 := newEngine(100)
	r1 := start(e1.Run)
	eventually(t, "the first engine to evaluate a third of the stream", 5*time.Minute, func() (bool, string) {
		n := count(t, d.Reader, "SELECT evaluated FROM aml.engine_cursor")
		return n > len(f.records)/3, fmt.Sprintf("evaluated %d", n)
	})
	r1.stop()
	e2 := newEngine(500)
	r2 := start(e2.Run)
	defer func() { r2.stop() }()
	settledAll := func() (bool, string) {
		applied := count(t, d.Auditor, "SELECT count(*) FROM aml.inbox")
		pending := count(t, d.Reader, "SELECT count(*) FROM aml.movements WHERE state = 'pending'")
		return applied == len(f.records) && pending == 0, fmt.Sprintf("applied %d of %d, pending %d", applied, len(f.records), pending)
	}
	eventually(t, "every payment to be applied and evaluated", 5*time.Minute, settledAll)
	if e2.Stats().Rebuilds == 0 || e2.Stats().Replayed == 0 {
		t.Fatalf("the second engine did not rebuild by replay: %+v", e2.Stats())
	}
	if n := count(t, d.Reader, "SELECT count(*) FROM aml.movements WHERE state = 'late'"); n != 0 {
		t.Fatalf("%d movements arrived late in a time-ordered feed", n)
	}
	// Everything is applied, so the group has caught up on every partition.
	eventually(t, "the group's lag to reach zero", time.Minute, func() (bool, string) {
		l, err := lag.Lag(ctx)
		if err != nil {
			return false, err.Error()
		}
		var sum int64
		for _, n := range l {
			sum += n
		}
		return len(l) == 3 && sum == 0, fmt.Sprintf("lag %v", l)
	})

	// The stored alerts are exactly what the rules raise over the stream.
	got := map[string]store.Alert{}
	rows, err := st.ListAlerts(ctx, db.Identity{Service: "aml", Actor: "user:test"}, store.Filter{}, store.PageKey{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range rows {
		got[a.ID] = a
	}
	if len(got) != len(want) {
		t.Fatalf("stored %d alerts, the rules raise %d", len(got), len(want))
	}
	for _, w := range want {
		g, ok := got[w.ID]
		if !ok {
			t.Fatalf("alert %s missing", w.ID)
		}
		if int(g.Version) != w.Version || strings.Join(g.EvidenceIds, ",") != strings.Join(w.EventIDs, ",") ||
			strings.Join(g.CustomerIds, ",") != strings.Join(w.Customers, ",") || g.Reason != w.Reason ||
			!g.WindowStart.Equal(w.Start) || !g.WindowEnd.Equal(w.End) || g.Status != store.StatusOpen {
			t.Fatalf("alert %s differs:\n got %+v\nwant %+v", w.ID, g, w)
		}
	}
	history := count(t, d.Reader, "SELECT count(*) FROM aml.alert_history")

	// Redelivery: the whole feed again, same event ids. Nothing changes.
	again := f.records
	produce(t, brokers, again)
	eventually(t, "the redelivered records to be read", 3*time.Minute, func() (bool, string) {
		s := cons.Stats()
		return s.Duplicates >= int64(len(again)), fmt.Sprintf("duplicates %d", s.Duplicates)
	})
	time.Sleep(2 * time.Second) // past the engine's quiet period
	if n := count(t, d.Reader, "SELECT count(*) FROM aml.alerts"); n != len(want) {
		t.Fatalf("redelivery changed the alert count: %d", n)
	}
	if n := count(t, d.Reader, "SELECT count(*) FROM aml.alert_history"); n != history {
		t.Fatalf("redelivery wrote history: %d -> %d", history, n)
	}
	if n := count(t, d.Reader, "SELECT count(*) FROM aml.movements"); n != count(t, d.Reader, "SELECT evaluated FROM aml.engine_cursor") {
		t.Fatalf("movements and the cursor disagree")
	}

	// A late payment (behind the cursor) is kept but not evaluated.
	late := &eventsv1.PaymentSettled{PaymentId: "late-1", Channel: eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER,
		AmountMinor: 900000, Currency: "AED", SettledAt: timestamppb.New(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)),
		Debtor:   &eventsv1.PaymentParty{ExternalRef: "ext-late"},
		Creditor: &eventsv1.PaymentParty{CustomerId: f.ds.Customers[0].ID, AccountId: f.ds.Accounts[0].ID}}
	lf := &feed{}
	lf.add(t, late, 1)
	produce(t, brokers, lf.records)
	eventually(t, "the late payment to be marked late", time.Minute, func() (bool, string) {
		n := count(t, d.Reader, "SELECT count(*) FROM aml.movements WHERE state = 'late'")
		return n == 1, fmt.Sprintf("late %d", n)
	})
	if e2.Stats().Late != 1 || count(t, d.Reader, "SELECT count(*) FROM aml.alert_history") != history {
		t.Fatalf("the late movement was evaluated: %+v", e2.Stats())
	}

	reviewThroughGRPC(t, st, log, want)

	// No name anywhere: every AML table, and every log line.
	var dump strings.Builder
	for _, tbl := range []string{"movements", "alerts", "alert_history", "audit_log", "inbox", "inbox_dead_letter",
		"partition_progress", "engine_cursor"} {
		var s *string
		if err := d.Super.QueryRow(ctx, "SELECT string_agg(row_to_json(x)::text, E'\\n') FROM aml."+tbl+" x").Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s != nil {
			dump.WriteString(*s)
		}
	}
	all, lines := dump.String(), logs.String()
	if len(all) == 0 || len(lines) == 0 {
		t.Fatal("nothing to search")
	}
	for _, n := range f.names {
		if strings.Contains(all, n) {
			t.Fatalf("a dataset name is stored in the AML database")
		}
		if strings.Contains(lines, n) {
			t.Fatalf("a dataset name is in the logs")
		}
	}
	if dl := count(t, d.Auditor, "SELECT count(*) FROM aml.inbox_dead_letter"); dl != 0 {
		t.Fatalf("%d dead letters", dl)
	}
}

// reviewThroughGRPC drives the staff API over a real connection: listing
// and paging, the status transitions and their refusals, and the policy.
func reviewThroughGRPC(t *testing.T, st *store.Store, log *slog.Logger, want []rules.Alert) {
	t.Helper()
	svc, err := service.New(st, service.MetadataIdentity{}, log)
	if err != nil {
		t.Fatal(err)
	}
	srv := service.NewGRPCServer(svc, service.ServerOptions{Policy: service.AmlPolicy(), Caller: service.MetadataService, Logger: log})
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Server.Stop()
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	c := amlv1.NewAmlServiceClient(conn)
	as := func(svc, actor string) context.Context {
		return metadata.AppendToOutgoingContext(context.Background(), service.ServiceHeader, svc, service.ActorHeader, actor)
	}
	staff := as(service.Console, "user:analyst-1")
	wantErr := func(err error, code codes.Code, reason amlv1.ErrorReason) {
		t.Helper()
		if status.Code(err) != code || service.Reason(err) != service.ReasonName(reason) {
			t.Fatalf("got %v, want %s %s", err, code, service.ReasonName(reason))
		}
	}

	// Paging returns every alert once.
	seen := map[string]bool{}
	req := &amlv1.ListAlertsRequest{PageSize: 3}
	for {
		resp, err := c.ListAlerts(staff, req)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range resp.GetAlerts() {
			if seen[a.GetAlertId()] {
				t.Fatalf("%s listed twice", a.GetAlertId())
			}
			seen[a.GetAlertId()] = true
		}
		if resp.GetNextPageToken() == "" {
			break
		}
		req.PageToken = resp.GetNextPageToken()
	}
	if len(seen) != len(want) {
		t.Fatalf("paged %d alerts, want %d", len(seen), len(want))
	}

	if len(want) < 2 {
		t.Fatal("need two alerts to review")
	}
	a1, a2 := want[0].ID, want[1].ID
	got, err := c.GetAlert(staff, &amlv1.GetAlertRequest{AlertId: a1})
	if err != nil || got.GetAlert().GetStatus() != amlv1.AlertStatus_ALERT_STATUS_OPEN || len(got.GetHistory()) == 0 ||
		got.GetHistory()[0].GetKind() != amlv1.AlertEventKind_ALERT_EVENT_KIND_RAISED {
		t.Fatalf("get: %v %v", got, err)
	}
	_, err = c.GetAlert(staff, &amlv1.GetAlertRequest{AlertId: "velocity:nobody:p0:in"})
	wantErr(err, codes.NotFound, amlv1.ErrorReason_ERROR_REASON_ALERT_NOT_FOUND)

	as1, err := c.AssignAlert(staff, &amlv1.AssignAlertRequest{AlertId: a1})
	if err != nil || as1.GetAlert().GetAssignedTo() != "user:analyst-1" ||
		as1.GetAlert().GetStatus() != amlv1.AlertStatus_ALERT_STATUS_UNDER_REVIEW {
		t.Fatalf("assign: %v %v", as1, err)
	}
	_, err = c.CloseAlert(staff, &amlv1.CloseAlertRequest{AlertId: a1})
	wantErr(err, codes.InvalidArgument, amlv1.ErrorReason_ERROR_REASON_INVALID_REQUEST)
	cl, err := c.CloseAlert(staff, &amlv1.CloseAlertRequest{AlertId: a1, Reason: amlv1.CloseReason_CLOSE_REASON_FALSE_POSITIVE})
	if err != nil || cl.GetAlert().GetStatus() != amlv1.AlertStatus_ALERT_STATUS_CLOSED_NO_ACTION ||
		cl.GetAlert().GetCloseReason() != amlv1.CloseReason_CLOSE_REASON_FALSE_POSITIVE {
		t.Fatalf("close: %v %v", cl, err)
	}
	_, err = c.EscalateAlert(staff, &amlv1.EscalateAlertRequest{AlertId: a1})
	wantErr(err, codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_ALERT_STATUS)
	es, err := c.EscalateAlert(staff, &amlv1.EscalateAlertRequest{AlertId: a2})
	if err != nil || es.GetAlert().GetStatus() != amlv1.AlertStatus_ALERT_STATUS_ESCALATED {
		t.Fatalf("escalate: %v %v", es, err)
	}
	_, err = c.AssignAlert(staff, &amlv1.AssignAlertRequest{AlertId: a2, Assignee: "user:analyst-2"})
	wantErr(err, codes.FailedPrecondition, amlv1.ErrorReason_ERROR_REASON_ALERT_STATUS)
	_, err = c.AssignAlert(staff, &amlv1.AssignAlertRequest{AlertId: a1, Assignee: "customer:c1"})
	wantErr(err, codes.InvalidArgument, amlv1.ErrorReason_ERROR_REASON_INVALID_REQUEST)

	// Who may call: the console for staff, nobody else.
	_, err = c.ListAlerts(as("api", "customer:"+want[0].CustomerID), &amlv1.ListAlertsRequest{})
	wantErr(err, codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED)
	_, err = c.GetAlert(as("payments", "system:payments"), &amlv1.GetAlertRequest{AlertId: a1})
	wantErr(err, codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED)
	_, err = c.GetAlert(as(service.Console, "customer:"+want[0].CustomerID), &amlv1.GetAlertRequest{AlertId: a1})
	wantErr(err, codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_STAFF_ONLY)
	_, err = c.CloseAlert(as(service.Console, "system:job"), &amlv1.CloseAlertRequest{AlertId: a2, Reason: amlv1.CloseReason_CLOSE_REASON_DUPLICATE})
	wantErr(err, codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_STAFF_ONLY)
	_, err = c.ListAlerts(metadata.AppendToOutgoingContext(context.Background(), service.ServiceHeader, service.Console), &amlv1.ListAlertsRequest{})
	wantErr(err, codes.Unauthenticated, amlv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING)
}
