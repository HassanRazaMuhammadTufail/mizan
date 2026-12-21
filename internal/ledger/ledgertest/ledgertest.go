// Package ledgertest builds a throwaway ledger database for integration
// tests, the way every environment builds it: the bootstrap SQL as a
// superuser, the goose migrations as mizan_ledger_owner, and a pool that
// logs in as a plain member of mizan_ledger_app, so the grants are exercised
// for real. It needs Docker and skips under -short.
package ledgertest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Image is the same pinned Postgres image as compose and the schema tests.
const Image = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"

const password = "test-only-password"

// DB is a migrated ledger database.
type DB struct {
	// App is a pool logged in as a member of mizan_ledger_app only.
	App *pgxpool.Pool
	// Owner is a pool whose sessions run as mizan_ledger_owner, for test
	// set-up the service cannot do itself, such as moving the test clock or
	// closing the business day.
	Owner *pgxpool.Pool
}

// New starts Postgres in a container, migrates it and returns both pools.
// The container and pools are removed when the test ends.
func New(t testing.TB) DB {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	root := repoRoot(t)

	ctr, err := tcpostgres.Run(ctx, Image,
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

	initDir := filepath.Join(root, "deploy", "postgres", "init")
	for _, f := range []string{"01-databases.sql", "02-ledger-roles.sql"} {
		if err := ctr.CopyFileToContainer(ctx, filepath.Join(initDir, f), "/tmp/"+f, 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, err := ctr.Exec(ctx, []string{"psql", "-U", "test", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + f})
		if err != nil || code != 0 {
			b, _ := readAll(out)
			t.Fatalf("bootstrap %s: code=%d err=%v out=%s", f, code, err, b)
		}
	}

	super, err := ctr.ConnectionString(ctx, "sslmode=disable", "dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sql.Open("pgx", super)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_ledger_migrate PASSWORD '%s'", password),
		fmt.Sprintf("CREATE ROLE ledger_svc LOGIN PASSWORD '%s' IN ROLE mizan_ledger_app", password),
	} {
		if _, err := sdb.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = sdb.Close()

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := func(user string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/ledger?sslmode=disable", user, password, host, port.Port())
	}

	mdb, err := sql.Open("pgx", dsn("mizan_ledger_migrate"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mdb.Close() }()
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(root, "migrations", "ledger")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Up(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	open := func(user string) *pgxpool.Pool {
		p, err := db.Open(ctx, db.Config{DSN: dsn(user), AllowInsecureForTests: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	return DB{App: open("ledger_svc"), Owner: open("mizan_ledger_migrate")}
}

// repoRoot is found from this file's location, so tests in any package can
// call New.
func repoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("ledgertest: cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func readAll(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil //nolint:nilerr // EOF ends the output
		}
	}
}
