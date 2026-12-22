// Command payments runs the payments service: the gRPC API on GRPC_ADDR,
// the health endpoints on HTTP_ADDR and, when a rail is configured, the
// rail's callback endpoint on RAIL_CALLBACK_ADDR. It moves money between
// Mizan customers (internal transfers) through the ledger, after checking
// KYC, status and limits with the customers service, and pays saved payees
// at other banks over the instant rail (the outbound saga).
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
//	CUSTOMER_TOKEN_ISSUER, CUSTOMER_TOKEN_AUDIENCE, CUSTOMER_TOKEN_KEY_FILE  required
//	                     under mutual TLS: calls
//	                     from the api certificate (Kong's customer plane) must carry
//	                     the customer's token, verified against this pinned key, and
//	                     x-mizan-actor must be customer:<its subject>.
//	                     Any caller that sends a customer actor must send its token.
//	                     CUSTOMER_TOKEN_MAX_LIFETIME is optional; see
//	                     internal/platform/usertoken
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required)
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	CUSTOMERS_ADDR       the customers service's gRPC address (required)
//	CUSTOMERS_SERVER_NAME  default "customers"
//	IDEMPOTENCY_LEASE    how long an attempt holds a key before a retry or recovery
//	                     may take it over, default 30s
//	CALL_TIMEOUT         bound on a transfer's work after its key is claimed, default 15s
//	RECOVERY_INTERVAL    how often stale payments are finished and unresolved outbound
//	                     payments are polled, default 30s
//
// Outbound payments (all optional; without RAIL_URL, CreateOutboundPayment
// answers RAIL_NOT_CONFIGURED). The rail is always reached over mutual TLS,
// with the TLS_* files above, also under GRPC_INSECURE_FOR_TESTS:
//
//	RAIL_URL             the rail's participant API, https://host:port
//	RAIL_SERVER_NAME     the name the rail's certificate must carry, default "simulators"
//	RAIL_BIC             Mizan's BIC as a rail participant (required with RAIL_URL)
//	RAIL_SETTLEMENT_ACCOUNT_ID  the ledger account of Mizan's position at the rail
//	                     (settlement:aani:AED), a UUID (required with RAIL_URL)
//	RAIL_SUBMIT_TIMEOUT  how long one pacs.008 submission may take before its outcome
//	                     is unknown, default 5s
//	RAIL_CALLBACK_ADDR   mutual-TLS listen address for the rail's pacs.002, default :8443
//	RAIL_PEER_NAME       the certificate name the callback accepts, default "simulators"
//	RAIL_SUSPENSE_ACCOUNT_ID  the ledger's suspense account (suspense:AED), a UUID: inbound
//	                     payments from a potential sanctions match wait there. Optional;
//	                     inbound payments are only stored (not credited) until it is set
//	                     and the customers service can resolve IBANs (see below)
//	COUNTERPARTY_REF_KEY(_FILE)  the key events name an account at another bank with:
//	                     HMAC-SHA256(key, IBAN), never the IBAN (docs/design/events.md).
//	                     At least 32 characters, the same in every replica and kept
//	                     across restarts (secret; required with RAIL_URL)
//
// Payees and screening:
//
//	SCREENING_UN_LIST    path of the UN consolidated sanctions list (XML). Without it
//	                     AddPayee answers SCREENING_NOT_CONFIGURED and inbound payments
//	                     are stored, not credited. The list is read once at start.
//	PAYEE_COOLING_OFF    how long after it was added a payee can first be paid, default 1h
//
// Fraud rules (internal/fraud, docs/design/fraud-rules.md). They always run;
// the thresholds are fraud.DefaultConfig() except:
//
//	FRAUD_NEW_PAYEE_CAP  most a customer may pay, in minor units, to payees younger
//	                     than a day, together, default 1000000 (10,000 AED)
//	FRAUD_STEP_UP_TTL    how long after a step-up refusal its confirmation is
//	                     accepted, default 10m
//	FRAUD_MOCK_STEP_UP   "true" wires the mocked step-up (fraud.MockStepUp): the
//	                     answer to every challenge is FRAUD_MOCK_STEP_UP_CODE.
//	                     Local runs only; default false, and then step-up refusals
//	                     cannot be passed.
//	FRAUD_MOCK_STEP_UP_CODE  4 to 12 digits, required with FRAUD_MOCK_STEP_UP
//
// Inbound pacs.008 are recorded, the payer's name is screened, the account is
// looked up by IBAN at the customers service (ResolveAccount), and the money is
// credited to the customer, held in suspense (potential sanctions match) or
// returned with a pacs.004. That needs RAIL_URL, RAIL_SUSPENSE_ACCOUNT_ID and
// SCREENING_UN_LIST. Without any one of them this command warns at start and
// only stores inbound payments; recovery decides them once it is set.
//
// Events (payment.settled on payments.events.v1, docs/design/events.md):
//
//	OUTBOX_DATABASE_URL(_FILE)  Postgres DSN of a mizan_payments_publisher login,
//	                     sslmode=verify-full (secret). With KAFKA_BROKERS, runs the
//	                     outbox publisher; with neither, publishing is off and events
//	                     wait in payments.outbox
//	KAFKA_BROKERS        comma-separated seed brokers, host:port
//	KAFKA_SERVER_NAME    the name the broker's certificate must carry, default "kafka"
//
//	TRACING_ENDPOINT     OTLP/gRPC collector host:port; empty (default) = tracing off, see
//	                     docs/design/tracing.md for TRACING_SAMPLE_RATIO and the rest
//	LOG_LEVEL            debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT     default 20s
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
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

	// Rail is zero when RAIL_URL is unset: no outbound payments.
	Rail railConfig

	ScreeningUNList string
	PayeeCoolingOff time.Duration

	Fraud fraudConfig

	// CounterpartyRefKey names accounts at other banks in events; set
	// whenever the rail is.
	CounterpartyRefKey string
	// Publisher sends payments.outbox to Kafka; off unless configured.
	Publisher publisherConfig

	// Tracing is off unless TRACING_ENDPOINT is set (docs/design/tracing.md).
	Tracing otel.Config

	// CustomerTokens verifies the customer's token on the customer plane
	// (defence in depth behind Kong). Required under mutual TLS.
	CustomerTokens *usertoken.Verifier
}

