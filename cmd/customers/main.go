// Command customers runs the customers service: the gRPC API on GRPC_ADDR
// and the health endpoints and /debug/vars on HTTP_ADDR. It holds Mizan's personal data
// (ADR-007); Emirates ID numbers are encrypted through OpenBao transit.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "customers" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_customers_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints and /debug/vars (the expvars
//	                     "customers_originator_reads" and
//	                     "customers_account_resolutions"), default :8080
//	TLS_CERT_FILE        the service's certificate (PEM), required for mutual TLS
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA that every caller's client certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" serves plaintext and takes the caller's service
//	                     from the x-mizan-service header. Tests only; default false.
//	CUSTOMER_TOKEN_ISSUER, CUSTOMER_TOKEN_AUDIENCE, CUSTOMER_TOKEN_KEY_FILE  required
//	                     under mutual TLS: calls
//	                     from the onboarding certificate (Kong's customer plane) must
//	                     carry the customer's token, verified against this pinned key,
//	                     and x-mizan-actor must be customer:<its subject>.
//	                     Any caller that sends a customer actor must send its token.
//	                     CUSTOMER_TOKEN_MAX_LIFETIME is optional; see
//	                     internal/platform/usertoken
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required). Customers
//	                     calls its OpenAccount with its own certificate (mTLS) when
//	                     a customer's KYC is verified.
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	MAINTENANCE_INTERVAL how often the KYC expiry and unfinished-account-opening
//	                     passes run, default 30s
//	CHANGE_REQUEST_TTL   how long a maker-checker change request waits for a
//	                     second person before it expires, default 24h, at most 720h
//	PII_REVEAL_DAILY_CAP how many RevealCustomerPii calls one person may make per
//	                     day (Asia/Dubai), default 50, 1 to 1000
//	SCREENING_UN_LIST_FILE   the UN consolidated sanctions list (XML), required. Loaded
//	                     at start (the service does not start without it) and again on
//	                     SIGHUP and every SCREENING_RELOAD_INTERVAL. A reload that fails
//	                     keeps the lists in use.
//	SCREENING_PEP_LIST_FILE  the PEP list (CSV), required, reloaded the same way
//	SCREENING_RELOAD_INTERVAL how often the two files are re-read, default 15m;
//	                     0 means only on SIGHUP
//	SCREENING_RESCREEN_ON_CHANGE "true" re-screens every customer after a reload that
//	                     changed a list, default false (the re-screening job proper is later)
//	OPENBAO_ADDR         OpenBao, for the customers-pii and customers-index transit
//	                     keys (required); see envelope.LoadTransitConfig for
//	                     OPENBAO_TOKEN(_FILE) and the rest
//	OUTBOX_DATABASE_URL(_FILE)  Postgres DSN of a mizan_customers_publisher login,
//	                     sslmode=verify-full (secret). With KAFKA_BROKERS, runs the
//	                     outbox publisher; with neither, publishing is off and events
//	                     wait in customers.outbox (docs/design/events.md)
//	KAFKA_BROKERS        comma-separated seed brokers, host:port
//	KAFKA_SERVER_NAME    the name the broker's certificate must carry, default "kafka"
//	TRACING_ENDPOINT     OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                     docs/design/tracing.md for TRACING_SAMPLE_RATIO and the rest
//	LOG_LEVEL            debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT     default 20s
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
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// customersConfig is what the service needs beyond config.Service.
type customersConfig struct {
	GRPCAddr   string
	Reflection bool
	LogLevel   slog.Level

	// Insecure serves plaintext with header identities. TLS is unset then.
	Insecure bool
	TLS      mtls.Files

	Transit envelope.TransitConfig

	LedgerAddr       string
	LedgerServerName string
	MaintenanceEvery time.Duration
	ChangeTTL        time.Duration
	RevealDailyCap   int

	ScreeningLists          service.ListFiles
	ScreeningReloadEvery    time.Duration
	ScreeningRescreenOnLoad bool

	Publisher publisherConfig

	// Tracing is off unless TRACING_ENDPOINT is set (docs/design/tracing.md).
	Tracing otel.Config

	// CustomerTokens verifies the customer's token on the customer plane
	// (defence in depth behind Kong). Required under mutual TLS.
	CustomerTokens *usertoken.Verifier
}

func loadCustomersConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (customersConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := customersConfig{GRPCAddr: l.Optional("GRPC_ADDR", ":9090")}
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
		v, err := usertoken.LoadCustomerVerifier(l, readFile)
		if err != nil {
			problems = append(problems, err)
		}
		c.CustomerTokens = v
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	c.Transit = envelope.LoadTransitConfig(l)
	c.LedgerAddr = l.Required("LEDGER_ADDR")
	c.LedgerServerName = l.Optional("LEDGER_SERVER_NAME", "ledger")
	every, err := time.ParseDuration(l.Optional("MAINTENANCE_INTERVAL", "30s"))
	if err != nil || every < time.Second {
		problems = append(problems, errors.New("MAINTENANCE_INTERVAL (want a duration of at least 1s, such as 30s)"))
	}
	c.MaintenanceEvery = every
	ttl, err := time.ParseDuration(l.Optional("CHANGE_REQUEST_TTL", "24h"))
	if err != nil || ttl < time.Minute || ttl > service.MaxChangeTTL {
		problems = append(problems, errors.New("CHANGE_REQUEST_TTL (want a duration from 1m to 720h, such as 24h)"))
	}
	c.ChangeTTL = ttl
	revealCap, err := strconv.Atoi(l.Optional("PII_REVEAL_DAILY_CAP", strconv.Itoa(service.DefaultRevealDailyCap)))
	if err != nil || revealCap < 1 || revealCap > service.MaxRevealDailyCap {
		problems = append(problems, errors.New("PII_REVEAL_DAILY_CAP (want a whole number from 1 to 1000)"))
	}
	c.RevealDailyCap = revealCap

	c.ScreeningLists = service.ListFiles{UN: l.Required("SCREENING_UN_LIST_FILE"), PEP: l.Required("SCREENING_PEP_LIST_FILE")}
	reload, err := time.ParseDuration(l.Optional("SCREENING_RELOAD_INTERVAL", "15m"))
	if err != nil || reload < 0 || (reload > 0 && reload < time.Minute) {
		problems = append(problems, errors.New("SCREENING_RELOAD_INTERVAL (want 0 or a duration of at least 1m, such as 15m)"))
	}
	c.ScreeningReloadEvery = reload
	c.ScreeningRescreenOnLoad = boolean("SCREENING_RESCREEN_ON_CHANGE")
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
		errs = append(errs, err)
	}
	if len(problems) > 0 {
		errs = append(errs, fmt.Errorf("config: invalid: %w", errors.Join(problems...)))
	}
	return c, errors.Join(errs...)
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "customers:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cc, err := loadCustomersConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, cfg.Name, cc.Tracing, cc.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, cc.LogLevel))
	slog.SetDefault(log)

	opts, identity, err := transport(cc, log)
	if err != nil {
		return err
	}
	transit, err := envelope.NewTransit(cc.Transit)
	if err != nil {
		return err
	}
	cipher, err := envelope.New(transit)
	if err != nil {
		return err
	}
	log.Info("openbao transit", "config", cc.Transit)

	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}
	st, err := store.New(pool)
	if err != nil {
		pool.Close()
		return err
	}
	ledgerCreds, err := ledgerTransport(cc)
	if err != nil {
		pool.Close()
		return err
	}
	ledger, ledgerConn, err := ledgerclient.Dial(cc.LedgerAddr, ledgerCreds, tracing.DialOptions()...)
	if err != nil {
		pool.Close()
		return err
	}
	defer func() { _ = ledgerConn.Close() }()
	log.Warn("the ID document check is a MOCK (service.MockIDVerifier): it verifies every customer whose document has not expired; no real identity check happens")
	lists, err := service.LoadLists(cc.ScreeningLists, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		pool.Close()
		return fmt.Errorf("sanctions and PEP lists: %w", err)
	}
	log.Info("screening lists loaded", "version", lists.Version(), "entries", lists.Entries())
	originatorMetrics := service.NewOriginatorMetrics()
	originatorMetrics.Publish(service.OriginatorMetricsName)
	accountMetrics := service.NewAccountResolutionMetrics()
	accountMetrics.Publish(service.AccountResolutionMetricsName)
	svc, err := service.New(service.Deps{OriginatorMetrics: originatorMetrics, AccountResolutionMetrics: accountMetrics, Store: st, Kyc: st, Screening: st, Changes: st, Pii: st, RevealDailyCap: cc.RevealDailyCap, ChangeTTL: cc.ChangeTTL, Lists: lists, Ledger: ledger,
		Verifier: service.MockIDVerifier{}, Sealer: cipher, Hasher: transit, Identity: identity, Logger: log})
	if err != nil {
		pool.Close()
		return err
	}
	go svc.RunMaintenance(ctx, cc.MaintenanceEvery)
	// lifecycle.Run cancels its own context on SIGTERM, not this one, so the
	// publisher is stopped in OnShutdown.
	pubCtx, stopPublisher := context.WithCancel(ctx)
	publisherDone, err := startPublisher(pubCtx, store.Schema, cc.Publisher, cc.TLS, cc.Insecure, tracing.TracerProvider(), log)
	if err != nil {
		stopPublisher()
		pool.Close()
		return err
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	reloaded := make(chan struct{}, 1)
	go func() {
		for range hup {
			select {
			case reloaded <- struct{}{}:
			default:
			}
		}
	}()
	var onChange func(context.Context)
	if cc.ScreeningRescreenOnLoad {
		onChange = func(ctx context.Context) {
			if _, err := svc.RescreenAll(ctx); err != nil {
				log.ErrorContext(ctx, "rescreening after a list change had failures")
			}
		}
	}
	go lists.RunReload(ctx, cc.ScreeningReloadEvery, reloaded, log, onChange)
	opts.Reflection, opts.Logger = cc.Reflection, log
	opts.Extra = tracing.ServerOptions()
	srv := service.NewGRPCServer(svc, opts)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Handlers:        map[string]http.Handler{"/debug/vars": expvar.Handler()},
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cc.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "reflection", cc.Reflection, "mtls", !cc.Insecure)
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
				return nil
			}
			return err
		},
		OnShutdown: []func(context.Context) error{
			func(context.Context) error { stopPublisher(); <-publisherDone; return nil },
			func(context.Context) error { pool.Close(); return nil },
			tracing.Shutdown,
		},
	})
}

