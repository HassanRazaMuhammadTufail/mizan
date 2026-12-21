// Package lifecycle runs a service until it is told to stop, then shuts it
// down within a deadline. It also serves the two health endpoints:
//
//	/healthz  the process is up (liveness); never touches dependencies
//	/readyz   every registered Check passes (readiness), e.g. a pool ping
package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Check is a named readiness probe.
type Check struct {
	Name string
	Fn   func(context.Context) error
}

// Options configures Run.
type Options struct {
	Addr            string        // health server address, e.g. ":8080"
	Listener        net.Listener  // optional; used instead of Addr (tests)
	ShutdownTimeout time.Duration // default 20s
	CheckTimeout    time.Duration // per readiness check, default 2s
	Logger          *slog.Logger  // default slog.Default()
	Checks          []Check
	// Handlers are extra paths served next to the health endpoints, for
	// example "/debug/vars": expvar.Handler(). Optional.
	Handlers map[string]http.Handler

	// Serve is the service's own work (a gRPC server, a relay loop). It
	// should return when ctx is cancelled. Optional.
	Serve func(ctx context.Context) error
	// OnShutdown runs after the servers stop, in order, sharing the
	// shutdown deadline (e.g. closing the database pool).
	OnShutdown []func(ctx context.Context) error
}

// Run blocks until SIGINT or SIGTERM, ctx is cancelled, or Serve or the
// health server fails, then shuts everything down. It returns the first
// failure; a clean signal-triggered stop returns nil.
func Run(ctx context.Context, o Options) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, o)
}

func run(ctx context.Context, o Options) error {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = 20 * time.Second
	}
	if o.CheckTimeout <= 0 {
		o.CheckTimeout = 2 * time.Second
	}

	ln := o.Listener
	if ln == nil {
		var err error
		if ln, err = (&net.ListenConfig{}).Listen(ctx, "tcp", o.Addr); err != nil {
			return err
		}
	}
	handler := Handler(o.Checks, o.CheckTimeout)
	if len(o.Handlers) > 0 {
		mux := http.NewServeMux()
		mux.Handle("/", handler)
		for path, h := range o.Handlers {
			mux.Handle(path, h)
		}
		handler = mux
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second, // gosec G112: slowloris
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(ln) }()
	pending := 1
	if o.Serve != nil {
		go func() { errc <- o.Serve(ctx) }()
		pending++
	}
	o.Logger.Info("service started", "addr", ln.Addr().String())

	var first error
	select {
	case <-ctx.Done():
		o.Logger.Info("shutdown requested")
	case err := <-errc:
		pending--
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			first = err
		}
	}

	// Shutdown gets its own deadline: ctx is already cancelled.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && first == nil {
		first = err
	}
	// Wait for Serve (and the HTTP goroutine) to finish, within the deadline.
	// Serve sees the cancelled ctx; when we stopped because Serve failed, ctx
	// is still live, which is fine: it has already returned.
drain:
	for ; pending > 0; pending-- {
		select {
		case err := <-errc:
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) && first == nil {
				first = err
			}
		case <-sctx.Done():
			if first == nil {
				first = sctx.Err()
			}
			break drain
		}
	}
	for _, f := range o.OnShutdown {
		if err := f(sctx); err != nil && first == nil {
			first = err
		}
	}
	o.Logger.Info("service stopped")
	return first
}

// Handler serves /healthz and /readyz.
func Handler(checks []Check, timeout time.Duration) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		var failed []string
		for _, c := range checks {
			cctx, cancel := context.WithTimeout(r.Context(), timeout)
			err := c.Fn(cctx)
			cancel()
			if err != nil {
				failed = append(failed, c.Name)
			}
		}
		if len(failed) > 0 {
			// Names only: error text can carry hostnames or DSN fragments.
			sort.Strings(failed)
			http.Error(w, "not ready: "+strings.Join(failed, ", "), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	return mux
}
