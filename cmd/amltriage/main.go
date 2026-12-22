// Command amltriage runs the AML triage worker (P5.4,
// docs/design/aml-triage.md): it drafts an advisory triage of each alert
// with a language model and stores it for the analyst. It never changes an
// alert. It is its own process, not part of cmd/aml, so that only it needs
// outbound access to the model provider and only it holds the provider's
// key; the AML service with the staff API keeps no egress.
//
// Configuration (environment):
//
//	MIZAN_SERVICE            this service's name, normally "aml-triage" (required)
//	DATABASE_URL(_FILE)      Postgres DSN of a login in mizan_aml_triage (not mizan_aml_app: the
//	                         role reads alerts, inserts drafts and keeps the budget, nothing
//	                         else; migrations/aml/00004), sslmode=verify-full (secret)
//	HTTP_ADDR                health endpoints, default :8080
//	TRIAGE_MODEL             "deepseek" (default) or "fake" (deterministic, no network)
//	DEEPSEEK_API_KEY_FILE    file holding the DeepSeek API key (secret). DEEPSEEK_API_KEY
//	                         is accepted too; set one. Required unless TRIAGE_MODEL=fake.
//	DEEPSEEK_BASE_URL        default https://api.deepseek.com (https only)
//	DEEPSEEK_MODEL           default deepseek-flash
//	TRIAGE_BATCH             alerts per pass, default 20
//	TRIAGE_INTERVAL          wait between passes, default 30s
//	TRIAGE_CALL_TIMEOUT      per model call, default 30s
//	TRIAGE_RETRIES           extra attempts on a transient error, default 2 (0 for none)
//	TRIAGE_MAX_TOKENS        completion cap per call, default 1024
//	TRIAGE_DAILY_CALLS       model calls per UTC day, default 500
//	TRIAGE_DAILY_TOKENS      tokens per UTC day, default 2000000
//	TRIAGE_BREAKER_FAILURES  failures in a row that open the breaker, default 5
//	TRIAGE_BREAKER_COOLDOWN  default 2m
//	TRACING_ENDPOINT         OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                         docs/design/tracing.md. No trace header goes to the model provider.
//	TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE
//	                         the certificate spans are exported with; required only with
//	                         TRACING_ENDPOINT (and not TRACING_INSECURE_FOR_TESTS)
//	LOG_LEVEL                debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT         default 20s
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// secret hides its value from every fmt verb.
type secret string

func (secret) String() string   { return "[redacted]" }
func (secret) GoString() string { return "[redacted]" }

type triageConfig struct {
	Model    string // deepseek or fake
	APIKey   secret
	BaseURL  string
	ModelID  string
	LogLevel slog.Level

	Batch, Retries, MaxTokens, BreakerFailures int
	Interval, CallTimeout, BreakerCooldown     time.Duration
	DailyCalls                                 int32
	DailyTokens                                int64

	Tracing otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)
	TLS     mtls.Files  // for the trace exporter only; empty otherwise
}

func loadTriageConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (triageConfig, error) {
	l := config.NewLoader(lookup, readFile)
	var problems []error
	integer := func(name string, def, least, most int64) int64 {
		v, err := strconv.ParseInt(l.Optional(name, strconv.FormatInt(def, 10)), 10, 64)
		if err != nil || v < least || v > most {
			problems = append(problems, fmt.Errorf("%s (want %d to %d)", name, least, most))
		}
		return v
	}
	c := triageConfig{Model: l.Optional("TRIAGE_MODEL", "deepseek"),
		BaseURL: l.Optional("DEEPSEEK_BASE_URL", triage.DeepSeekBaseURL), ModelID: l.Optional("DEEPSEEK_MODEL", triage.DeepSeekModel),
		Interval: l.Duration("TRIAGE_INTERVAL", 30*time.Second), CallTimeout: l.Duration("TRIAGE_CALL_TIMEOUT", 30*time.Second),
		BreakerCooldown: l.Duration("TRIAGE_BREAKER_COOLDOWN", 2*time.Minute)}
	switch c.Model {
	case "deepseek":
		c.APIKey = secret(l.Secret("DEEPSEEK_API_KEY"))
	case "fake":
	default:
		problems = append(problems, errors.New("TRIAGE_MODEL (want deepseek or fake)"))
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	tc, err := otel.LoadConfig(l)
	if err != nil {
		problems = append(problems, err)
	}
	c.Tracing = tc
	if tc.Endpoint != "" && !tc.InsecureForTests {
		c.TLS = mtls.LoadFiles(l)
	}
	c.Batch = int(integer("TRIAGE_BATCH", 20, 1, 500))
	c.Retries = int(integer("TRIAGE_RETRIES", 2, 0, 5))
	c.MaxTokens = int(integer("TRIAGE_MAX_TOKENS", 1024, 64, 8192))
	c.BreakerFailures = int(integer("TRIAGE_BREAKER_FAILURES", 5, 1, 100))
	c.DailyCalls = int32(integer("TRIAGE_DAILY_CALLS", 500, 1, 1_000_000)) // #nosec G115 -- bounded
	c.DailyTokens = integer("TRIAGE_DAILY_TOKENS", 2_000_000, 1, 1<<40)

	var errs []error
	if err := l.Err(); err != nil {
		errs = append(errs, err)
	}
	if len(problems) > 0 {
		errs = append(errs, fmt.Errorf("config: invalid: %w", errors.Join(problems...)))
	}
	return c, errors.Join(errs...)
}

// model builds the configured provider. Switching provider is this
// function and configuration; the worker sees only triage.Model.
func model(c triageConfig) (triage.Model, error) {
	if c.Model == "fake" {
		return &triage.Fake{}, nil
	}
	return triage.NewDeepSeek(triage.DeepSeekConfig{APIKey: string(c.APIKey), BaseURL: c.BaseURL, Model: c.ModelID,
		HTTPClient: &http.Client{Timeout: c.CallTimeout + 5*time.Second}})
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "amltriage:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tc, err := loadTriageConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, cfg.Name, tc.Tracing, tc.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, tc.LogLevel))
	slog.SetDefault(log)
	m, err := model(tc)
	if err != nil {
		return err
	}
	if tc.Model == "fake" {
		log.Warn("TRIAGE_MODEL=fake: drafts come from a deterministic stand-in, not a language model")
	}
	retries := tc.Retries
	if retries == 0 {
		retries = -1 // triage.Options: -1 is none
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
	w, err := triage.New(triage.Options{Store: st, Model: m, Identity: db.Identity{Service: cfg.Name, Actor: triage.Actor},
		Batch: tc.Batch, Interval: tc.Interval, CallTimeout: tc.CallTimeout, Retries: retries, MaxTokens: tc.MaxTokens,
		BreakerThreshold: tc.BreakerFailures, BreakerCooldown: tc.BreakerCooldown, DailyCalls: tc.DailyCalls,
		DailyTokens: tc.DailyTokens, Logger: log, TracerProvider: tracing.TracerProvider()})
	if err != nil {
		pool.Close()
		return err
	}
	log.Info("triage worker starting", "model", m.Name(), "prompt_version", triage.PromptVersion,
		"daily_calls", tc.DailyCalls, "daily_tokens", tc.DailyTokens, "batch", tc.Batch)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Serve:           w.Run,
		OnShutdown:      []func(context.Context) error{func(context.Context) error { pool.Close(); return nil }, tracing.Shutdown},
	})
}