type fraudConfig struct {
	Rules     fraud.Config
	StepUpTTL time.Duration
	// MockStepUpCode is set only when FRAUD_MOCK_STEP_UP is true.
	MockStepUpCode string
}

var stepUpCode = regexp.MustCompile(`^[0-9]{4,12}$`)

type railConfig struct {
	URL           string
	ServerName    string
	PeerName      string
	CallbackAddr  string
	SubmitTimeout time.Duration
	TLS           mtls.Files
	Service       service.RailConfig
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
		v, err := usertoken.LoadCustomerVerifier(l, readFile)
		if err != nil {
			problems = append(problems, err)
		}
		c.CustomerTokens = v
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
	c.ScreeningUNList = l.Optional("SCREENING_UN_LIST", "")
	c.PayeeCoolingOff = duration("PAYEE_COOLING_OFF", "1h", 0)
	c.Fraud.Rules = fraud.DefaultConfig()
	if v, err := strconv.ParseInt(l.Optional("FRAUD_NEW_PAYEE_CAP", "1000000"), 10, 64); err != nil || v <= 0 {
		problems = append(problems, errors.New("FRAUD_NEW_PAYEE_CAP (want a positive amount in minor units)"))
	} else {
		c.Fraud.Rules.NewPayeeCap.Cap = v
	}
	if err := c.Fraud.Rules.Validate(); err != nil {
		problems = append(problems, fmt.Errorf("fraud rules: %w", err))
	}
	c.Fraud.StepUpTTL = duration("FRAUD_STEP_UP_TTL", "10m", time.Second)
	if boolean("FRAUD_MOCK_STEP_UP") {
		c.Fraud.MockStepUpCode = l.Optional("FRAUD_MOCK_STEP_UP_CODE", "")
		if !stepUpCode.MatchString(c.Fraud.MockStepUpCode) {
			problems = append(problems, errors.New("FRAUD_MOCK_STEP_UP_CODE (want 4 to 12 digits with FRAUD_MOCK_STEP_UP)"))
		}
	}
	if c.Rail.URL = l.Optional("RAIL_URL", ""); c.Rail.URL != "" {
		c.Rail.ServerName = l.Optional("RAIL_SERVER_NAME", "simulators")
		c.Rail.PeerName = l.Optional("RAIL_PEER_NAME", "simulators")
		c.Rail.CallbackAddr = l.Optional("RAIL_CALLBACK_ADDR", ":8443")
		c.Rail.SubmitTimeout = duration("RAIL_SUBMIT_TIMEOUT", "5s", 100*time.Millisecond)
		if c.Insecure {
			c.Rail.TLS = mtls.LoadFiles(l)
		} else {
			c.Rail.TLS = c.TLS
		}
		// The pacs.008 debtor is the customer, from the customers service
		// per payment (issue #128); the bank appears only as debtor agent.
		c.Rail.Service = service.RailConfig{BIC: l.Required("RAIL_BIC")}
		if s := l.Required("RAIL_SETTLEMENT_ACCOUNT_ID"); s != "" {
			id, err := uuid.Parse(s)
			if err != nil || id == uuid.Nil {
				problems = append(problems, errors.New("RAIL_SETTLEMENT_ACCOUNT_ID (want a UUID)"))
			}
			c.Rail.Service.SettlementAccountID = id
		}
		if c.CounterpartyRefKey = l.Secret("COUNTERPARTY_REF_KEY"); c.CounterpartyRefKey != "" &&
			len(c.CounterpartyRefKey) < store.MinCounterpartyKeyLen {
			problems = append(problems, fmt.Errorf("COUNTERPARTY_REF_KEY (want at least %d characters)", store.MinCounterpartyKeyLen))
		}
		if s := l.Optional("RAIL_SUSPENSE_ACCOUNT_ID", ""); s != "" {
			id, err := uuid.Parse(s)
			if err != nil || id == uuid.Nil {
				problems = append(problems, errors.New("RAIL_SUSPENSE_ACCOUNT_ID (want a UUID)"))
			}
			c.Rail.Service.SuspenseAccountID = id
		}
		if c.Rail.SubmitTimeout >= c.CallTimeout && c.CallTimeout >= time.Second {
			problems = append(problems, errors.New("RAIL_SUBMIT_TIMEOUT (must be shorter than CALL_TIMEOUT)"))
		}
	}
	if c.CallTimeout >= c.Lease && c.Lease >= time.Second {
		problems = append(problems, errors.New("CALL_TIMEOUT (must be shorter than IDEMPOTENCY_LEASE, or a slow attempt could be taken over while it runs)"))
	}

	pub, perr := loadPublisherConfig(l, lookup)
	if perr != nil {
		problems = append(problems, perr)
	}
	c.Publisher = pub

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
	tracing, err := otel.Setup(ctx, cfg.Name, pc.Tracing, pc.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, pc.LogLevel))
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
	ledger, ledgerConn, err := ledgerclient.Dial(pc.LedgerAddr, ledgerCreds, tracing.DialOptions()...)
	if err != nil {
		return err
	}
	defer func() { _ = ledgerConn.Close() }()
	customers, customersConn, err := customersclient.Dial(pc.CustomersAddr, customersCreds, tracing.DialOptions()...)
	if err != nil {
		return err
	}
	defer func() { _ = customersConn.Close() }()

	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}
	var storeOpts []store.Option
	if pc.CounterpartyRefKey != "" {
		storeOpts = append(storeOpts, store.WithCounterpartyKey([]byte(pc.CounterpartyRefKey)))
	}
	st, err := store.New(pool, storeOpts...)
	if err != nil {
		pool.Close()
		return err
	}
	deps := service.Deps{Store: st, Ledger: ledger, Identity: identity,
		Logger: log, Lease: pc.Lease, CallTimeout: pc.CallTimeout, PayeeCoolingOff: pc.PayeeCoolingOff,
		StepUpTTL: pc.Fraud.StepUpTTL}
	if deps.Fraud, deps.StepUp, err = fraudDeps(pc.Fraud, st); err != nil {
		pool.Close()
		return err
	}
	if deps.StepUp != nil {
		log.Warn("FRAUD_MOCK_STEP_UP is set: step-up is mocked with a fixed code; never in production")
	}
	log.Info("fraud rules loaded", "config_version", pc.Fraud.Rules.Version())
	if err := customersDeps(&deps, pc, customers, log); err != nil {
		pool.Close()
		return err
	}
	if pc.ScreeningUNList == "" {
		log.Warn("SCREENING_UN_LIST is not set: payees cannot be added")
	}
	var callback *http.Server
	if pc.Rail.URL != "" {
		rc, cb, err := railTransport(pc.Rail, tracing)
		if err != nil {
			pool.Close()
			return err
		}
		deps.Rail, deps.RailConfig, callback = rc, pc.Rail.Service, cb
	} else {
		log.Warn("RAIL_URL is not set: outbound payments are disabled")
	}
	svc, err := service.New(deps)
	if err != nil {
		pool.Close()
		return err
	}
	if svc.InboundEnabled() {
		log.Info("inbound payments are credited")
	} else {
		log.Warn("inbound payments are stored, not credited", "missing", inboundMissing(pc))
	}
	if callback != nil {
		// The rail sends the submission's trace context back with the
		// callback, so settling is in the payment's own trace.
		callback.Handler = tracing.HTTPHandler(svc.RailCallbackHandler(pc.Rail.PeerName), "POST /")
	}
	go svc.RunRecovery(ctx, pc.RecoveryEvery)
	opts.Reflection, opts.Logger = pc.Reflection, log
	// Payments is behind Kong: a caller outside the mesh cannot choose the
	// trace id or force sampling; the server starts its own trace and links.
	opts.Extra = tracing.ServerOptions(otel.PublicEndpoint())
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
			callbackErr := make(chan error, 1)
			if callback != nil {
				cln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", callback.Addr)
				if err != nil {
					_ = ln.Close()
					return err
				}
				log.Info("rail callback listening", "addr", cln.Addr().String())
				go func() { callbackErr <- callback.ServeTLS(cln, "", "") }()
				go func() {
					<-ctx.Done()
					sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
					defer cancel()
					_ = callback.Shutdown(sctx)
				}()
				go func() {
					// A callback server that dies stops the gRPC server too, so
					// lifecycle sees the failure.
					if err := <-callbackErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
						log.Error("rail callback server failed", "error", err)
						srv.Server.Stop()
					}
				}()
			}
			// The outbox publisher stops with the server, whichever ends
			// first; it carries each event's stored trace into Kafka.
			pctx, stopPublisher := context.WithCancel(ctx)
			defer stopPublisher()
			publisherDone, err := startPublisher(pctx, store.Schema, pc.Publisher, pc.TLS, pc.Insecure, tracing.TracerProvider(), log)
			if err != nil {
				_ = ln.Close()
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
			stopPublisher()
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

// customersDeps wires what the service asks of the customers service, the
// account lookup inbound payments need included, and the sanctions list, if
// one is configured. A configured list that cannot be read is an error.
func customersDeps(d *service.Deps, pc paymentsConfig, customers *customersclient.Client, log *slog.Logger) error {
	d.Customers, d.Accounts = customers, service.NewAccountResolver(customers)
	if pc.ScreeningUNList == "" {
		return nil
	}
	list, err := sanctions.LoadUNFile(pc.ScreeningUNList, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		return err
	}
	log.Info("sanctions list loaded", "version", list.Version())
	d.Sanctions = list
	return nil
}

// inboundMissing names the settings without which inbound payments are
// stored, not credited.
func inboundMissing(pc paymentsConfig) []string {
	var out []string
	if pc.Rail.URL == "" {
		out = append(out, "RAIL_URL")
	}
	if pc.Rail.Service.SuspenseAccountID == uuid.Nil {
		out = append(out, "RAIL_SUSPENSE_ACCOUNT_ID")
	}
	if pc.ScreeningUNList == "" {
		out = append(out, "SCREENING_UN_LIST")
	}
	return out
}

// railTransport builds the rail client and the callback server, both
// mutual TLS with the payments certificate: the client verifies the rail's
// certificate (RAIL_SERVER_NAME), the callback requires a client
// certificate and the handler accepts only RAIL_PEER_NAME.
// fraudDeps builds the fraud engine over payments' own history and, when
// asked, the mocked step-up with a key drawn for this process.
func fraudDeps(fc fraudConfig, st service.Store) (fraud.Decider, fraud.StepUpVerifier, error) {
	eng, err := fraud.New(fc.Rules, service.NewFraudHistory(st, fc.Rules.MaxHistory))
	if err != nil {
		return nil, nil, err
	}
	if fc.MockStepUpCode == "" {
		return eng, nil, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, nil, err
	}
	return eng, fraud.MockStepUp{Key: key, Code: fc.MockStepUpCode}, nil
}

func railTransport(rc railConfig, tracing *otel.Provider) (*railclient.Client, *http.Server, error) {
	ctls, err := mtls.ClientConfig(rc.TLS, rc.ServerName)
	if err != nil {
		return nil, nil, err
	}
	client, err := railclient.New(rc.URL, ctls, rc.SubmitTimeout, tracing.HTTPTransport)
	if err != nil {
		return nil, nil, err
	}
	stls, err := mtls.ServerConfig(rc.TLS)
	if err != nil {
		return nil, nil, err
	}
	return client, &http.Server{Addr: rc.CallbackAddr, TLSConfig: stls, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}, nil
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
	if v := pc.CustomerTokens; v != nil {
		log.Info("customer plane: the customer token is verified again", "issuer", v.Issuer, "audience", v.Audience, "max_lifetime", v.MaxLifetime)
	} else {
		log.Error("customer plane: no customer token verifier; every customer-plane call will be refused")
	}
	return opts, service.CertIdentity{CustomerTokens: pc.CustomerTokens}, nil
}
