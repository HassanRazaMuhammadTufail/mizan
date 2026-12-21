package cardstest

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/kafkatest"
)

// KafkaImage is the compose Kafka version, in its GraalVM native build.
const KafkaImage = kafkatest.Image

// StartKafka runs one plaintext broker for a test, as the outbox and inbox
// tests do, and returns its address. The start is retried (kafkatest).
func StartKafka(t testing.TB) []string {
	t.Helper()
	return kafkatest.StartT(t)
}

// CreateTopic creates topic with three partitions.
func CreateTopic(t testing.TB, brokers []string, topic string) {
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

// Consume reads topic from the start until it holds want distinct events.
func Consume(t testing.TB, brokers []string, topic string, want int) []*eventsv1.Envelope {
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
