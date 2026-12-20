package db

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Same pinned image as compose and the schema tests.
const cancelTestImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"

// slowDial is how long opening a connection takes once a test makes dials
// slow. Through Docker Desktop's port forwarding it intermittently took 15 s
// or more (issue #85).
const slowDial = 6 * time.Second

var errBroken = errors.New("test: connection broken")

// testNet makes new connections slow, and existing ones fail to read, on
// request.
type testNet struct {
	slowDials  atomic.Bool
	breakReads atomic.Bool
}

type breakableConn struct {
	net.Conn
	n *testNet
}

func (c breakableConn) Read(b []byte) (int, error) {
	if c.n.breakReads.Load() {
		return 0, errBroken
	}
	return c.Conn.Read(b)
}

// pool opens a one-connection pool configured as Open configures it, over
// n's dialer.
func (n *testNet) pool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pc.MaxConns = 1
	dial := pc.ConnConfig.DialFunc
	pc.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if n.slowDials.Load() {
			select {
			case <-time.After(slowDial):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return breakableConn{Conn: c, n: n}, nil
	}
	configurePool(pc)
	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		n.slowDials.Store(false)
		n.breakReads.Store(false)
		pool.Close()
	})
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Regression tests for issue #85: a caller giving up must neither leave its
// transaction holding locks nor cost the pool its connection.
func TestCancelledCallsAgainstPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()

	ctr, err := tcpostgres.Run(ctx, cancelTestImage,
		tcpostgres.WithDatabase("mizan"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp").WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{Service: "payments", Actor: "customer:1"}

	// A probe session, connected while connecting is fast, that tries to
	// take the advisory lock the transaction under test held.
	lockFreeWithin := func(t *testing.T, limit time.Duration) {
		t.Helper()
		probe, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Close(ctx) }()
		start := time.Now()
		if _, err := probe.Exec(ctx, `SET lock_timeout = '3s'`); err != nil {
			t.Fatal(err)
		}
		if _, err := probe.Exec(ctx, `SELECT pg_advisory_lock(85)`); err != nil {
			t.Fatalf("lock still held %s after the call ended: %v", time.Since(start).Round(time.Millisecond), err)
		}
		if waited := time.Since(start); waited > limit {
			t.Fatalf("lock released only after %s, want within %s", waited.Round(time.Millisecond), limit)
		}
		if _, err := probe.Exec(ctx, `SELECT pg_advisory_unlock(85)`); err != nil {
			t.Fatal(err)
		}
	}

	// pgx gives up on a broken connection and cleans up in the background,
	// where it opens a new connection for a cancel request before closing
	// the old socket. Until then Postgres keeps the transaction, idle in
	// transaction, with its locks. That is what stalled the ledger.
	t.Run("a broken connection's transaction ends without waiting for a new connection", func(t *testing.T) {
		n := &testNet{}
		pool := n.pool(t, dsn)
		err := WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(85)`); err != nil {
				return err
			}
			n.slowDials.Store(true)
			n.breakReads.Store(true)
			_, err := tx.Exec(ctx, `SELECT 1`)
			return err
		})
		if err == nil {
			t.Fatal("WithIdentity succeeded on a broken connection")
		}
		lockFreeWithin(t, 2*time.Second)
	})

	// A cancelled call must not cost the pool its connection: replacing it
	// means opening a new one, which is exactly what can be slow.
	t.Run("a cancelled statement leaves the connection usable", func(t *testing.T) {
		n := &testNet{}
		pool := n.pool(t, dsn)
		var pidBefore, pidAfter uint32
		if err := WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidBefore)
		}); err != nil {
			t.Fatal(err)
		}

		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		time.AfterFunc(300*time.Millisecond, cancel)
		start := time.Now()
		err := WithIdentity(callCtx, pool, id, func(tx pgx.Tx) error {
			if _, err := tx.Exec(callCtx, `SELECT pg_advisory_xact_lock(85)`); err != nil {
				return err
			}
			_, err := tx.Exec(callCtx, `SELECT pg_sleep(30)`)
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled call returned %v, want context.Canceled", err)
		}
		if took := time.Since(start); took > cancelDeadline {
			t.Fatalf("the cancelled call took %s to return", took.Round(time.Millisecond))
		}
		lockFreeWithin(t, time.Second)

		// MaxConns is 1: the same backend means the same connection.
		if err := WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidAfter)
		}); err != nil {
			t.Fatalf("next call after the cancelled one: %v", err)
		}
		if pidAfter != pidBefore {
			t.Fatalf("the cancelled call cost the pool its connection (backend %d, then %d)", pidBefore, pidAfter)
		}
	})
}
