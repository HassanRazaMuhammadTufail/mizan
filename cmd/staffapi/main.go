// Command staffapi runs the staff API (P6.3, docs/design/staff-api.md): the
// operations console's backend behind Kong's staff plane. It verifies each
// person's Keycloak access token itself, checks their realm roles against
// the role table, and calls the customers, payments, ledger and AML services
// over mutual TLS as itself, with x-mizan-actor: user:<sub>. It holds no data and
// no database.
//
// Configuration (environment):
//
//	GRPC_ADDR              gRPC listen address, default :9090
//	HTTP_ADDR              health endpoints, default :8080
//	TLS_CERT_FILE          the staff API's certificate (PEM); its name is the
//	TLS_KEY_FILE           service the backends see ("staffapi")
//	TLS_CA_FILE            the CA callers' and backends' certificates chain to
//	STAFF_ALLOWED_CALLERS  comma-separated service names that may call the staff
//	                       API (Kong's staff-plane client certificate), default "console"
//	STAFF_TOKEN_ISSUER     the realm's issuer, exactly as in the token's iss (required),
//	                       e.g. https://localhost:8543/realms/mizan-staff
//	STAFF_TOKEN_AUDIENCE   required in aud, default "mizan-staff-api"
//	STAFF_TOKEN_KEY_FILE   the realm's RS256 public key, PEM (required; the same file
//	                       Kong pins, .secrets/keycloak_realm_rsa.pub)
//	STAFF_TOKEN_MAX_LIFETIME  longest exp - iat accepted, default 5m, at most 15m
//	CUSTOMERS_ADDR, PAYMENTS_ADDR, LEDGER_ADDR, AML_ADDR  backends, host:port (required)
//	CUSTOMERS_SERVER_NAME, PAYMENTS_SERVER_NAME, LEDGER_SERVER_NAME, AML_SERVER_NAME
//	                       names their certificates must carry, default the service name
//	BACKEND_TIMEOUT        per backend call, default 10s
//	GRPC_INSECURE_FOR_TESTS  "true": plaintext both ways and the caller's service from
//	                       x-mizan-service (tokens are still verified). Tests only.
//	TRACING_ENDPOINT       OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                       docs/design/tracing.md
//	LOG_LEVEL              debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT       default 20s
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/staffapi"
)

const serviceName = "staffapi"

// maxLifetimeCeiling is the most STAFF_TOKEN_MAX_LIFETIME may be: Kong's
// customer-plane ceiling. Staff tokens live 5 minutes.
const maxLifetimeCeiling = 15 * time.Minute

type backend struct{ Addr, ServerName string }

type staffConfig struct {
	GRPCAddr, HTTPAddr string
	Insecure           bool
	TLS                mtls.Files
	Callers            []string
	Issuer, Audience   string
	Key                []byte
	MaxLifetime        time.Duration
	Customers          backend
	Payments           backend
	Ledger             backend
	Aml                backend
	BackendTimeout     time.Duration
	LogLevel           slog.Level
	ShutdownTimeout    time.Duration
	Tracing            otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)
}

func loadConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (staffConfig, error) {
	l := config.NewLoader(lookup, readFile)
	var problems []error
	c := staffConfig{
		GRPCAddr:        l.Optional("GRPC_ADDR", ":9090"),
		HTTPAddr:        l.Optional("HTTP_ADDR", ":8080"),
		Issuer:          l.Required("STAFF_TOKEN_ISSUER"),
		Audience:        l.Optional("STAFF_TOKEN_AUDIENCE", "mizan-staff-api"),
		MaxLifetime:     l.Duration("STAFF_TOKEN_MAX_LIFETIME", staffapi.DefaultMaxLifetime),
		BackendTimeout:  l.Duration("BACKEND_TIMEOUT", staffapi.DefaultBackendTimeout),
		ShutdownTimeout: l.Duration("SHUTDOWN_TIMEOUT", 20*time.Second),
		Customers:       backend{l.Required("CUSTOMERS_ADDR"), l.Optional("CUSTOMERS_SERVER_NAME", "customers")},
		Payments:        backend{l.Required("PAYMENTS_ADDR"), l.Optional("PAYMENTS_SERVER_NAME", "payments")},
		Ledger:          backend{l.Required("LEDGER_ADDR"), l.Optional("LEDGER_SERVER_NAME", "ledger")},
		Aml:             backend{l.Required("AML_ADDR"), l.Optional("AML_SERVER_NAME", "aml")},
	}
	insecure, err := strconv.ParseBool(l.Optional("GRPC_INSECURE_FOR_TESTS", "false"))
	if err != nil {
		problems = append(problems, errors.New("GRPC_INSECURE_FOR_TESTS (want true or false)"))
	}
	c.Insecure = insecure
	if c.Tracing, err = otel.LoadConfig(l); err != nil {
		problems = append(problems, err)
	}
	if !c.Insecure {
		c.TLS = mtls.LoadFiles(l)
	}
	for _, s := range strings.Split(l.Optional("STAFF_ALLOWED_CALLERS", "console"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			c.Callers = append(c.Callers, s)
		}
	}
	if len(c.Callers) == 0 {
		problems = append(problems, errors.New("STAFF_ALLOWED_CALLERS (want at least one service name)"))
	}
	if c.MaxLifetime > maxLifetimeCeiling {
		problems = append(problems, errors.New("STAFF_TOKEN_MAX_LIFETIME (at most 15m)"))
	}
	if !strings.HasPrefix(c.Issuer, "https://") && c.Issuer != "" {
		problems = append(problems, errors.New("STAFF_TOKEN_ISSUER (want an https:// issuer URL)"))
	}
	if keyFile := l.Required("STAFF_TOKEN_KEY_FILE"); keyFile != "" {
		b, err := readFile(keyFile)
		if err != nil {
			problems = append(problems, fmt.Errorf("STAFF_TOKEN_KEY_FILE (cannot read %q)", keyFile))
		}
		c.Key = b
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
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
	if err := run(context.Background(), os.LookupEnv, os.ReadFile); err != nil {
		fmt.Fprintln(os.Stderr, "staffapi:", err)
		os.Exit(1)
	}
}

// setup builds the gRPC server and the backend connections from cfg, both
// traced by tracing.
func setup(cfg staffConfig, log *slog.Logger, tracing *otel.Provider) (*grpc.Server, []*grpc.ClientConn, error) {
	key, err := staffapi.ParseRSAPublicKey(cfg.Key)
	if err != nil {
		return nil, nil, fmt.Errorf("STAFF_TOKEN_KEY_FILE: %w", err)
	}
	guard := &staffapi.Guard{
		Callers: cfg.Callers,
		Verifier: &staffapi.Verifier{
			Key: key, Issuer: cfg.Issuer, Audience: cfg.Audience, MaxLifetime: cfg.MaxLifetime,
		},
		Policy: staffapi.StaffPolicy(),
		Logger: log,
	}
	// The staff API is behind Kong: a caller outside the mesh cannot choose the
	// trace id or force sampling; the server starts its own trace and links.
	opts := staffapi.ServerOptions{Guard: guard, Extra: tracing.ServerOptions(otel.PublicEndpoint())}
	backendFiles := cfg.TLS
	if cfg.Insecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: gRPC is PLAINTEXT both ways and the calling service is taken from " +
			"the x-mizan-service header. Tokens are still verified. Tests only; never deploy this.")
		guard.Caller = staffapi.MetadataCaller
		backendFiles = mtls.Files{}
	} else {
		tcfg, err := mtls.ServerConfig(cfg.TLS)
		if err != nil {
			return nil, nil, err
		}
		opts.Credentials = credentials.NewTLS(tcfg)
		guard.Caller = staffapi.CertCaller
	}
	var conns []*grpc.ClientConn
	dial := func(b backend) (*grpc.ClientConn, error) {
		conn, err := staffapi.Dial(b.Addr, b.ServerName, backendFiles, tracing.DialOptions()...)
		if err == nil {
			conns = append(conns, conn)
		}
		return conn, err
	}
	closeAll := func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
	cc, err := dial(cfg.Customers)
	if err != nil {
		return nil, nil, err
	}
	pc, err := dial(cfg.Payments)
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	lc, err := dial(cfg.Ledger)
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	ac, err := dial(cfg.Aml)
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	srv := staffapi.NewServer(staffapi.Backends{
		Customers: customersv1.NewCustomerServiceClient(cc),
		Payments:  paymentsv1.NewPaymentServiceClient(pc),
		Ledger:    ledgerv1.NewLedgerServiceClient(lc),
		Aml:       amlv1.NewAmlServiceClient(ac),
	})
	srv.SetTimeout(cfg.BackendTimeout)
	return staffapi.NewGRPCServer(srv, opts), conns, nil
}

func run(ctx context.Context, lookup func(string) (string, bool), readFile func(string) ([]byte, error)) error {
	cfg, err := loadConfig(lookup, readFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, serviceName, cfg.Tracing, cfg.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, serviceName, cfg.LogLevel))
	slog.SetDefault(log)
	gs, conns, err := setup(cfg, log, tracing)
	if err != nil {
		return err
	}
	log.Info("staff token verification", "issuer", cfg.Issuer, "audience", cfg.Audience,
		"max_lifetime", cfg.MaxLifetime.String(), "callers", cfg.Callers)

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "mtls", !cfg.Insecure)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				<-ctx.Done()
				done := make(chan struct{})
				go func() { gs.GracefulStop(); close(done) }()
				select {
				case <-done:
				case <-time.After(cfg.ShutdownTimeout):
					gs.Stop()
				}
			}()
			err = gs.Serve(ln)
			if ctx.Err() != nil {
				<-stopped
				return nil
			}
			return err
		},
		OnShutdown: []func(context.Context) error{
			func(context.Context) error {
				for _, c := range conns {
					_ = c.Close()
				}
				return nil
			},
			tracing.Shutdown,
		},
	})
}
