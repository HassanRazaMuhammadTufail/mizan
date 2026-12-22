// Command rail runs the simulated instant-payment rail: an mTLS API for
// pacs.008, pacs.004 and camt.053 on RAIL_ADDR, a fault-control API on
// CONTROL_ADDR (loopback only), and the health endpoints and expvar counters
// on HTTP_ADDR. See internal/rail for the semantics.
//
// Configuration (environment, with flags for the first two):
//
//	--seed / RAIL_SEED          seed of the fault randomness, default 1
//	--participants / RAIL_PARTICIPANTS_FILE
//	                            JSON array of participants: bic, name,
//	                            callback_url, optional reject, max_amount,
//	                            debit_cap, statement_readers (read-only
//	                            certificate names). BICs are test-and-training BICs.
//	RAIL_ADDR                   mutual-TLS listen address, default :8443
//	CONTROL_ADDR                control API, default 127.0.0.1:8081; must be loopback
//	RAIL_BUSINESS_DATE          initial business date YYYY-MM-DD, default today (UTC)
//	TLS_CERT_FILE, TLS_KEY_FILE, TLS_CA_FILE
//	                            the "simulators" certificate and the CA that
//	                            every participant's certificate chains to
//	HTTP_ADDR                   health endpoints and /debug/vars, default :8080
//	TRACING_ENDPOINT            OTLP/gRPC collector host:port; empty (default) = tracing
//	                            off, see docs/design/tracing.md
//	LOG_LEVEL                   debug, info, warn or error, default info
//	SHUTDOWN_TIMEOUT            default 20s
//
// Fault counters are published as the expvar "rail_faults".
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

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

type railConfig struct {
	Seed         int64
	Participants []rail.Participant
	Addr         string
	ControlAddr  string
	BusinessDate time.Time
	TLS          mtls.Files
	LogLevel     slog.Level
	HTTPAddr     string
	Shutdown     time.Duration
	Tracing      otel.Config // off unless TRACING_ENDPOINT is set (docs/design/tracing.md)
}

func loadConfig(args []string, lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (railConfig, error) {
	l := config.NewLoader(lookup, readFile)
	fs := flag.NewFlagSet("rail", flag.ContinueOnError)
	seedDefault := l.Optional("RAIL_SEED", "1")
	seed := fs.String("seed", seedDefault, "seed of the fault randomness")
	pfile := fs.String("participants", l.Optional("RAIL_PARTICIPANTS_FILE", ""), "participants JSON file")
	if err := fs.Parse(args); err != nil {
		return railConfig{}, err
	}
	c := railConfig{
		Addr:        l.Optional("RAIL_ADDR", ":8443"),
		ControlAddr: l.Optional("CONTROL_ADDR", "127.0.0.1:8081"),
		TLS:         mtls.LoadFiles(l),
		HTTPAddr:    l.Optional("HTTP_ADDR", ":8080"),
		Shutdown:    l.Duration("SHUTDOWN_TIMEOUT", 20*time.Second),
	}
	var problems []error
	var err error
	if c.Tracing, err = otel.LoadConfig(l); err != nil {
		problems = append(problems, err)
	}
	if c.Seed, err = strconv.ParseInt(*seed, 10, 64); err != nil {
		problems = append(problems, errors.New("seed (want an integer)"))
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	if *pfile == "" {
		problems = append(problems, errors.New("participants (or RAIL_PARTICIPANTS_FILE) is required"))
	} else if b, err := readFile(*pfile); err != nil {
		problems = append(problems, fmt.Errorf("participants file %q is unreadable", *pfile))
	} else if err := json.Unmarshal(b, &c.Participants); err != nil {
		problems = append(problems, errors.New("participants file is not a JSON array of participants"))
	}
	if s := l.Optional("RAIL_BUSINESS_DATE", ""); s != "" {
		if c.BusinessDate, err = time.Parse("2006-01-02", s); err != nil {
			problems = append(problems, errors.New("RAIL_BUSINESS_DATE (want YYYY-MM-DD)"))
		}
	}
	if err := loopback(c.ControlAddr); err != nil {
		problems = append(problems, err)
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
		fmt.Fprintln(os.Stderr, "rail:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	c, err := loadConfig(args, os.LookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	tracing, err := otel.Setup(ctx, "rail", c.Tracing, c.TLS)
	if err != nil {
		return err
	}
	log := logging.WithTrace(logging.New(os.Stdout, "rail", c.LogLevel))
	slog.SetDefault(log)

	r, err := rail.New(rail.Config{
		Participants: c.Participants, Seed: c.Seed, TLS: c.TLS,
		BusinessDate: c.BusinessDate, Logger: log, Tracing: tracing,
	})
	if err != nil {
		return err
	}
	defer r.Close()
	expvar.Publish("rail_faults", expvar.Func(func() any { return r.Stats() }))

	tcfg, err := mtls.ServerConfig(c.TLS)
	if err != nil {
		return err
	}
	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            c.HTTPAddr,
		ShutdownTimeout: c.Shutdown,
		Logger:          log,
		Handlers:        map[string]http.Handler{"/debug/vars": expvar.Handler()},
		OnShutdown:      []func(context.Context) error{tracing.Shutdown}, // after Serve has drained the callbacks
		Serve: func(ctx context.Context) error {
			lc := net.ListenConfig{}
			ln, err := lc.Listen(ctx, "tcp", c.Addr)
			if err != nil {
				return err
			}
			cln, err := lc.Listen(ctx, "tcp", c.ControlAddr)
			if err != nil {
				_ = ln.Close()
				return err
			}
			log.Info("rail listening", "addr", ln.Addr().String(), "control", cln.Addr().String(),
				"participants", len(c.Participants), "seed", c.Seed)
			rs := &http.Server{Handler: r.Handler(), TLSConfig: tcfg, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
			cs := &http.Server{Handler: r.ControlHandler(), ReadHeaderTimeout: 5 * time.Second}
			errc := make(chan error, 2)
			go func() { errc <- rs.ServeTLS(ln, "", "") }()
			go func() { errc <- cs.Serve(cln) }()
			var first error
			select {
			case <-ctx.Done():
			case first = <-errc:
			}
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.Shutdown)
			defer cancel()
			r.Close() // releases held (timeout-fault) requests before the servers drain
			_ = rs.Shutdown(sctx)
			_ = cs.Shutdown(sctx)
			if errors.Is(first, http.ErrServerClosed) {
				return nil
			}
			return first
		},
	})
}
