package cardstest

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
)

// KafkaImage is the compose Kafka version, in its GraalVM native build.
const KafkaImage = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"

// StartKafka runs one plaintext broker for a test, as the outbox and inbox
// tests do, and returns its address.
func StartKafka(t testing.TB) []string {
	t.Helper()
	ctx := context.Background()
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
