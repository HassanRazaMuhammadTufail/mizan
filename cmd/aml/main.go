// Command aml runs the AML service: the inbox consumer that stores payment
// movements from Kafka, the rules engine that turns them into alerts, and
// the staff gRPC API on GRPC_ADDR (console only), with the health endpoints
// on HTTP_ADDR. docs/design/aml.md explains the pieces.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "aml" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_aml_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints, default :8080
//	TLS_CERT_FILE        the service's certificate (PEM), for mutual TLS to its
//	                     callers and, as a client, to Kafka
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA every peer's certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" serves gRPC and dials Kafka in plaintext and takes
//	                     the caller's service from x-mizan-service. Tests only.
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	KAFKA_BROKERS        comma-separated seed brokers, host:port (required)
//	KAFKA_SERVER_NAME    the name the broker's certificate must carry, default "kafka"
//	KAFKA_TOPICS         comma-separated topics, default payments.events.v1
//	KAFKA_GROUP          consumer group, default aml.alerts (must start with "aml.")
//	ENGINE_BATCH         movements per engine transaction, default 500
//	ENGINE_INTERVAL      wait when there is nothing to evaluate, default 500ms
//	ENGINE_SLACK         how far behind the slowest partition to evaluate, default 5s
//	ENGINE_QUIET         a partition the group has caught up on stops holding the engine
//	                     back after this long with no new movement, default 2s
//	AML_RULES_FILE       a JSON settings file that overrides the rule thresholds it
//	                     names (rules.LoadConfig, docs/design/aml.md); unset: the
//	                     defaults. A file that is wrong in any way stops the start
//	GOAML_RENTITY_ID     the reporting entity id the FIU assigned, written into exported
//	                     STRs; unset or 0: ExportStr refuses (REPORTING_NOT_CONFIGURED)
//	GOAML_RENTITY_BRANCH optional branch written with it
//	TRACING_ENDPOINT     OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                     docs/design/tracing.md for TRACING_SAMPLE_RATIO and the rest
//	LOG_LEVEL            debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT     default 20s
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Actors the service writes as, for its own (non-staff) work.
const (
	consumerActor = "system:aml-consumer"
	engineActor   = "system:aml-engine"
)

type amlConfig struct {
	GRPCAddr   string
	Reflection bool
	LogLevel   slog.Level
	Insecure   bool
	TLS        mtls.Files

	Brokers         []string
	KafkaServerName string
	Topics          []string
	Group           string

	Tracing otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)

	Batch                  int
	Interval, Slack, Quiet time.Duration

	Entity goaml.Entity

	RulesFile string       // "": the defaults
	Rules     rules.Config // the thresholds in force
}

func loadAmlConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (amlConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := amlConfig{GRPCAddr: l.Optional("GRPC_ADDR", ":9090")}
	var problems []error
	boolean := func(name string) bool {
		v, err := strconv.ParseBool(l.Optional(name, "false"))
		if err != nil {
			problems = append(problems, fmt.Errorf("%s (want true or false)", name))
		}
		return v
	}
	duration := func(name, def string, least time.Duration) time.Duration {
		d, err := time.ParseDuration(l.Optional(name, def))
		if err != nil || d < least {
			problems = append(problems, fmt.Errorf("%s (want a duration of at least %s, such as %s)", name, least, def))
		}
		return d
	}
	list := func(s string) []string {
		var out []string
		for _, v := range strings.Split(s, ",") {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
		return out
	}
	c.Reflection = boolean("GRPC_REFLECTION")
	c.Insecure = boolean("GRPC_INSECURE_FOR_TESTS")
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	c.Brokers = list(l.Required("KAFKA_BROKERS"))
	c.KafkaServerName = l.Optional("KAFKA_SERVER_NAME", "kafka")
	c.Topics = list(l.Optional("KAFKA_TOPICS", consumer.DefaultTopic))
	c.Group = l.Optional("KAFKA_GROUP", consumer.DefaultGroup)
	if !strings.HasPrefix(c.Group, "aml.") || len(c.Group) < 5 {
		problems = append(problems, errors.New("KAFKA_GROUP (must start with \"aml.\": the broker grants groups by service prefix)"))
	}
	if len(c.Topics) == 0 {
		problems = append(problems, errors.New("KAFKA_TOPICS (want at least one topic)"))
	}
	batch, err := strconv.Atoi(l.Optional("ENGINE_BATCH", "500"))
	if err != nil || batch < 1 || batch > 10000 {
		problems = append(problems, errors.New("ENGINE_BATCH (want 1 to 10000)"))
	}
	c.Batch = batch
	c.Interval = duration("ENGINE_INTERVAL", "500ms", 10*time.Millisecond)
	c.Slack = duration("ENGINE_SLACK", "5s", 0)
	c.Quiet = duration("ENGINE_QUIET", "2s", 100*time.Millisecond)
	rid, err := strconv.ParseInt(l.Optional("GOAML_RENTITY_ID", "0"), 10, 64)
	if err != nil || rid < 0 {
		problems = append(problems, errors.New("GOAML_RENTITY_ID (want a non-negative integer)"))
	}
	c.Entity = goaml.Entity{RentityID: rid, RentityBranch: l.Optional("GOAML_RENTITY_BRANCH", "")}

	c.Rules = rules.DefaultConfig()
	if c.RulesFile = l.Optional("AML_RULES_FILE", ""); c.RulesFile != "" {
		if b, err := readFile(c.RulesFile); err != nil {
			problems = append(problems, errors.New("AML_RULES_FILE (unreadable)"))
		} else if c.Rules, err = rules.LoadConfig(bytes.NewReader(b)); err != nil {
			problems = append(problems, fmt.Errorf("AML_RULES_FILE: %w", err))
		}
	}

	tc, terr := otel.LoadConfig(l)
	if terr != nil {
		problems = append(problems, terr)
	}
	c.Tracing = tc

	var errs []error
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	if len(problems) > 0 {
		errs = append(errs, fmt.Errorf("config: invalid: %w", errors.Join(problems...)))
	}
	return c, errors.Join(errs...)
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "aml:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ac, err := loadAmlConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, cfg.Name, ac.Tracing, ac.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, ac.LogLevel))
	slog.SetDefault(log)

	logRules(log, ac)

	opts, identity, err := transport(ac, log)
	if err != nil {
		return err
	}
	kafkaOpts, err := kafkaTransport(ac)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}
	st, err := store.New(pool)
	if err != nil {
		pool.Close()
		return err
	}
	cons, err := inbox.New(inbox.Config{Service: cfg.Name, Group: ac.Group, Topics: ac.Topics, Schema: store.Schema,
		Pool: pool, Actor: consumerActor, Handler: consumer.Handler(st, ac.Group), Kafka: kafkaOpts, Logger: log, TracerProvider: tracing.TracerProvider()})
	if err != nil {
		pool.Close()
		return err
	}
	// The engine tells a slow partition from an idle one by the group's
	// lag on the broker (docs/design/aml.md).
	lag, err := consumer.NewLag(ac.Group, ac.Topics, kafkaOpts...)
	if err != nil {
		pool.Close()
		return err
	}
	eng, err := engine.New(engine.Options{Store: st, Rules: ac.Rules,
		Identity: db.Identity{Service: cfg.Name, Actor: engineActor}, Batch: ac.Batch, Interval: ac.Interval,
		Slack: ac.Slack, Quiet: ac.Quiet, Lag: lag, Logger: log})
	if err != nil {
		lag.Close()
		pool.Close()
		return err
	}
	if ac.Entity.RentityID == 0 {
		log.Warn("GOAML_RENTITY_ID is not set: STRs can be drafted and approved, not exported")
	}
	svc, err := service.New(st, identity, log, service.WithReportingEntity(ac.Entity))
	if err != nil {
		lag.Close()
		pool.Close()
		return err
	}
	opts.Reflection, opts.Logger = ac.Reflection, log
	opts.Extra = tracing.ServerOptions()
	srv := service.NewGRPCServer(svc, opts)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Serve: func(ctx context.Context) error {
			done := make(chan error, 2)
			go func() { done <- cons.Run(ctx) }()
			go func() { done <- eng.Run(ctx) }()
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", ac.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "reflection", ac.Reflection, "mtls", !ac.Insecure,
				"topics", ac.Topics, "group", ac.Group)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				<-ctx.Done()
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
				defer cancel()
				srv.Stop(sctx)
			}()
			err = srv.Serve(ln)
			if ctx.Err() != nil {
				<-stopped
				for range 2 {
					if e := <-done; e != nil {
						log.Error("aml: worker stopped with an error", "err", e)
					}
				}
				return nil
			}
			return err
		},
		OnShutdown: []func(context.Context) error{
			func(context.Context) error { lag.Close(); pool.Close(); return nil },
			tracing.Shutdown,
		},
	})
}

// logRules says which thresholds this process raises alerts under. Alerts do
// not record it, so this line is what ties an alert to its settings
// (docs/design/aml.md, "Rule settings").
func logRules(log *slog.Logger, ac amlConfig) {
	source := ac.RulesFile
	if source == "" {
		source = "defaults"
	}
	log.Info("aml rules in force", "source", source, "fingerprint", ac.Rules.Fingerprint(), "changed", ac.Rules.Changes())
}

// kafkaTransport is how the consumer reaches the broker: mutual TLS 1.3
// with the service's own certificate (CN aml, the principal the ACLs
// name), or plaintext under GRPC_INSECURE_FOR_TESTS.
func kafkaTransport(ac amlConfig) ([]kgo.Opt, error) {
	opts := []kgo.Opt{kgo.SeedBrokers(ac.Brokers...)}
	if ac.Insecure {
		return opts, nil
	}
	tcfg, err := mtls.ClientConfig(ac.TLS, ac.KafkaServerName)
	if err != nil {
		return nil, err
	}
	tcfg.MinVersion = tls.VersionTLS13
	return append(opts, kgo.DialTLSConfig(tcfg)), nil
}

// transport picks the gRPC transport, identity source and authorisation:
// mutual TLS with the certificate's name by default; plaintext with header
// identities only when GRPC_INSECURE_FOR_TESTS=true. The per-RPC policy
// applies either way.
func transport(ac amlConfig, log *slog.Logger) (service.ServerOptions, service.IdentityFromContext, error) {
	opts := service.ServerOptions{Policy: service.AmlPolicy()}
	if ac.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: gRPC and Kafka are PLAINTEXT and the caller's service is taken from the " +
			"x-mizan-service header, so anyone who can reach the port can claim to be any service. Tests only; never deploy this.")
		opts.Caller = service.MetadataService
		return opts, service.MetadataIdentity{}, nil
	}
	tcfg, err := mtls.ServerConfig(ac.TLS)
	if err != nil {
		return opts, nil, err
	}
	log.Info("mutual TLS", "cert", ac.TLS.Cert, "ca", ac.TLS.CA)
	opts.Credentials = credentials.NewTLS(tcfg)
	opts.Caller = service.CertService
	return opts, service.CertIdentity{}, nil
}
