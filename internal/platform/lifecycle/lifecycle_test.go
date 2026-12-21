package lifecycle

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestHealthzIgnoresChecks(t *testing.T) {
	h := Handler([]Check{{"db", func(context.Context) error { return errors.New("down") }}}, time.Second)
	if code, _ := get(t, h, "/healthz"); code != 200 {
		t.Fatalf("healthz = %d", code)
	}
}

func TestReadyz(t *testing.T) {
	ok := Check{"cache", func(context.Context) error { return nil }}
	bad := Check{"db", func(context.Context) error { return errors.New("host=secret.internal refused") }}

	if code, _ := get(t, Handler([]Check{ok}, time.Second), "/readyz"); code != 200 {
		t.Fatalf("all healthy = %d", code)
	}
	code, body := get(t, Handler([]Check{ok, bad}, time.Second), "/readyz")
	if code != 503 || !strings.Contains(body, "db") || strings.Contains(body, "secret.internal") {
		t.Fatalf("got %d %q", code, body)
	}
}

func TestReadyzCheckTimeout(t *testing.T) {
	slow := Check{"slow", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	start := time.Now()
	code, _ := get(t, Handler([]Check{slow}, 20*time.Millisecond), "/readyz")
	if code != 503 || time.Since(start) > time.Second {
		t.Fatalf("code=%d after %v", code, time.Since(start))
	}
}

func listener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func fetch(t *testing.T, url string) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestRunServesThenShutsDownOnCancel(t *testing.T) {
	ln := listener(t)
	ctx, cancel := context.WithCancel(context.Background())
	var served, closed bool
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Options{
			Listener: ln,
			Serve:    func(ctx context.Context) error { served = true; <-ctx.Done(); return nil },
			OnShutdown: []func(context.Context) error{
				func(context.Context) error { closed = true; return nil },
			},
		})
	}()
	if code := fetch(t, "http://"+ln.Addr().String()+"/healthz"); code != 200 {
		t.Fatalf("healthz = %d", code)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return")
	}
	if !served || !closed {
		t.Fatalf("served=%v closed=%v", served, closed)
	}
}

func TestRunReturnsServeFailure(t *testing.T) {
	boom := errors.New("boom")
	err := run(context.Background(), Options{
		Listener: listener(t),
		Serve:    func(context.Context) error { return boom },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func TestRunStopsOnSIGTERM(t *testing.T) {
	ln := listener(t)
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), Options{Listener: ln}) }()
	fetch(t, "http://"+ln.Addr().String()+"/healthz") // server is up, signal handler installed
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no shutdown on SIGTERM")
	}
}

func TestRunShutdownDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Options{
			Listener:        listener(t),
			ShutdownTimeout: 50 * time.Millisecond,
			Serve:           func(context.Context) error { <-release; return nil }, // ignores ctx
		})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run ignored the shutdown deadline")
	}
}

func TestRunServesExtraHandlers(t *testing.T) {
	ln := listener(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Options{Listener: ln, Handlers: map[string]http.Handler{
			"/debug/vars": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		}})
	}()
	base := "http://" + ln.Addr().String()
	if code := fetch(t, base+"/debug/vars"); code != http.StatusTeapot {
		t.Errorf("/debug/vars = %d", code)
	}
	if code := fetch(t, base+"/healthz"); code != 200 {
		t.Errorf("/healthz = %d", code)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
