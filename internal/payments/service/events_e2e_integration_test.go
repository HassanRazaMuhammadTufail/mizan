package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	amlstore "github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/cardstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel/oteltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestPaymentsToAMLEndToEnd: five internal transfers made through the
// payments gRPC API, each just under the 10,000 AED reporting threshold and
// all to one customer, are published by payments' outbox publisher to
// payments.events.v1, ingested by the real AML inbox consumer and
// evaluated by the real AML engine, which raises one structuring alert on
// the receiving customer with the five credits as evidence. Each payment's
// trace runs from the payments server span through the outbox row, the
// publisher's producer span and Kafka into the AML consumer span, under
// one trace id (in-memory exporter, docs/design/tracing.md). Delivering
// the topic again changes nothing.
func TestPaymentsToAMLEndToEnd(t *testing.T) {
	tp, exp := oteltest.New("payments")
	amlTP := otel.NewWithExporter("aml", exp)
	e := newEnvTraced(t, tp)
	adb := amltest.New(t)
	brokers := cardstest.StartKafka(t)
	cardstest.CreateTopic(t, brokers, store.Topic)
	ctx := context.Background()

	// Payments' publisher, as cmd/payments runs it.
	pub, err := outbox.New(outbox.Config{Schema: store.Schema, DSN: e.pdb.Publisher, AllowInsecureForTests: true,
		Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...)}, PollInterval: 20 * time.Millisecond,
		LeaseRetry: 100 * time.Millisecond, TracerProvider: tp.TracerProvider()})
	if err != nil {
		t.Fatal(err)
	}
	run := func(f func(context.Context) error) {
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = f(rctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	run(pub.Run)

	// AML, as cmd/aml runs it: the inbox consumer and the engine.
	ast, err := amlstore.New(adb.App)
	if err != nil {
		t.Fatal(err)
	}
	cons, err := inbox.New(inbox.Config{Service: "aml", Group: consumer.DefaultGroup, Topics: []string{consumer.DefaultTopic},
		Schema: amlstore.Schema, Pool: adb.App, Actor: "system:aml-consumer",
		Handler: consumer.Handler(ast, consumer.DefaultGroup), TracerProvider: amlTP.TracerProvider(),
		Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...), kgo.SessionTimeout(6 * time.Second),
			kgo.HeartbeatInterval(300 * time.Millisecond), kgo.FetchMaxWait(200 * time.Millisecond)},
		RetryBackoff: 20 * time.Millisecond, Logger: e.svc.log})
	if err != nil {
		t.Fatal(err)
	}
	run(cons.Run)
	lag, err := consumer.NewLag(consumer.DefaultGroup, []string{consumer.DefaultTopic}, kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lag.Close)
	eng, err := engine.New(engine.Options{Store: ast, Rules: rules.DefaultConfig(),
		Identity: db.Identity{Service: "aml", Actor: "system:aml-engine"}, Batch: 100,
		Interval: 50 * time.Millisecond, Quiet: time.Second, Lag: lag, Logger: e.svc.log})
	if err != nil {
		t.Fatal(err)
	}
	run(eng.Run)

	// Five payers, one receiver: 9,000.00 to 9,800.00 AED each, inside the
	// rule's band [8,000, 10,000).
	receiver, receiverAcct := e.customer(t, true, 0)
	serverSpanOf := map[string]trace.SpanContext{} // payment id -> its server span
	var pids []string
	for i := 0; i < 5; i++ {
		payer, payerAcct := e.customer(t, true, 10_000_00)
		before := len(exp.GetSpans())
		r, err := e.client.CreateInternalTransfer(asCustomer(payer),
			transferReq(fmt.Sprintf("structuring-%d", i), payer, payerAcct, receiverAcct, int64(9_000_00+i*200_00)))
		if err != nil {
			t.Fatal(err)
		}
		pid := r.GetPayment().GetId()
		pids = append(pids, pid)
		var found bool
		for deadline := time.Now().Add(5 * time.Second); !found && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			for _, s := range exp.GetSpans()[before:] {
				if s.SpanKind == trace.SpanKindServer && s.Name == "mizan.payments.v1.PaymentService/CreateInternalTransfer" {
					serverSpanOf[pid], found = s.SpanContext, true
				}
			}
		}
		if !found {
			t.Fatalf("no server span for payment %s", pid)
		}
	}

	// Each payment's one event, with the trace of its server span.
	eventOf := map[string]string{} // event id -> payment id
	for _, pid := range pids {
		var evID, tp string
		var n int
		if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*), min(event_id::text), min(traceparent) FROM payments.outbox
			WHERE aggregate_id = $1`, pid).Scan(&n, &evID, &tp); err != nil {
			t.Fatal(err)
		}
		sc := serverSpanOf[pid]
		if n != 1 || tp != fmt.Sprintf("00-%s-%s-01", sc.TraceID(), sc.SpanID()) {
			t.Fatalf("payment %s: %d outbox rows, traceparent %q; want one under its server span", pid, n, tp)
		}
		eventOf[evID] = pid
	}

	// AML ingests them and raises the structuring alert.
	who := db.Identity{Service: "aml", Actor: "user:test"}
	var alerts []amlstore.Alert
	waitFor(t, 3*time.Minute, "AML to raise a structuring alert", func() (bool, string) {
		alerts, err = ast.ListAlerts(ctx, who, amlstore.Filter{Rule: rules.RuleStructuring}, amlstore.PageKey{}, 100)
		if err != nil {
			return false, err.Error()
		}
		return len(alerts) > 0 && len(alerts[0].EvidenceIds) == 5, fmt.Sprintf("%d alerts", len(alerts))
	})
	a := alerts[0]
	if len(alerts) != 1 || a.CustomerID != receiver.String() || a.Status != amlstore.StatusOpen {
		t.Fatalf("alerts %+v", alerts)
	}
	want := map[string]bool{}
	for _, pid := range pids {
		want[pid+":in"] = true
	}
	for _, ev := range a.EvidenceIds {
		if !want[ev] {
			t.Fatalf("evidence %v, want the five credits %v", a.EvidenceIds, want)
		}
	}
	var movements, pending int
	if err := adb.Reader.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE state <> 'evaluated') FROM aml.movements`).
		Scan(&movements, &pending); err != nil {
		t.Fatal(err)
	}
	if movements != 10 || pending != 0 {
		t.Fatalf("AML has %d movements (%d not evaluated); want 10, all evaluated", movements, pending)
	}

	// One trace per payment: server span -> producer span -> AML consumer
	// span (remote child of the producer span) -> the handler's work.
	waitFor(t, 30*time.Second, "the AML consumer spans to end", func() (bool, string) {
		n := len(consumerSpans(exp.GetSpans(), eventOf))
		return n == 5, fmt.Sprintf("%d consumer spans", n)
	})
	spans := exp.GetSpans()
	for evID, s := range consumerSpans(spans, eventOf) {
		pid := eventOf[evID]
		server := serverSpanOf[pid]
		var send *tracetest.SpanStub
		for i := range spans {
			if spans[i].SpanKind == trace.SpanKindProducer && spans[i].SpanContext.SpanID() == s.Parent.SpanID() {
				send = &spans[i]
			}
		}
		switch {
		case send == nil:
			t.Fatalf("payment %s: the consumer span's parent is no producer span", pid)
		case send.SpanContext.TraceID() != server.TraceID() || send.Parent.SpanID() != server.SpanID():
			t.Fatalf("payment %s: the producer span is not the server span's child", pid)
		case s.SpanContext.TraceID() != server.TraceID() || !s.Parent.IsRemote():
			t.Fatalf("payment %s: the AML consumer span is not in the payment's trace", pid)
		}
	}

	// Delivering the topic again (a publisher restart re-sending, say)
	// stores nothing twice and raises nothing new.
	var recs []*kgo.Record
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(store.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); len(recs) < 5 && time.Now().Before(deadline); {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		cl.PollFetches(pctx).EachRecord(func(r *kgo.Record) {
			recs = append(recs, &kgo.Record{Topic: r.Topic, Key: r.Key, Value: r.Value, Headers: r.Headers})
		})
		cancel()
	}
	cl.Close()
	if len(recs) != 5 {
		t.Fatalf("read back %d records, want 5", len(recs))
	}
	pcl, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	if err := pcl.ProduceSync(ctx, recs...).FirstErr(); err != nil {
		t.Fatal(err)
	}
	pcl.Close()
	waitFor(t, time.Minute, "the redelivered events to be seen as duplicates", func() (bool, string) {
		s := cons.Stats()
		return s.Duplicates >= 5, fmt.Sprintf("duplicates %d", s.Duplicates)
	})
	time.Sleep(2 * time.Second) // past the engine's quiet period
	var nAlerts, nMovements int
	if err := adb.Reader.QueryRow(ctx, `SELECT (SELECT count(*) FROM aml.alerts), (SELECT count(*) FROM aml.movements)`).
		Scan(&nAlerts, &nMovements); err != nil {
		t.Fatal(err)
	}
	if nAlerts != 1 || nMovements != 10 {
		t.Fatalf("redelivery changed AML: %d alerts, %d movements", nAlerts, nMovements)
	}
	var unsent int
	if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.outbox WHERE published_at IS NULL`).Scan(&unsent); err != nil ||
		unsent != 0 {
		t.Fatalf("%d outbox rows unpublished (%v)", unsent, err)
	}
}

// consumerSpans is the AML consumer span of each of the events, by event id.
func consumerSpans(spans tracetest.SpanStubs, events map[string]string) map[string]tracetest.SpanStub {
	out := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		if s.SpanKind != trace.SpanKindConsumer {
			continue
		}
		for _, a := range s.Attributes {
			if a.Key == "messaging.message.id" {
				if _, ok := events[a.Value.AsString()]; ok {
					out[a.Value.AsString()] = s
				}
			}
		}
	}
	return out
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		var ok bool
		if ok, last = cond(); ok {
			return
		}
	}
	t.Fatalf("timed out waiting for %s: %s", what, last)
}
