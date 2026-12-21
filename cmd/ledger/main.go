// Command ledger runs the ledger service: the gRPC API on GRPC_ADDR, the
// background workers (hold expiry, hot-account balance deltas, business-day
// close and seal signing), and the health endpoints and worker metrics on
// HTTP_ADDR.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "ledger" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_ledger_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints and /debug/vars, default :8080
//	TLS_CERT_FILE        the ledger's certificate (PEM), required for mutual TLS
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA that every caller's client certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" serves plaintext and takes the caller's service
//	                     from the x-mizan-service header. Tests only; default false.
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	DAY_CLOSE_CUTOFF     wall-clock cut-off of the business day in Asia/Dubai, HH:MM, default 24:00
//	DAY_CLOSE_EVERY      instead of a cut-off, close each day after it has been open
//	                     this long (e.g. 5m), for demos. Not with DAY_CLOSE_CUTOFF.
//	DAY_CLOSE_MANUAL     "true": no cut-off and no timer; a day closes only when end of
//	                     day asks (CloseBusinessDay, the "eod" certificate). For local
//	                     stacks. Not with DAY_CLOSE_CUTOFF or DAY_CLOSE_EVERY.
//	                     With DAY_CLOSE_EVERY or DAY_CLOSE_MANUAL business days are not
//	                     tied to the wall clock, so CloseBusinessDay may close an open
//	                     day dated after today in Asia/Dubai; with a cut-off it may not.
//	OPENBAO_ADDR         if set, day seals are signed through OpenBao transit; see
//	                     seal.LoadTransitConfig for OPENBAO_TOKEN(_FILE) and the rest
//	OUTBOX_DATABASE_URL(_FILE)  Postgres DSN of a mizan_ledger_publisher login,
//	                     sslmode=verify-full (secret). With KAFKA_BROKERS, runs the
//	                     outbox publisher; with neither, publishing is off and events
//	                     wait in ledger.outbox (docs/design/events.md)
//	KAFKA_BROKERS        comma-separated seed brokers, host:port
//	KAFKA_SERVER_NAME    the name the broker's certificate must carry, default "kafka"
//	TRACING_ENDPOINT     OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                     docs/design/tracing.md for TRACING_SAMPLE_RATIO and the rest
//	LOG_LEVEL            debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT     default 20s; in-flight worker calls get half of it
package main

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
	_ "time/tzdata" // Asia/Dubai for the day cut-off, whatever the image ships

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// metricsName is the expvar name the worker metrics are published under.
const metricsName = "ledger_workers"

// ledgerConfig is what the ledger needs beyond config.Service.
type ledgerConfig struct {
	GRPCAddr   string
	Reflection bool
	LogLevel   slog.Level

	// Insecure serves plaintext with header identities. TLS is unset then.
	Insecure bool
	TLS      mtls.Files

	DayClose     worker.Schedule
	DayCloseDesc string // for the start-up log
	// CloseAhead: business days are not tied to the wall clock (DAY_CLOSE_EVERY
	// or DAY_CLOSE_MANUAL), so CloseBusinessDay may close a day dated after
	// today in Asia/Dubai (service.AllowCloseAhead).
	CloseAhead bool

	// Transit is set when OPENBAO_ADDR is: day seals are then signed.
	Transit *seal.TransitConfig

	Publisher publisherConfig

	// Tracing is off unless TRACING_ENDPOINT is set (docs/design/tracing.md).
	Tracing otel.Config
}

func loadLedgerConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (ledgerConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := ledgerConfig{GRPCAddr: l.Optional("GRPC_ADDR", ":9090")}
	var problems []error
	boolean := func(name string) bool {
		v, err := strconv.ParseBool(l.Optional(name, "false"))
		if err != nil {
			problems = append(problems, fmt.Errorf("%s (want true or false)", name))
		}
		return v
	}
	c.Reflection = boolean("GRPC_REFLECTION")
	c.Insecure = boolean("GRPC_INSECURE_FOR_TESTS")
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}

	every := l.Duration("DAY_CLOSE_EVERY", 0)
	cutoff, cutoffSet := lookup("DAY_CLOSE_CUTOFF")
	cutoffSet = cutoffSet && cutoff != ""
	manual := boolean("DAY_CLOSE_MANUAL")
	switch {
	case manual && (every > 0 || cutoffSet):
		problems = append(problems, errors.New("DAY_CLOSE_MANUAL is true and DAY_CLOSE_CUTOFF or DAY_CLOSE_EVERY is set; set one"))
	case every > 0 && cutoffSet:
		problems = append(problems, errors.New("DAY_CLOSE_CUTOFF and DAY_CLOSE_EVERY are both set; set one"))
	case manual:
		c.DayClose, c.DayCloseDesc, c.CloseAhead = worker.Manual{}, "manual (end of day closes each day)", true
	case every > 0:
		c.DayClose, c.DayCloseDesc, c.CloseAhead = worker.Every(every), "every "+every.String(), true
	default:
		cutoff = l.Optional("DAY_CLOSE_CUTOFF", "24:00")
		dubai, err := worker.Dubai()
		if err != nil {
			problems = append(problems, fmt.Errorf("time zone Asia/Dubai: %w", err))
			break
		}
		s, err := worker.ParseCutoff(cutoff, dubai)
		if err != nil {
			problems = append(problems, errors.New("DAY_CLOSE_CUTOFF (want HH:MM from 00:01 to 24:00)"))
			break
		}
		c.DayClose, c.DayCloseDesc = s, "at "+cutoff+" Asia/Dubai"
	}

	if addr, ok := lookup("OPENBAO_ADDR"); ok && addr != "" {
		tc := seal.LoadTransitConfig(l)
		c.Transit = &tc
	}
	var err error
	if c.Publisher, err = loadPublisherConfig(l, lookup); err != nil {
		problems = append(problems, err)
	}

	tc, terr := otel.LoadConfig(l)
	if terr != nil {
		problems = append(problems, terr)
	}
	c.Tracing = tc

	var errs []error
	if err := l.Err(); err != nil {
		errs = append(errs, err) // already says "config: missing/invalid"
	}
	if len(problems) > 0 {
		errs = append(errs, fmt.Errorf("config: invalid: %w", errors.Join(problems...)))
	}
	return c, errors.Join(errs...)
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "ledger:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	lc, err := loadLedgerConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, cfg.Name, lc.Tracing, lc.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, lc.LogLevel))
	slog.SetDefault(log)

	opts, identity, err := transport(lc, log)
	if err != nil {
		return err
	}

	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}

	svc := service.New(store.New(pool), identity, log)
	if lc.CloseAhead {
		svc.AllowCloseAhead()
	}
	opts.Reflection, opts.Logger = lc.Reflection, log
	opts.Extra = tracing.ServerOptions()
	srv := service.NewGRPCServer(svc, opts)

	runner, sealer, err := workers(pool, lc, cfg.ShutdownTimeout, log)
	if err != nil {
		pool.Close()
		return err
	}
	// CloseBusinessDay signs the seal before it answers; without OpenBao the
	// response says seal_signed=false.
	if sealer != nil {
		svc.SetSealer(func(ctx context.Context) (int, error) { return sealer.SignPending(ctx, pool) })
	}

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Handlers:        map[string]http.Handler{"/debug/vars": expvar.Handler()},
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", lc.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "reflection", lc.Reflection, "mtls", !lc.Insecure)

			// The workers stop with the server, whichever ends first.
			wctx, stopWorkers := context.WithCancel(ctx)
			defer stopWorkers()
			workersDone := make(chan struct{})
			go func() {
				defer close(workersDone)
				_ = runner.Run(wctx)
			}()
			publisherDone, err := startPublisher(wctx, store.Schema, lc.Publisher, lc.TLS, lc.Insecure, tracing.TracerProvider(), log)
			if err != nil {
				_ = ln.Close()
				stopWorkers()
				<-workersDone
				return err
			}

			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				<-ctx.Done()
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
				defer cancel()
				srv.Stop(sctx)
			}()
			err = srv.Serve(ln)
			stopWorkers()
			<-workersDone
			<-publisherDone
			if ctx.Err() != nil {
				<-stopped
				return nil
			}
			return err
		},
		OnShutdown: []func(context.Context) error{
			func(context.Context) error { pool.Close(); return nil },
			tracing.Shutdown,
		},
	})
}

// transport picks the gRPC transport, identity source and authorisation:
// mutual TLS with the certificate's name by default; plaintext with header
// identities only when GRPC_INSECURE_FOR_TESTS=true. The per-RPC policy
// applies either way.
func transport(lc ledgerConfig, log *slog.Logger) (service.ServerOptions, service.IdentityFromContext, error) {
	opts := service.ServerOptions{Policy: service.LedgerPolicy()}
	if lc.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: gRPC is PLAINTEXT and the caller's service is taken from the " +
			"x-mizan-service header, so anyone who can reach the port can claim to be any service. Tests only; never deploy this.")
		opts.Caller = service.MetadataService
		return opts, service.MetadataIdentity{}, nil
	}
	tcfg, err := mtls.ServerConfig(lc.TLS)
	if err != nil {
		return opts, nil, err
	}
	log.Info("mutual TLS", "cert", lc.TLS.Cert, "ca", lc.TLS.CA)
	opts.Credentials = credentials.NewTLS(tcfg)
	opts.Caller = service.CertService
	return opts, service.CertIdentity{}, nil
}

// workers builds the background job runner as internal/ledger/worker
// describes it: hold expiry, balance deltas and the day close, with the
// seal signer when OpenBao is configured. In-flight calls get half the
// shutdown timeout, so the workers finish (or roll back) before the process
// deadline.
func workers(pool *pgxpool.Pool, lc ledgerConfig, shutdown time.Duration, log *slog.Logger) (*worker.Runner, worker.SealSigner, error) {
	// A nil *seal.Sealer in the interface would not be nil: keep it untyped.
	var sealer worker.SealSigner
	if lc.Transit != nil {
		tr, err := seal.NewTransit(*lc.Transit)
		if err != nil {
			return nil, nil, err
		}
		s, err := seal.NewSealer(tr, tr.Key(), log)
		if err != nil {
			return nil, nil, err
		}
		sealer = s
		log.Info("day seals are signed", "openbao", lc.Transit.Addr, "key", tr.Key())
	} else {
		log.Warn("OPENBAO_ADDR not set: day seals are not signed")
	}
	dayClose, err := worker.NewCloseBusinessDay(lc.DayClose, 0, sealer)
	if err != nil {
		return nil, nil, err
	}
	metrics := worker.NewMetrics()
	metrics.Publish(metricsName)
	log.Info("workers", "day_close", lc.DayCloseDesc, "grace", (shutdown / 2).String(), "metrics", "/debug/vars "+metricsName)
	runner, err := worker.NewRunner(pool, worker.Options{Logger: log, Metrics: metrics, Grace: shutdown / 2},
		worker.ExpireHolds{}, worker.ApplyBalanceDeltas{}, dayClose)
	if err != nil {
		return nil, nil, err
	}
	return runner, sealer, nil
}
