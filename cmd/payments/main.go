// Command payments runs the payments service: the gRPC API on GRPC_ADDR and
// the health endpoints on HTTP_ADDR. It moves money between Mizan customers
// (internal transfers) through the ledger, after checking KYC, status and
// limits with the customers service.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "payments" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_payments_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints, default :8080
//	TLS_CERT_FILE        the service's certificate (PEM), required for mutual TLS;
//	                     payments presents it to callers and, as a client, to the
//	                     ledger and the customers service
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA every peer's certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" serves and dials plaintext and takes the caller's
//	                     service from the x-mizan-service header. Tests only; default false.
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required)
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	CUSTOMERS_ADDR       the customers service's gRPC address (required)
//	CUSTOMERS_SERVER_NAME  default "customers"
//	IDEMPOTENCY_LEASE    how long an attempt holds a key before a retry or recovery
//	                     may take it over, default 30s
//	CALL_TIMEOUT         bound on a transfer's work after its key is claimed, default 15s
//	RECOVERY_INTERVAL    how often stale transfers are finished, default 30s
//	LOG_LEVEL            debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT     default 20s
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// paymentsConfig is what the service needs beyond config.Service.
type paymentsConfig struct {
	GRPCAddr   string
	Reflection bool
	LogLevel   slog.Level

	// Insecure serves and dials plaintext with header identities. TLS is
	// unset then.
	Insecure bool
	TLS      mtls.Files

	LedgerAddr          string
	LedgerServerName    string
	CustomersAddr       string
	CustomersServerName string

	Lease         time.Duration
	CallTimeout   time.Duration
	RecoveryEvery time.Duration
}

func loadPaymentsConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (paymentsConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := paymentsConfig{GRPCAddr: l.Optional("GRPC_ADDR", ":9090")}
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
	c.Reflection = boolean("GRPC_REFLECTION")
	c.Insecure = boolean("GRPC_INSECURE_FOR_TESTS")
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	c.LedgerAddr = l.Required("LEDGER_ADDR")
	c.LedgerServerName = l.Optional("LEDGER_SERVER_NAME", "ledger")
	c.CustomersAddr = l.Required("CUSTOMERS_ADDR")
	c.CustomersServerName = l.Optional("CUSTOMERS_SERVER_NAME", "customers")
	c.Lease = duration("IDEMPOTENCY_LEASE", "30s", time.Second)
	c.CallTimeout = duration("CALL_TIMEOUT", "15s", time.Second)
	c.RecoveryEvery = duration("RECOVERY_INTERVAL", "30s", time.Second)
	if c.CallTimeout >= c.Lease && c.Lease >= time.Second {
		problems = append(problems, errors.New("CALL_TIMEOUT (must be shorter than IDEMPOTENCY_LEASE, or a slow attempt could be taken over while it runs)"))
	}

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
		fmt.Fprintln(os.Stderr, "payments:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pc, err := loadPaymentsConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	log := logging.New(os.Stdout, cfg.Name, pc.LogLevel)
	slog.SetDefault(log)

	opts, identity, err := transport(pc, log)
	if err != nil {
		return err
	}
	ledgerCreds, err := clientTransport(pc, pc.LedgerServerName)
	if err != nil {
		return err
	}
	customersCreds, err := clientTransport(pc, pc.CustomersServerName)
	if err != nil {
		return err
	}
	ledger, ledgerConn, err := ledgerclient.Dial(pc.LedgerAddr, ledgerCreds)
	if err != nil {
		return err
	}
	defer func() { _ = ledgerConn.Close() }()
	customers, customersConn, err := customersclient.Dial(pc.CustomersAddr, customersCreds)
	if err != nil {
		return err
	}
	defer func() { _ = customersConn.Close() }()

	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}
	st, err := store.New(pool)
	if err != nil {
		pool.Close()
		return err
	}
	svc, err := service.New(service.Deps{Store: st, Ledger: ledger, Customers: customers, Identity: identity,
		Logger: log, Lease: pc.Lease, CallTimeout: pc.CallTimeout})
	if err != nil {
		pool.Close()
		return err
	}
	go svc.RunRecovery(ctx, pc.RecoveryEvery)
	opts.Reflection, opts.Logger = pc.Reflection, log
	srv := service.NewGRPCServer(svc, opts)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", pc.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "reflection", pc.Reflection, "mtls", !pc.Insecure)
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
			func(context.Context) error { pool.Close(); return nil },
		},
	})
}

// clientTransport is how payments calls the ledger and the customers
// service: mutual TLS with its own certificate, which names it "payments",
// or plaintext under GRPC_INSECURE_FOR_TESTS.
func clientTransport(pc paymentsConfig, serverName string) (credentials.TransportCredentials, error) {
	if pc.Insecure {
		return nil, nil
	}
	tcfg, err := mtls.ClientConfig(pc.TLS, serverName)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(tcfg), nil
}

// transport picks the gRPC transport, identity source and authorisation:
// mutual TLS with the certificate's name by default; plaintext with header
// identities only when GRPC_INSECURE_FOR_TESTS=true. The per-RPC policy
// applies either way.
func transport(pc paymentsConfig, log *slog.Logger) (service.ServerOptions, service.IdentityFromContext, error) {
	opts := service.ServerOptions{Policy: service.PaymentsPolicy()}
	if pc.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: gRPC is PLAINTEXT and the caller's service is taken from the " +
			"x-mizan-service header, so anyone who can reach the port can claim to be any service. Tests only; never deploy this.")
		opts.Caller = service.MetadataService
		return opts, service.MetadataIdentity{}, nil
	}
	tcfg, err := mtls.ServerConfig(pc.TLS)
	if err != nil {
		return opts, nil, err
	}
	log.Info("mutual TLS", "cert", pc.TLS.Cert, "ca", pc.TLS.CA)
	opts.Credentials = credentials.NewTLS(tcfg)
	opts.Caller = service.CertService
	return opts, service.CertIdentity{}, nil
}
