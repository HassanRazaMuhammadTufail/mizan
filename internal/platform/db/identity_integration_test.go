package db_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Same pinned image as compose and the schema tests.
const pgImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"

func TestWithIdentityAgainstPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()

	ctr, err := tcpostgres.Run(ctx, pgImage,
		tcpostgres.WithDatabase("mizan"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		// WithWaitStrategy replaces BasicWaitStrategies, so wait for both: the
		// second "ready" line (the first comes from the temporary init server,
		// which would answer 57P03) and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	// The container has no TLS; Open must refuse it without the test option.
	if _, err := db.Open(ctx, db.Config{DSN: dsn}); err == nil {
		t.Fatal("Open accepted a plaintext DSN")
	}
	pool, err := db.Open(ctx, db.Config{DSN: dsn, MaxConns: 1, AllowInsecureForTests: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	id := db.Identity{Service: "payments", Actor: "customer:8812"}
	setting := func(q pgx.Tx, name string) string {
		var v string
		if err := q.QueryRow(ctx, `SELECT coalesce(current_setting($1, true), '<unset>')`, name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	t.Run("settings visible inside, gone after commit", func(t *testing.T) {
		err := db.WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			if got := setting(tx, "mizan.service"); got != "payments" {
				t.Errorf("service = %q", got)
			}
			if got := setting(tx, "mizan.actor"); got != "customer:8812" {
				t.Errorf("actor = %q", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// MaxConns is 1, so this reuses the same connection: nothing may leak.
		err = db.WithIdentity(ctx, pool, db.Identity{Service: "x", Actor: "y"}, func(pgx.Tx) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		var v string
		if err := pool.QueryRow(ctx, `SELECT coalesce(nullif(current_setting('mizan.service', true), ''), '<unset>')`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v != "<unset>" {
			t.Errorf("service setting survived commit: %q", v)
		}
	})

	t.Run("quote characters stay data", func(t *testing.T) {
		evil := db.Identity{Service: "a'; DROP TABLE t; --", Actor: `x"y`}
		err := db.WithIdentity(ctx, pool, evil, func(tx pgx.Tx) error {
			if got := setting(tx, "mizan.service"); got != evil.Service {
				t.Errorf("service = %q", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rollback when fn errors", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `CREATE TABLE rb (n int)`); err != nil {
			t.Fatal(err)
		}
		boom := errors.New("boom")
		err := db.WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO rb VALUES (1)`); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want boom", err)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM rb`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("rows after rollback = %d, want 0", n)
		}
	})

	t.Run("pg error is mapped", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `CREATE TABLE uq (k text CONSTRAINT uq_k UNIQUE)`); err != nil {
			t.Fatal(err)
		}
		err := db.WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO uq VALUES ('a')`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO uq VALUES ('a')`)
			return err
		})
		pe, ok := db.AsPgError(err)
		if !ok || pe.Code != "23505" || pe.Constraint != "uq_k" {
			t.Fatalf("got %+v ok=%v err=%v", pe, ok, err)
		}
	})
}
