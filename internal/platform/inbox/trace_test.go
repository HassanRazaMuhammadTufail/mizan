package inbox_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// TestTraceFollowsEventThroughKafka: a request span writes an event with
// outbox.Write (no trace fields set by the caller); the publisher sends it
// under a producer span that is the request span's child; the inbox
// consumer's span is the producer span's child (and links to it), and the
// handler runs under the consumer span. An envelope without trace context,
// as producers that predate tracing write, is still applied, under a new
// trace.
func TestTraceFollowsEventThroughKafka(t *testing.T) {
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
	e := newEnv(t, 1)

	exp := tracetest.NewInMemoryExporter()
	producer, consumer := otel.NewWithExporter("payments", exp), otel.NewWithExporter("aml", exp)

	p, err := outbox.New(outbox.Config{
		Schema: ob, DSN: dsn(ob+"_pub", pw), AllowInsecureForTests: true,
		Kafka: []kgo.Opt{kgo.SeedBrokers(infra.brokers...)}, PollInterval: 20 * time.Millisecond,
		TracerProvider: producer.TracerProvider(),
	})
	if err != nil {
		t.Fatal(err)
	}
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = p.Run(pctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	g := group(e, "trace")
	var handlerSpans sync.Map // aggregate id -> trace.SpanContext seen by the handler
	base := e.handler(g, 0)
	e.start(t, g, 0, func(c *inbox.Config) {
		c.TracerProvider = consumer.TracerProvider()
		c.Handler = func(ctx context.Context, tx pgx.Tx, ev inbox.Event) error {
			handlerSpans.Store(ev.Envelope.GetAggregateId(), trace.SpanContextFromContext(ctx))
			return base(ctx, tx, ev)
		}
	}, nil)

	// The request: a span, and an event written in its transaction.
	rctx, req := producer.TracerProvider().Tracer("test").Start(ctx, "Transfer")
	err = db.WithIdentity(rctx, obApp, db.Identity{Service: "payments", Actor: "user:1"}, func(tx pgx.Tx) error {
		_, err := outbox.Write(rctx, tx, ob, outbox.Event{
			Topic: e.topic, AggregateType: "account", AggregateID: "acc-traced",
			Type: "account.changed", Payload: wrapperspb.String("traced"),
		})
		return err
	})
	req.End()
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := infra.super.QueryRow(ctx, "SELECT traceparent FROM "+ob+".outbox").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("00-%s-%s-01", req.SpanContext().TraceID(), req.SpanContext().SpanID()); stored != want {
		t.Fatalf("outbox row traceparent %q, want %q", stored, want)
	}
	produce(t, e.topic, ev("legacy", 1, "untraced"))

	processSpans := func() (out []tracetest.SpanStub) {
		for _, s := range exp.GetSpans() {
			if s.SpanKind == trace.SpanKindConsumer {
				out = append(out, s)
			}
		}
		return out
	}
	eventually(t, 60*time.Second, "both events applied and their spans ended", func() bool {
		return len(e.applied(t, g)) == 2 && len(processSpans()) == 2
	})

	var send tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.SpanKind == trace.SpanKindProducer {
			send = s
		}
	}
	if send.Name != "send "+e.topic {
		t.Fatalf("no producer span; spans: %d", len(exp.GetSpans()))
	}
	if send.SpanContext.TraceID() != req.SpanContext().TraceID() || send.Parent.SpanID() != req.SpanContext().SpanID() {
		t.Fatal("producer span is not the request span's child")
	}
	for _, s := range processSpans() {
		hc, _ := handlerSpans.Load(aggOf(t, s))
		if hc == nil || hc.(trace.SpanContext).SpanID() != s.SpanContext.SpanID() {
			t.Fatalf("handler did not run under the consumer span %s", s.Name)
		}
		if !hasAttr(s, otel.AttrOutcome, "applied") || !hasAttr(s, "messaging.destination.name", e.topic) {
			t.Fatalf("consumer span attributes %v", s.Attributes)
		}
		switch aggOf(t, s) {
		case "acc-traced":
			if s.SpanContext.TraceID() != req.SpanContext().TraceID() || s.Parent.SpanID() != send.SpanContext.SpanID() || !s.Parent.IsRemote() {
				t.Fatal("consumer span is not the producer span's remote child")
			}
			if len(s.Links) != 1 || s.Links[0].SpanContext.SpanID() != send.SpanContext.SpanID() {
				t.Fatalf("consumer span links %v", s.Links)
			}
		case "legacy":
			if s.Parent.IsValid() || len(s.Links) != 0 || s.SpanContext.TraceID() == req.SpanContext().TraceID() {
				t.Fatal("untraced envelope did not start a new trace")
			}
		}
		if strings.Contains(fmt.Sprint(s.Attributes), "untraced") || strings.Contains(fmt.Sprint(s.Attributes), "\"traced\"") {
			t.Fatal("payload text in span attributes")
		}
	}
}

// aggOf finds which event a consumer span processed, from the event id it
// carries.
func aggOf(t *testing.T, s tracetest.SpanStub) string {
	t.Helper()
	for _, a := range s.Attributes {
		if a.Key == "messaging.message.id" {
			if a.Value.AsString() == eventID("legacy", 1).String() {
				return "legacy"
			}
			return "acc-traced"
		}
	}
	t.Fatalf("consumer span without an event id: %v", s.Attributes)
	return ""
}

func hasAttr(s tracetest.SpanStub, key, val string) bool {
	for _, a := range s.Attributes {
		if string(a.Key) == key && a.Value.String() == val {
			return true
		}
	}
	return false
}
