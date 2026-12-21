package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"strings"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/trace"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
)

// publisherConfig is the outbox publisher's configuration
// (docs/design/events.md). With neither OUTBOX_DATABASE_URL nor
// KAFKA_BROKERS set, publishing is off: events still commit to the outbox
// with every change and wait there, unpublished, until a publisher runs.
// Nothing is dropped.
type publisherConfig struct {
	DSN        string // a login in mizan_<schema>_publisher (secret)
	Brokers    []string
	ServerName string
}

func (p publisherConfig) enabled() bool { return p.DSN != "" }

// loadPublisherConfig reads OUTBOX_DATABASE_URL(_FILE), KAFKA_BROKERS and
// KAFKA_SERVER_NAME. Setting only one of the first two is an error.
func loadPublisherConfig(l *config.Loader, lookup func(string) (string, bool)) (publisherConfig, error) {
	set := func(name string) bool { v, ok := lookup(name); return ok && v != "" }
	var c publisherConfig
	dsnSet := set("OUTBOX_DATABASE_URL") || set("OUTBOX_DATABASE_URL_FILE")
	brokers, _ := lookup("KAFKA_BROKERS")
	for _, b := range strings.Split(brokers, ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.Brokers = append(c.Brokers, b)
		}
	}
	switch {
	case dsnSet && len(c.Brokers) > 0:
		c.DSN = l.Secret("OUTBOX_DATABASE_URL")
		c.ServerName = l.Optional("KAFKA_SERVER_NAME", "kafka")
	case dsnSet || len(c.Brokers) > 0:
		return c, errors.New("OUTBOX_DATABASE_URL and KAFKA_BROKERS go together: set both to publish events, or neither")
	}
	return c, nil
}

// startPublisher runs the outbox publisher of schema until ctx ends, in
// every replica: one holds the lease and publishes, the others wait. Kafka
// is reached over mutual TLS 1.3 with the service's certificate (the
// principal the topic ACLs name), or in plaintext when insecure (tests). It
// returns a channel closed when the publisher has stopped.
func startPublisher(ctx context.Context, schema string, pc publisherConfig, files mtls.Files, insecure bool,
	tp trace.TracerProvider, log *slog.Logger,
) (<-chan struct{}, error) {
	done := make(chan struct{})
	if !pc.enabled() {
		log.Warn("outbox publishing is off (OUTBOX_DATABASE_URL and KAFKA_BROKERS not set): events accumulate in the outbox until a publisher runs",
			"schema", schema)
		close(done)
		return done, nil
	}
	opts := []kgo.Opt{kgo.SeedBrokers(pc.Brokers...)}
	if !insecure {
		tcfg, err := mtls.ClientConfig(files, pc.ServerName)
		if err != nil {
			return nil, err
		}
		tcfg.MinVersion = tls.VersionTLS13
		opts = append(opts, kgo.DialTLSConfig(tcfg))
	}
	pub, err := outbox.New(outbox.Config{Schema: schema, DSN: pc.DSN, AllowInsecureForTests: insecure, Kafka: opts, Logger: log, TracerProvider: tp})
	if err != nil {
		return nil, err
	}
	log.Info("outbox publisher started", "schema", schema, "brokers", pc.Brokers)
	go func() {
		defer close(done)
		if err := pub.Run(ctx); err != nil {
			log.Error("outbox publisher stopped", "err", err)
		}
	}()
	return done, nil
}