// ledgerTransport is how customers calls the ledger: mutual TLS with its own
// certificate, which names it "customers" (the ledger's policy lets that
// name open accounts), or plaintext under GRPC_INSECURE_FOR_TESTS.
func ledgerTransport(cc customersConfig) (credentials.TransportCredentials, error) {
	if cc.Insecure {
		return nil, nil
	}
	tcfg, err := mtls.ClientConfig(cc.TLS, cc.LedgerServerName)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(tcfg), nil
}

// transport picks the gRPC transport, identity source and authorisation:
// mutual TLS with the certificate's name by default; plaintext with header
// identities only when GRPC_INSECURE_FOR_TESTS=true. The per-RPC policy
// applies either way.
func transport(cc customersConfig, log *slog.Logger) (service.ServerOptions, service.IdentityFromContext, error) {
	opts := service.ServerOptions{Policy: service.CustomersPolicy()}
	if cc.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: gRPC is PLAINTEXT and the caller's service is taken from the " +
			"x-mizan-service header, so anyone who can reach the port can claim to be any service. Tests only; never deploy this.")
		opts.Caller = service.MetadataService
		return opts, service.MetadataIdentity{}, nil
	}
	tcfg, err := mtls.ServerConfig(cc.TLS)
	if err != nil {
		return opts, nil, err
	}
	log.Info("mutual TLS", "cert", cc.TLS.Cert, "ca", cc.TLS.CA)
	opts.Credentials = credentials.NewTLS(tcfg)
	opts.Caller = service.CertService
	if v := cc.CustomerTokens; v != nil {
		log.Info("customer plane: the customer token is verified again", "issuer", v.Issuer, "audience", v.Audience, "max_lifetime", v.MaxLifetime)
	} else {
		log.Error("customer plane: no customer token verifier; every customer-plane call will be refused")
	}
	return opts, service.CertIdentity{CustomerTokens: cc.CustomerTokens}, nil
}
