// Package paymentstest builds a throwaway payments database for
// integration tests the way every environment builds it: the bootstrap SQL
// as a superuser (deploy/postgres/init), the goose migrations as
// mizan_payments_owner through the mizan_payments_migrate login, and pools
// that log in as plain members of each group role, so the grants are
// exercised for real. It needs Docker and skips under -short.
package paymentstest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// Image is the same pinned Postgres image as compose and the ledger tests.
const Image = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"

const password = "test-only-password"

// DB is a migrated payments database.
type DB struct {
	// Super is the superuser, for tampering checks and SET ROLE.
	Super *pgxpool.Pool
	// App, Reader and Auditor log in as members of mizan_payments_app,
	// _reader and _auditor only.
	App, Reader, Auditor *pgxpool.Pool
	// Migrations applies migrations/payments as mizan_payments_owner.
	Migrations *goose.Provider
	// Publisher is the DSN of mizan_payments_publisher_login, for the
	// outbox publisher.
	Publisher string
}

// RefKey is the counterparty reference key the tests give the store
// (store.WithCounterpartyKey). A test value.
var RefKey = []byte("payments-test-counterparty-reference-key-0123456789")

// New starts Postgres in a container, bootstraps and migrates it and
// returns the pools. Everything is removed when the test ends.
func New(t testing.TB) DB {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	root := RepoRoot(t)
	initDir := filepath.Join(root, "deploy", "postgres", "init")

	ctr, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("test"),
		tcpostgres.WithOrderedInitScripts(
			filepath.Join(initDir, "01-databases.sql"), filepath.Join(initDir, "04-payments-roles.sql")),
		// WithWaitStrategy replaces BasicWaitStrategies, so the log wait is
		// restated: the init scripts run on a temporary server, and only
		// the second "ready" line is the real one.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	hostPort, err := ctr.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	dsn := func(user, pw string) string {
		return fmt.Sprintf("postgres://%s:%s@%s/payments?sslmode=disable", user, pw, hostPort)
	}
	open := func(user, pw string) *pgxpool.Pool {
		var p *pgxpool.Pool
		var err error
		// Belt and braces: retry while Postgres still answers 57P03.
		for attempt := 0; attempt < 20; attempt++ {
			p, err = db.Open(ctx, db.Config{DSN: dsn(user, pw), AllowInsecureForTests: true})
			if err == nil || !strings.Contains(err.Error(), "57P03") {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("connect as %s: %v", user, err)
		}
		t.Cleanup(p.Close)
		return p
	}

	out := DB{Super: open("postgres", "test")}
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_payments_migrate PASSWORD '%s'", password),
		fmt.Sprintf("ALTER ROLE mizan_payments_publisher_login PASSWORD '%s'", password),
		fmt.Sprintf("CREATE ROLE payments_svc LOGIN PASSWORD '%s' IN ROLE mizan_payments_app", password),
		fmt.Sprintf("CREATE ROLE payments_report LOGIN PASSWORD '%s' IN ROLE mizan_payments_reader", password),
		fmt.Sprintf("CREATE ROLE payments_audit LOGIN PASSWORD '%s' IN ROLE mizan_payments_auditor", password),
	} {
		if _, err := out.Super.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	mdb, err := sql.Open("pgx", dsn("mizan_payments_migrate", password))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mdb.Close() })
	out.Migrations, err = goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(root, "migrations", "payments")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.Migrations.Up(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	out.App = open("payments_svc", password)
	out.Reader = open("payments_report", password)
	out.Auditor = open("payments_audit", password)
	out.Publisher = dsn("mizan_payments_publisher_login", password)
	return out
}

// RepoRoot is found from this file's location, so tests in any package can
// use it.
func RepoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("paymentstest: cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}
