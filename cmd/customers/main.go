// Command customers runs the customers service: the gRPC API on GRPC_ADDR
// and the health endpoints on HTTP_ADDR. It holds Mizan's personal data
// (ADR-007); Emirates ID numbers are encrypted through OpenBao transit.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "customers" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_customers_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints, default :8080
//	TLS_CERT_FILE        the service's certificate (PEM), required for mutual TLS
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA that every caller's client certificate must chain to
//	GRPC_INSECURE_FOR_TESTS  "true" serves plaintext and takes the caller's service
//	                     from the x-mizan-service header. Tests only; default false.
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	OPENBAO_ADDR         OpenBao, for the customers-pii and customers-index transit
//	                     keys (required); see envelope.LoadTransitConfig for
//	                     OPENBAO_TOKEN(_FILE) and the rest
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

	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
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
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	c.Transit = envelope.LoadTransitConfig(l)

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
	log := logging.New(os.Stdout, cfg.Name, cc.LogLevel)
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
	svc, err := service.New(service.Deps{Store: st, Sealer: cipher, Hasher: transit, Identity: identity, Logger: log})
	if err != nil {
		pool.Close()
		return err
	}
	opts.Reflection, opts.Logger = cc.Reflection, log
	srv := service.NewGRPCServer(svc, opts)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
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
			func(context.Context) error { pool.Close(); return nil },
		},
	})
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
	return opts, service.CertIdentity{}, nil
}
