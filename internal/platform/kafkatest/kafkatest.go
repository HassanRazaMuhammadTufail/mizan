// Package kafkatest starts the one-node Kafka broker the integration tests
// run against. It is imported only by tests.
//
// The broker sometimes exits during start-up on a busy CI runner ("started
// hook: container exited with code 1"). The image's launch script runs a
// separate setup program (it writes the config and formats the storage)
// before the broker; when that program fails, or is killed under memory
// pressure, the script turns the failure into exit code 1. A start is
// therefore tried up to three times, each failure carries the end of the
// container's log so that the next one can be diagnosed, and the broker's
// heap is capped well inside the container's memory limit. Only the start
// is retried: a test that fails after the broker is up fails as before.
package kafkatest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Image is the compose Kafka version, in its GraalVM native build, which
// starts in seconds and needs a fraction of the JVM's memory.
const Image = "apache/kafka-native:4.1.1@sha256:b8faca36f5385f90e46861ea0b2f532ebed86e9b2868b717c75a67f6fda0c7ce"

const (
	attempts    = 3
	memoryLimit = 640 << 20  // the container's limit
	heap        = "-Xmx256m" // the broker's heap, well inside the limit
	logTail     = 4096       // bytes of the container log kept in an error
)

// Start runs the broker and returns it with the address the caller reaches
// it at. logf, if not nil, reports each failed attempt. The caller
// terminates the container.
func Start(ctx context.Context, logf func(format string, args ...any)) (testcontainers.Container, []string, error) {
	var errs []error
	for attempt := 1; attempt <= attempts; attempt++ {
		kc, brokers, err := try(ctx)
		if err == nil {
			return kc, brokers, nil
		}
		err = fmt.Errorf("attempt %d: %w", attempt, err)
		if logf != nil {
			logf("kafka start failed: %v", err)
		}
		errs = append(errs, err)
		if ctx.Err() != nil || attempt == attempts {
			break
		}
		select {
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		case <-ctx.Done():
		}
	}
	return nil, nil, fmt.Errorf("start kafka: %w", errors.Join(errs...))
}

// StartT is Start for a test: it fails the test if the broker does not
// start, and terminates the broker when the test ends.
func StartT(t testing.TB) []string {
	t.Helper()
	kc, brokers, err := Start(context.Background(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(kc) })
	return brokers
}

// try is one start. Kafka must advertise the address the test reaches it
// at, which is known only once the port is mapped: the entrypoint waits for
// it. A failed start's container is removed after its log is read.
func try(ctx context.Context) (testcontainers.Container, []string, error) {
	kc, err := testcontainers.Run(ctx, Image,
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
			"KAFKA_OPTS":                                     heap,
		}),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) { hc.Memory = memoryLimit }),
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
	var brokers []string
	if err == nil {
		var ep string
		if ep, err = kc.PortEndpoint(ctx, "9093/tcp", ""); err == nil {
			brokers = []string{ep}
			err = ping(ctx, brokers)
		}
	}
	if err != nil {
		if kc != nil {
			err = fmt.Errorf("%w\n--- kafka log (end) ---\n%s", err, Tail(ctx, kc))
			_ = testcontainers.TerminateContainer(kc)
		}
		return nil, nil, err
	}
	return kc, brokers, nil
}

// ping checks the broker answers on the advertised address.
func ping(ctx context.Context, brokers []string) error {
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		return err
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		err := cl.Ping(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("broker does not answer: %w", err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Tail returns the end of c's log, for an error message.
func Tail(ctx context.Context, c testcontainers.Container) string {
	rc, err := c.Logs(ctx)
	if err != nil {
		return "(no log: " + err.Error() + ")"
	}
	defer func() { _ = rc.Close() }()
	b, _ := io.ReadAll(io.LimitReader(rc, 4<<20))
	if len(b) > logTail {
		b = b[len(b)-logTail:]
	}
	return string(b)
}
