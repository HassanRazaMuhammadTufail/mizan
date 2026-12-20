package prove

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// LedgerControl kills and restarts a ledger that runs as its own process,
// for scenario 5 (ADR-008: the ledger killed in the middle of a transfer).
type LedgerControl interface {
	// Kill sends SIGKILL and waits for the process to be gone.
	Kill() error
	// Start starts the ledger unless it is running, and waits until it is
	// ready.
	Start(ctx context.Context) error
}

// BuildLedger builds ./cmd/ledger from repo into dir with the go command on
// PATH and returns the binary's path.
func BuildLedger(ctx context.Context, repo, dir string) (string, error) {
	out := filepath.Join(dir, "ledger")
	cmd := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-trimpath", "-o", out, "./cmd/ledger") //nolint:gosec // fixed arguments
	cmd.Dir = repo
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("prove: build ./cmd/ledger: %w: %s", err, buf.String())
	}
	return out, nil
}

// ledgerProc is the ledger binary run as a child process on fixed ports, so
// clients reconnect to the same address after a restart.
type ledgerProc struct {
	bin      string
	env      []string
	grpcAddr string
	httpAddr string
	logPath  string

	mu   sync.Mutex
	cmd  *exec.Cmd
	done chan struct{}
	logf *os.File
}

// freePort returns a port that was free a moment ago on 127.0.0.1.
func freePort() (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr, nil
}

func (l *ledgerProc) Start(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cmd != nil {
		return nil
	}
	if l.logf == nil {
		f, err := os.OpenFile(l.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		l.logf = f
	}
	// Not tied to ctx: the process outlives the call that starts it and
	// is stopped by Kill or Close.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), l.bin) //nolint:gosec // the ledger binary the harness built
	cmd.Env = l.env
	cmd.Stdout, cmd.Stderr = l.logf, l.logf
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("prove: start the ledger process: %w", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	l.cmd, l.done = cmd, done

	// Ready when /readyz answers 200 (the gRPC listener is opened just
	// before; a client that is early gets UNAVAILABLE and retries).
	hc := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-done:
			l.cmd, l.done = nil, nil
			return fmt.Errorf("prove: the ledger process exited during start-up; log: %s", l.tail())
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+l.httpAddr+"/readyz", nil)
		if resp, err := hc.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && l.grpcUp(ctx) {
				return nil
			}
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-done
			l.cmd, l.done = nil, nil
			return fmt.Errorf("prove: the ledger process was not ready in 30s; log: %s", l.tail())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (l *ledgerProc) grpcUp(ctx context.Context) bool {
	c, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "tcp", l.grpcAddr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func (l *ledgerProc) Kill() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cmd == nil {
		return nil
	}
	err := l.cmd.Process.Signal(syscall.SIGKILL)
	<-l.done
	l.cmd, l.done = nil, nil
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// Close kills the process for good.
func (l *ledgerProc) Close() {
	_ = l.Kill()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logf != nil {
		_ = l.logf.Close()
		l.logf = nil
	}
}

// tail returns the end of the process's log, for errors.
func (l *ledgerProc) tail() string {
	b, err := os.ReadFile(l.logPath)
	if err != nil {
		return err.Error()
	}
	if len(b) > 2000 {
		b = b[len(b)-2000:]
	}
	return string(b)
}
