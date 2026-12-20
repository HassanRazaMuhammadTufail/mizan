package seal_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Same pinned images as compose.yaml.
const (
	pgImage      = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	openbaoImage = "openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"
)

var repoRoot = filepath.Join("..", "..", "..")

// TestSealSigningAgainstOpenBaoAndPostgres closes a business day in a real
// ledger database, signs its seal with a real OpenBao transit key set up by
// deploy/openbao (the same files compose uses), verifies it, then tampers
// with the stored signature and with the stored digest as a superuser and
// shows verification fails.
func TestSealSigningAgainstOpenBaoAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()

	ledgerToken := randomHex(t)
	baoAddr := startOpenBao(ctx, t, ledgerToken)
	super, appPool, auditorPool := startLedgerDB(ctx, t)

	transit, err := seal.NewTransit(seal.TransitConfig{
		Addr: baoAddr, Token: ledgerToken, Timeout: 10 * time.Second, AllowPlaintext: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.NewSealer(transit, seal.DefaultKey, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("the ledger token is limited to sign and verify", func(t *testing.T) {
		for _, path := range []string{"transit/keys/ledger-seal", "transit/export/signing-key/ledger-seal", "sys/mounts"} {
			if code := baoGet(ctx, t, baoAddr, ledgerToken, path); code != http.StatusForbidden {
				t.Errorf("GET %s with the ledger token: HTTP %d, want 403", path, code)
			}
		}
	})

	// Close business days as the ledger service.
	closeDay := func(t *testing.T) {
		t.Helper()
		err := db.WithIdentity(ctx, appPool, db.Identity{Service: "ledger", Actor: "system:eod"}, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT ledger.close_business_day()`)
			return err
		})
		if err != nil {
			t.Fatalf("close business day: %v", err)
		}
	}
	closeDay(t)
	closeDay(t)

	t.Run("unsigned seals are reported", func(t *testing.T) {
		rep, err := sealer.VerifyAll(ctx, auditorPool)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Seals != 2 || len(rep.Unsigned) != 2 || rep.OK() {
			t.Fatalf("report %+v, want 2 unsigned", rep)
		}
	})

	t.Run("sign, then signing again does nothing", func(t *testing.T) {
		n, err := sealer.SignPending(ctx, appPool)
		if err != nil || n != 2 {
			t.Fatalf("first run signed %d, err %v; want 2", n, err)
		}
		n, err = sealer.SignPending(ctx, appPool)
		if err != nil || n != 0 {
			t.Fatalf("second run signed %d, err %v; want 0", n, err)
		}
		var rows, audits int
		var keyID string
		var sigLen int
		if err := super.QueryRow(ctx, `SELECT count(*), min(key_id), min(length(signature)) FROM ledger.seal_signatures`).
			Scan(&rows, &keyID, &sigLen); err != nil {
			t.Fatal(err)
		}
		if rows != 2 || keyID != "ledger-seal:v1" || sigLen != 64 {
			t.Fatalf("rows=%d key_id=%q signature bytes=%d; want 2, ledger-seal:v1, 64 (ed25519)", rows, keyID, sigLen)
		}
		if err := super.QueryRow(ctx, `SELECT count(*) FROM ledger.audit_log
			WHERE action = 'day_seal.signed' AND actor = 'system:seal-signer'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 2 {
			t.Fatalf("audit rows = %d, want 2", audits)
		}
	})

	t.Run("concurrent sealers sign a seal once", func(t *testing.T) {
		closeDay(t)
		var wg sync.WaitGroup
		var total atomic.Int32
		errs := make(chan error, 4)
		for range 4 {
			wg.Go(func() {
				n, err := sealer.SignPending(ctx, appPool)
				total.Add(int32(n)) //nolint:gosec // n is at most the number of seals
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if total.Load() != 1 {
			t.Fatalf("signed %d times, want 1", total.Load())
		}
	})

	t.Run("the app cannot change a signature", func(t *testing.T) {
		_, err := appPool.Exec(ctx, `UPDATE ledger.seal_signatures SET signature = '\x00'`)
		if err == nil {
			t.Fatal("app updated seal_signatures")
		}
	})

	t.Run("every signature verifies", func(t *testing.T) {
		rep, err := sealer.VerifyAll(ctx, auditorPool)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK() || rep.Valid != 3 {
			t.Fatalf("report %+v, want 3 valid", rep)
		}
		assertVerifyLedgerClean(ctx, t, auditorPool)
	})

	// Negative controls. An insider with superuser rights bypasses the
	// append-only triggers, as docs/design/ledger-schema-tests.sql does.
	tamper := func(t *testing.T, sql string) {
		t.Helper()
		tx, err := super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var first, last string
	if err := super.QueryRow(ctx, `SELECT min(business_date)::text, max(business_date)::text FROM ledger.day_seals`).
		Scan(&first, &last); err != nil {
		t.Fatal(err)
	}

	t.Run("a tampered signature fails", func(t *testing.T) {
		tamper(t, `UPDATE ledger.seal_signatures
			SET signature = set_byte(signature, 0, get_byte(signature, 0) # 1)
			WHERE business_date = (SELECT min(business_date) FROM ledger.seal_signatures)`)
		rep, err := sealer.VerifyAll(ctx, auditorPool)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK() || rep.Valid != 2 || len(rep.Invalid) != 1 || rep.Invalid[0].BusinessDate != first {
			t.Fatalf("report %+v, want %s invalid and the others valid", rep, first)
		}
		// The schema's own check cannot see this: only the signature can.
		assertVerifyLedgerClean(ctx, t, auditorPool)
	})

	t.Run("a rewritten digest fails", func(t *testing.T) {
		// Rewriting a digest consistently (and the chain after it) is what
		// an owner could do undetected without signatures.
		tamper(t, `UPDATE ledger.day_seals SET digest = sha256(digest)
			WHERE business_date = (SELECT max(business_date) FROM ledger.day_seals)`)
		rep, err := sealer.VerifyAll(ctx, auditorPool)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Invalid) != 2 || rep.Invalid[1].BusinessDate != last || rep.Valid != 1 {
			t.Fatalf("report %+v, want %s and %s invalid", rep, first, last)
		}
	})

	t.Run("a signature from another key is refused", func(t *testing.T) {
		other, err := seal.NewSealer(transit, "other-key", nil)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := other.VerifyAll(ctx, auditorPool)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Invalid) != 3 || !strings.Contains(rep.Invalid[0].Reason, "signed with key") {
			t.Fatalf("report %+v", rep)
		}
	})

	t.Run("a wrong token is an error, not a verdict", func(t *testing.T) {
		bad, err := seal.NewTransit(seal.TransitConfig{Addr: baoAddr, Token: "wrong", AllowPlaintext: true})
		if err != nil {
			t.Fatal(err)
		}
		s, err := seal.NewSealer(bad, seal.DefaultKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.VerifyAll(ctx, auditorPool); err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("got %v, want a 403 error", err)
		}
	})
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// startOpenBao runs OpenBao with deploy/openbao's entrypoint and init, the
// way compose does, and returns its address.
func startOpenBao(ctx context.Context, t *testing.T, ledgerToken string) string {
	t.Helper()
	dir := filepath.Join(repoRoot, "deploy", "openbao")
	files := []testcontainers.ContainerFile{
		{Reader: strings.NewReader(randomHex(t) + "\n"), ContainerFilePath: "/run/secrets/openbao_root_token", FileMode: 0o600},
		{Reader: strings.NewReader(ledgerToken + "\n"), ContainerFilePath: "/run/secrets/openbao_ledger_token", FileMode: 0o600},
	}
	for _, f := range []string{"entrypoint.sh", "init.sh", "ledger-seal-policy.hcl"} {
		files = append(files, testcontainers.ContainerFile{
			HostFilePath: filepath.Join(dir, f), ContainerFilePath: "/usr/local/share/openbao/" + f, FileMode: 0o644,
		})
	}
	ctr, err := testcontainers.Run(ctx, openbaoImage,
		testcontainers.WithEntrypoint("/usr/bin/dumb-init", "/bin/sh", "/usr/local/share/openbao/entrypoint.sh"),
		testcontainers.WithConfigModifier(func(c *container.Config) { c.User = "0:0" }),
		testcontainers.WithFiles(files...),
		testcontainers.WithExposedPorts("8200/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("openbao: ready").WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start openbao (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	ep, err := ctr.PortEndpoint(ctx, "8200/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func baoGet(ctx context.Context, t *testing.T, addr, token, path string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/v1/"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// startLedgerDB builds the ledger database the way every environment does:
// deploy/postgres/init as the superuser, then the ledger migration's Up
// section as mizan_ledger_owner in one transaction (what goose does). It
// returns a superuser pool and pools for a login in mizan_ledger_app and one
// in mizan_ledger_auditor.
func startLedgerDB(ctx context.Context, t *testing.T) (super, app, auditor *pgxpool.Pool) {
	t.Helper()
	initDir := filepath.Join(repoRoot, "deploy", "postgres", "init")
	ctr, err := tcpostgres.Run(ctx, pgImage,
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("test"),
		tcpostgres.WithOrderedInitScripts(
			filepath.Join(initDir, "01-databases.sql"), filepath.Join(initDir, "02-ledger-roles.sql")),
		// WithWaitStrategy replaces BasicWaitStrategies, so the log wait is
		// restated here: the init scripts run on a temporary server, and only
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
	open := func(user, pw string) *pgxpool.Pool {
		dsn := fmt.Sprintf("postgres://%s:%s@%s/ledger?sslmode=disable", user, pw, hostPort)
		var p *pgxpool.Pool
		var err error
		// Belt and braces: retry while Postgres still answers 57P03.
		for attempt := 0; attempt < 20; attempt++ {
			p, err = db.Open(ctx, db.Config{DSN: dsn, AllowInsecureForTests: true})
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
	super = open("postgres", "test")

	up := migrationUp(t)
	if _, err := super.Exec(ctx, "BEGIN; SET LOCAL ROLE mizan_ledger_owner;\n"+up+"\nCOMMIT;"); err != nil {
		t.Fatalf("apply ledger migration: %v", err)
	}
	if _, err := super.Exec(ctx, `
		CREATE ROLE seal_test_app LOGIN PASSWORD 'app' IN ROLE mizan_ledger_app;
		CREATE ROLE seal_test_auditor LOGIN PASSWORD 'auditor' IN ROLE mizan_ledger_auditor;`); err != nil {
		t.Fatal(err)
	}
	return super, open("seal_test_app", "app"), open("seal_test_auditor", "auditor")
}

// migrationUp returns the Up section of the ledger migration.
func migrationUp(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS(repoRoot), "migrations/ledger/00001_ledger_schema_v2.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start := strings.Index(s, "-- +goose Up")
	end := strings.Index(s, "-- +goose Down")
	if start < 0 || end < start {
		t.Fatal("migration has no goose Up/Down markers")
	}
	return s[start:end]
}

func assertVerifyLedgerClean(ctx context.Context, t *testing.T, auditor *pgxpool.Pool) {
	t.Helper()
	var problems int
	if err := auditor.QueryRow(ctx, `SELECT count(*) FROM ledger.verify_ledger()`).Scan(&problems); err != nil {
		t.Fatal(err)
	}
	if problems != 0 {
		t.Fatalf("verify_ledger() found %d problems", problems)
	}
}
