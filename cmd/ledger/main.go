// Command ledger runs the ledger service: the gRPC API on GRPC_ADDR and the
// health endpoints on HTTP_ADDR.
//
// Configuration (environment):
//
//	MIZAN_SERVICE        this service's name, normally "ledger" (required)
//	DATABASE_URL(_FILE)  Postgres DSN of a mizan_ledger_app login, sslmode=verify-full (secret)
//	GRPC_ADDR            gRPC listen address, default :9090
//	HTTP_ADDR            health endpoints, default :8080
//	GRPC_REFLECTION      "true" to expose gRPC reflection, default false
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

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/config"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/lifecycle"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// ledgerConfig is what the ledger needs beyond config.Service.
type ledgerConfig struct {
	GRPCAddr   string
	Reflection bool
	LogLevel   slog.Level
}

func loadLedgerConfig(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (ledgerConfig, error) {
	l := config.NewLoader(lookup, readFile)
	c := ledgerConfig{GRPCAddr: l.Optional("GRPC_ADDR", ":9090")}
	if err := l.Err(); err != nil {
		return c, err
	}
	var problems []error
	refl, err := strconv.ParseBool(l.Optional("GRPC_REFLECTION", "false"))
	if err != nil {
		problems = append(problems, errors.New("GRPC_REFLECTION (want true or false)"))
	}
	c.Reflection = refl
	if err := c.LogLevel.UnmarshalText([]byte(l.Optional("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, errors.New("LOG_LEVEL (want debug, info, warn or error)"))
	}
	if len(problems) > 0 {
		return c, fmt.Errorf("config: invalid: %w", errors.Join(problems...))
	}
	return c, nil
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
	log := logging.New(os.Stdout, cfg.Name, lc.LogLevel)
	slog.SetDefault(log)

	pool, err := db.Open(ctx, db.Config{DSN: cfg.DatabaseURL})
	if err != nil {
		return err
	}

	svc := service.New(store.New(pool), service.MetadataIdentity{}, log)
	srv := service.NewGRPCServer(svc, service.ServerOptions{Reflection: lc.Reflection, Logger: log})

	return lifecycle.Run(ctx, lifecycle.Options{
		Addr:            cfg.HTTPAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
		Checks:          []lifecycle.Check{{Name: "postgres", Fn: pool.Ping}},
		Serve: func(ctx context.Context) error {
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", lc.GRPCAddr)
			if err != nil {
				return err
			}
			log.Info("grpc listening", "addr", ln.Addr().String(), "reflection", lc.Reflection)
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
