// Command cardnet runs the simulated card network: it dials the issuer over
// framed TCP with mutual TLS, notifies it of chargebacks over HTTPS, and
// takes scripted card journeys on a loopback-only control API. The health
// endpoints and expvar counters are on HTTP_ADDR. See internal/cardnet.
//
// Configuration (environment, with flags for the first two):
//
//	--seed / CARDNET_SEED         seed of the fault randomness, default 1
//	--cards / CARDNET_CARDS_FILE  optional JSON array of test cards to load:
//	                              token, pan (400000 prefix, Luhn), expiry YYMM
//	CARDNET_ISSUER_ADDR           issuer framed TCP address host:port (required)
//	CARDNET_ISSUER_NAME           name the issuer's certificate carries, default "cards"
//	CARDNET_NOTIFY_URL            issuer HTTPS base URL for chargebacks (required)
//	CONTROL_ADDR                  control API, default 127.0.0.1:8082; must be loopback
//	CARDNET_BUSINESS_DATE         initial business date YYYY-MM-DD, default today (UTC)
//	CARDNET_TIMEOUT               issuer answer timeout, default 3s
//	CARDNET_VALIDITY_DAYS         days an authorisation can be captured, default 7
//	CARDNET_STANDIN_LIMIT         stand-in approval limit in minor units, default 0
//	CARDNET_REVERSE_ON_TIMEOUT    "true" to send a 0400 after a stand-in, default false
//	TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE
//	                              the "simulators" certificate and the CA
//	HTTP_ADDR                     health endpoints and /debug/vars, default :8080
//	TRACING_ENDPOINT              OTLP/gRPC collector host:port; empty (default) = tracing off
//	LOG_LEVEL                     debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT              default 20s
//
// Fault counters are published as the expvar "cardnet_faults".
package main

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

type testCard struct {
	Token  string `json:"token"`
	PAN    string `json:"pan"`
	Expiry string `json:"expiry"`
}

type netConfig struct {
	Net         cardnet.Config
	Cards       []testCard
	ControlAddr string
	LogLevel    slog.Level
	HTTPAddr    string
	Shutdown    time.Duration
	Tracing     otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)
}

func loadConfig(args []string, lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (netConfig, error) {
	l := config.NewLoader(lookup, readFile)
	fs := flag.NewFlagSet("cardnet", flag.ContinueOnError)
	seed := fs.String("seed", l.Optional("CARDNET_SEED", "1"), "seed of the fault randomness")
	cfile := fs.String("cards", l.Optional("CARDNET_CARDS_FILE", ""), "test cards JSON file")
	if err := fs.Parse(args); err != nil {
		return netConfig{}, err
	}
	c := netConfig{
		ControlAddr: l.Optional("CONTROL_ADDR", "127.0.0.1:8082"),
		HTTPAddr:    l.Optional("HTTP_ADDR", ":8080"),
		Shutdown:    l.Duration("SHUTDOWN_TIMEOUT", 20*time.Second),
	}
	c.Net = cardnet.Config{
		IssuerAddr: l.Required("CARDNET_ISSUER_ADDR"),
		IssuerName: l.Optional("CARDNET_ISSUER_NAME", "cards"),
		NotifyURL:  l.Required("CARDNET_NOTIFY_URL"),
		TLS:        mtls.LoadFiles(l),
		Timeout:    l.Duration("CARDNET_TIMEOUT", 3*time.Second),
	}
	var problems []error
	var err error
	if c.Net.Seed, err = strconv.ParseInt(*seed, 10, 64); err != nil {
		problems = append(problems, errors.New("seed (want an integer)"))
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	if s := l.Optional("CARDNET_BUSINESS_DATE", ""); s != "" {
		if c.Net.BusinessDate, err = time.Parse("2006-01-02", s); err != nil {
			problems = append(problems, errors.New("CARDNET_BUSINESS_DATE (want YYYY-MM-DD)"))
		}
	}
	if c.Net.ValidityDays, err = strconv.Atoi(l.Optional("CARDNET_VALIDITY_DAYS", "7")); err != nil || c.Net.ValidityDays < 1 {
		problems = append(problems, errors.New("CARDNET_VALIDITY_DAYS (want a positive integer)"))
	}
	if c.Net.StandInLimit, err = strconv.ParseInt(l.Optional("CARDNET_STANDIN_LIMIT", "0"), 10, 64); err != nil || c.Net.StandInLimit < 0 {
		problems = append(problems, errors.New("CARDNET_STANDIN_LIMIT (want minor units, not negative)"))
	}
	if c.Net.ReverseOnTimeout, err = strconv.ParseBool(l.Optional("CARDNET_REVERSE_ON_TIMEOUT", "false")); err != nil {
		problems = append(problems, errors.New("CARDNET_REVERSE_ON_TIMEOUT (want true or false)"))
	}
	if *cfile != "" {
		if b, err := readFile(*cfile); err != nil {
			problems = append(problems, fmt.Errorf("cards file %q is unreadable", *cfile))
		} else if err := json.Unmarshal(b, &c.Cards); err != nil {
			problems = append(problems, errors.New("cards file is not a JSON array of cards"))
		}
	}
	if err := loopback(c.ControlAddr); err != nil {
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

// loopback insists the unauthenticated control API listens on a loopback IP.
func loopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("CONTROL_ADDR (want host:port)")
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return errors.New("CONTROL_ADDR must be a loopback IP such as 127.0.0.1: the control API has no authentication")
	}
	return nil
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cardnet:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	c, err := loadConfig(args, os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, "cardnet", c.Tracing, c.Net.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, "cardnet", c.LogLevel))
	slog.SetDefault(log)
	c.Net.Logger, c.Net.Tracing = log, tracing

	n, err := cardnet.New(c.Net)
	if err != nil {
		return err
	}
	defer n.Close()
	for _, k := range c.Cards {
		if _, err := n.AddCard(k.Token, k.PAN, k.Expiry); err != nil {
			return fmt.Errorf("card %q: %w", k.Token, err) // the error names the token, never the number
		}
	}
	expvar.Publish("cardnet_faults", expvar.Func(func() any { return n.Stats() }))

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            c.HTTPAddr,
		ShutdownTimeout: c.Shutdown,
		Logger:          log,
		Handlers:        map[string]http.Handler{"/debug/vars": expvar.Handler()},
		OnShutdown:      []func(context.Context) error{tracing.Shutdown},
		Serve: func(ctx context.Context) error {
			cln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.ControlAddr)
			if err != nil {
				return err
			}
			log.Info("cardnet listening", "control", cln.Addr().String(), "issuer", c.Net.IssuerAddr, "seed", c.Net.Seed, "cards", len(c.Cards))
			cs := &http.Server{Handler: n.ControlHandler(), ReadHeaderTimeout: 5 * time.Second}
			errc := make(chan error, 1)
			go func() { errc <- cs.Serve(cln) }()
			var first error
			select {
			case <-ctx.Done():
			case first = <-errc:
			}
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.Shutdown)
			defer cancel()
			_ = cs.Shutdown(sctx)
			if errors.Is(first, http.ErrServerClosed) {
				return nil
			}
			return first
		},
	})
}
