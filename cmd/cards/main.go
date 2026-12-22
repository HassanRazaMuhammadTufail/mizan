// Command cards runs Mizan's card issuer processing (P7.4): the framed
// ISO 8583 listener the card network sends authorisations, captures,
// reversals, refunds and stand-in advices to, and the HTTPS endpoint it
// posts chargebacks to. Both require mutual TLS 1.3 and serve only the
// network's certificate. Money moves through the ledger; card numbers are
// looked up in the card vault (tokenizer side only) and never stored or
// logged. See docs/design/card-processing.md.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "cards" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a login in mizan_cards_app and
//	                     mizan_cards_tokenizer, sslmode=verify-full (secret)
//	HTTP_ADDR            health endpoints, default :8080
//	ISO_ADDR             the network's framed ISO 8583 listener, default :8583
//	CHARGEBACK_ADDR      HTTPS for POST /v1/chargebacks, default :8443
//	TLS_CERT_FILE        the service's certificate (PEM), presented to the
//	                     network and to the ledger (required)
//	TLS_KEY_FILE         its private key (PEM)
//	TLS_CA_FILE          the CA every peer's certificate must chain to
//	NETWORK_NAME         the name the network's certificate carries, default "simulators"
//	LEDGER_ADDR          the ledger's gRPC address, host:port (required)
//	LEDGER_SERVER_NAME   the name the ledger's certificate must carry, default "ledger"
//	GRPC_INSECURE_FOR_TESTS  "true" dials the ledger in plaintext with header
//	                     identities. Tests only; the network side is always mTLS.
//	OPENBAO_ADDR         OpenBao, for transit keys cards-pan and cards-index (required)
//	OPENBAO_TOKEN(_FILE) a token with the cards-tokenize policy only (secret)
//	OPENBAO_TIMEOUT      default 5s
//	OPENBAO_ALLOW_PLAINTEXT  "true" for the local dev-mode OpenBao only
//	CARDS_SETTLEMENT_ACCOUNT_ID  ledger id of settlement:cards:AED (required)
//	CARDS_SUSPENSE_ACCOUNT_ID    ledger id of suspense:AED (required)
//	AUTH_VALIDITY        how long a hold lasts, default 192h (7 days + 1)
//	EXCHANGE_TIMEOUT     bound on one network exchange, default 10s
//	RECOVERY_INTERVAL    how often pending card work is finished, default 30s
//	OUTBOX_DATABASE_URL(_FILE)  Postgres DSN of a mizan_cards_publisher login,
//	                     sslmode=verify-full (secret). With KAFKA_BROKERS, runs the
//	                     outbox publisher; with neither, publishing is off and events
//	                     wait in cards.outbox (docs/design/events.md)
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
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/credentials"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/processing"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

type cardsConfig struct {
	ISOAddr        string
	ChargebackAddr string
	TLS            mtls.Files
	NetworkName    string
	LogLevel       slog.Level

	LedgerAddr       string
	LedgerServerName string
	LedgerInsecure   bool

	Transit envelope.TransitConfig

	Settlement, Suspense uuid.UUID
	AuthValidity         time.Duration
	ExchangeTimeout      time.Duration
	RecoveryEvery        time.Duration

	Publisher publisherConfig

	// Tracing is off unless TRACING_ENDPOINT is set (docs/design/tracing.md).
	Tracing otel.Config
}

func loadCardsConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (cardsConfig, error) {
	l := config.NewLoader(lookup, readFile)
	var problems []error
	c := cardsConfig{
		ISOAddr: l.Optional("ISO_ADDR", ":8583"), ChargebackAddr: l.Optional("CHARGEBACK_ADDR", ":8443"),
		TLS: mtls.LoadFiles(l), NetworkName: l.Optional("NETWORK_NAME", "simulators"),
		LedgerAddr: l.Required("LEDGER_ADDR"), LedgerServerName: l.Optional("LEDGER_SERVER_NAME", "ledger"),
	}
	ins, err := strconv.ParseBool(l.Optional("GRPC_INSECURE_FOR_TESTS", "false"))
	if err != nil {
		problems = append(problems, errors.New("GRPC_INSECURE_FOR_TESTS (want true or false)"))
	}
	c.LedgerInsecure = ins
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	c.Transit = envelope.TransitConfig{
		Addr: l.Required("OPENBAO_ADDR"), Token: l.Secret("OPENBAO_TOKEN"), PIIKey: tokens.PANKey, IndexKey: tokens.IndexKey,
		Timeout: l.Duration("OPENBAO_TIMEOUT", 5*time.Second), AllowPlaintext: l.Optional("OPENBAO_ALLOW_PLAINTEXT", "false") == "true",
	}
	id := func(name string) uuid.UUID {
		v := l.Required(name)
		if v == "" {
			return uuid.Nil
		}
		u, err := uuid.Parse(v)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s (want a UUID)", name))
		}
		return u
	}
	c.Settlement, c.Suspense = id("CARDS_SETTLEMENT_ACCOUNT_ID"), id("CARDS_SUSPENSE_ACCOUNT_ID")
	duration := func(name, def string, least time.Duration) time.Duration {
		d, err := time.ParseDuration(l.Optional(name, def))
		if err != nil || d < least {
			problems = append(problems, fmt.Errorf("%s (want a duration of at least %s, such as %s)", name, least, def))
		}
		return d
	}
	c.AuthValidity = duration("AUTH_VALIDITY", "192h", time.Hour)
	c.ExchangeTimeout = duration("EXCHANGE_TIMEOUT", "10s", time.Second)
	c.RecoveryEvery = duration("RECOVERY_INTERVAL", "30s", time.Second)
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
		fmt.Fprintln(os.Stderr, "cards:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	cc, err := loadCardsConfig(os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, cfg.Name, cc.Tracing, cc.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, cc.LogLevel))
	slog.SetDefault(log)

	serverTLS, err := mtls.ServerConfig(cc.TLS)
	if err != nil {
		return err
	}
	var ledgerCreds credentials.TransportCredentials
	if cc.LedgerInsecure {
		log.Warn("GRPC_INSECURE_FOR_TESTS=true: the ledger is dialled in PLAINTEXT. Tests only; never deploy this.")
	} else {
		tcfg, err := mtls.ClientConfig(cc.TLS, cc.LedgerServerName)
		if err != nil {
			return err
		}
		ledgerCreds = credentials.NewTLS(tcfg)
	}
	ledger, ledgerConn, err := ledgerclient.Dial(cc.LedgerAddr, ledgerCreds, cfg.Name, tracing.DialOptions()...)
	if err != nil {
		return err
	}
	defer func() { _ = ledgerConn.Close() }()

	const inFlight = 8
	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL, MaxConns: 2*inFlight + 4})
	if err != nil {
		return err
	}
	st, err := store.New(pool)
	if err != nil {
		pool.Close()
		return err
	}
	transit, err := envelope.NewTransit(cc.Transit)
	if err != nil {
		pool.Close()
		return err
	}
	tokStore, err := tokens.NewPostgres(pool, "cards")
	if err != nil {
		pool.Close()
		return err
	}
	vault, err := tokens.NewTokenizer(transit, transit, tokStore, tokens.Config{Logger: log})
	if err != nil {
		pool.Close()
		return err
	}
	eng, err := processing.New(st, vault, ledger, processing.Config{SettlementAccount: cc.Settlement,
		SuspenseAccount: cc.Suspense, AuthValidity: cc.AuthValidity, Network: cc.NetworkName, Logger: log, MaxInFlight: inFlight})
	if err != nil {
		pool.Close()
		return err
	}
	go eng.RunRecovery(ctx, cc.RecoveryEvery)

	isoLn := processing.NewListener(eng, serverTLS, cc.ExchangeTimeout)
	cb := &http.Server{Addr: cc.ChargebackAddr, Handler: tracing.HTTPHandler(eng.ChargebackHandler(), "POST /v1/chargebacks"), TLSConfig: serverTLS,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr: cfg.HTTPAddr, ShutdownTimeout: cfg.ShutdownTimeout, Logger: log,
		Checks: []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cc.ISOAddr)
			if err != nil {
				return err
			}
			cln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cc.ChargebackAddr)
			if err != nil {
				_ = ln.Close()
				return err
			}
			pctx, stopPublisher := context.WithCancel(ctx)
			publisherDone, err := startPublisher(pctx, store.Schema, cc.Publisher, cc.TLS, cc.LedgerInsecure, tracing.TracerProvider(), log)
			if err != nil {
				stopPublisher()
				_, _ = ln.Close(), cln.Close()
				return err
			}
			defer func() { stopPublisher(); <-publisherDone }()
			log.Info("card network listeners", "iso", ln.Addr().String(), "chargebacks", cln.Addr().String(), "network", cc.NetworkName)
			errc := make(chan error, 2)
			go func() { errc <- isoLn.Serve(ln) }()
			go func() {
				if err := cb.ServeTLS(cln, "", ""); !errors.Is(err, http.ErrServerClosed) {
					errc <- err
					return
				}
				errc <- nil
			}()
			select {
			case <-ctx.Done():
			case err = <-errc:
			}
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
			defer cancel()
			_ = cb.Shutdown(sctx)
			_ = isoLn.Close()
			if ctx.Err() != nil {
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
