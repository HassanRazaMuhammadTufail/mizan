package audit_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

const (
	image = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	pw    = "test-only-password"
)

var id = db.Identity{Service: "customers", Actor: "user:42"}

type env struct {
	super, owner, app, auditor *pgxpool.Pool
	dsn                        func(user string) string
}

// newEnv starts Postgres and creates schema "demo" with the roles the
// fragment expects, then applies audit.SQL("demo") as the schema owner.
func newEnv(t *testing.T, schemas ...string) *env {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5432/tcp").WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	host, _ := ctr.Host(ctx)
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{dsn: func(u string) string {
		p := pw
		if u == "test" {
			p = "test"
		}
		return fmt.Sprintf("postgres://%s:%s@%s:%s/postgres?sslmode=disable", u, p, host, port.Port())
	}}
	open := func(u string) *pgxpool.Pool {
		p, err := db.Open(ctx, db.Config{DSN: e.dsn(u), AllowInsecureForTests: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	e.super = open("test")
	for _, s := range schemas {
		for _, q := range []string{
			fmt.Sprintf("CREATE ROLE mizan_%s_app NOLOGIN", s),
			fmt.Sprintf("CREATE ROLE mizan_%s_auditor NOLOGIN", s),
			fmt.Sprintf("CREATE ROLE %s_owner LOGIN PASSWORD '%s'", s, pw),
			fmt.Sprintf("CREATE ROLE %s_svc LOGIN PASSWORD '%s' IN ROLE mizan_%s_app", s, pw, s),
			fmt.Sprintf("CREATE ROLE %s_audit LOGIN PASSWORD '%s' IN ROLE mizan_%s_auditor", s, pw, s),
			fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s_owner", s, s),
		} {
			if _, err := e.super.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		frag, err := audit.SQL(s)
		if err != nil {
			t.Fatal(err)
		}
		o := open(s + "_owner")
		if _, err := o.Exec(ctx, frag); err != nil {
			t.Fatalf("apply fragment: %v", err)
		}
		if s == schemas[0] {
			e.owner, e.app, e.auditor = o, open(s+"_svc"), open(s+"_audit")
		}
	}
	return e
}

func (e *env) write(t *testing.T, n int, schema string) {
	t.Helper()
	r, _ := audit.NewRecorder(schema)
	for i := 0; i < n; i++ {
		err := db.WithIdentity(context.Background(), e.app, id, func(tx pgx.Tx) error {
			return r.Record(context.Background(), tx, "customer.updated", fmt.Sprint(i), map[string]any{"n": i})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func problems(t *testing.T, e *env) []audit.Problem {
	t.Helper()
	p, err := audit.Verify(context.Background(), e.auditor, "demo")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func subjects(ps []audit.Problem) map[string]bool {
	m := map[string]bool{}
	for _, p := range ps {
		m[p.Subject] = true
	}
	return m
}

func TestRecordAndVerify(t *testing.T) {
	e := newEnv(t, "demo")
	e.write(t, 5, "demo")
	if p := problems(t, e); len(p) != 0 {
		t.Fatalf("problems: %v", p)
	}
	var svc, actor string
	if err := e.auditor.QueryRow(context.Background(),
		`SELECT service, actor FROM demo.audit_log WHERE seq = 1`).Scan(&svc, &actor); err != nil {
		t.Fatal(err)
	}
	if svc != "customers" || actor != "user:42" {
		t.Fatalf("identity = %s %s", svc, actor)
	}
	// Atomic with the caller's transaction: a rolled-back change leaves no row.
	boom := errors.New("boom")
	err := db.WithIdentity(context.Background(), e.app, id, func(tx pgx.Tx) error {
		_ = audit.Record(context.Background(), tx, "customer.updated", "x", nil) // unqualified: needs search_path
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	var n int
	_ = e.auditor.QueryRow(context.Background(), `SELECT count(*) FROM demo.audit_log`).Scan(&n)
	if n != 5 {
		t.Fatalf("rows = %d, want 5", n)
	}
}

func TestPackageRecordUsesSearchPath(t *testing.T) {
	e := newEnv(t, "demo")
	ctx := context.Background()
	if _, err := e.super.Exec(ctx, `ALTER ROLE demo_svc SET search_path = demo`); err != nil {
		t.Fatal(err)
	}
	e.app.Reset()
	if err := db.WithIdentity(ctx, e.app, id, func(tx pgx.Tx) error {
		return audit.Record(ctx, tx, "customer.created", "c1", map[string]any{"id": "c1"})
	}); err != nil {
		t.Fatal(err)
	}
	if p := problems(t, e); len(p) != 0 {
		t.Fatal(p)
	}
}

func TestConcurrentWritersChainIsGapFree(t *testing.T) {
	e := newEnv(t, "demo")
	ctx := context.Background()
	r, _ := audit.NewRecorder("demo")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if err := db.WithIdentity(ctx, e.app, id, func(tx pgx.Tx) error {
					return r.Record(ctx, tx, "customer.updated", fmt.Sprint(g, "-", i), nil)
				}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var n, mx int
	if err := e.auditor.QueryRow(ctx, `SELECT count(*), max(seq) FROM demo.audit_log`).Scan(&n, &mx); err != nil {
		t.Fatal(err)
	}
	if n != 400 || mx != 400 {
		t.Fatalf("count=%d max=%d, want 400", n, mx)
	}
	if p := problems(t, e); len(p) != 0 {
		t.Fatalf("problems: %v", p)
	}
}

func TestAppendOnlyEvenForOwner(t *testing.T) {
	e := newEnv(t, "demo")
	e.write(t, 2, "demo")
	for _, q := range []string{
		`UPDATE demo.audit_log SET subject = 'x'`,
		`DELETE FROM demo.audit_log`,
		`TRUNCATE demo.audit_log`,
	} {
		_, err := e.owner.Exec(context.Background(), q)
		pe, ok := db.AsPgError(err)
		if !ok || pe.Code != "ML014" {
			t.Errorf("%s: err = %v", q, err)
		}
	}
	// The app role cannot insert directly either.
	if _, err := e.app.Exec(context.Background(),
		`INSERT INTO demo.audit_log (seq, service, actor, action, subject, hash) VALUES (9,'a','b','c.d','e','\x00')`); err == nil {
		t.Error("app inserted directly")
	}
}

func TestMissingIdentityRejected(t *testing.T) {
	e := newEnv(t, "demo")
	ctx := context.Background()
	_, err := e.app.Exec(ctx, `SELECT demo.audit('customer.created', 'c1', '{}')`)
	if pe, ok := db.AsPgError(err); !ok || pe.Code != "ML017" {
		t.Fatalf("no identity: %v", err)
	}
	tx, _ := e.app.Begin(ctx)
	defer func() { _ = tx.Rollback(ctx) }()
	_, _ = tx.Exec(ctx, `SELECT set_config('mizan.service','customers',true), set_config('mizan.actor','bad actor',true)`)
	_, err = tx.Exec(ctx, `SELECT demo.audit('customer.created', 'c1', '{}')`)
	if pe, ok := db.AsPgError(err); !ok || pe.Code != "ML017" {
		t.Fatalf("bad actor: %v", err)
	}
}

// tamper edits the table as a superuser with triggers off, as an attacker
// with database access would.
func tamper(t *testing.T, e *env, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	tx, err := e.super.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTamperDetected(t *testing.T) {
	cases := []struct {
		name  string
		stmts []string
		want  []string
	}{
		{"edited details", []string{`UPDATE demo.audit_log SET details = '{"n": 99}' WHERE seq = 3`}, []string{"3"}},
		{"deleted middle row", []string{`DELETE FROM demo.audit_log WHERE seq = 4`}, []string{"5"}},
		{"reordered rows", []string{
			`UPDATE demo.audit_log SET seq = 0 WHERE seq = 3`,
			`UPDATE demo.audit_log SET seq = 3 WHERE seq = 4`,
			`UPDATE demo.audit_log SET seq = 4 WHERE seq = 0`}, []string{"3", "4"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, "demo")
			e.write(t, 6, "demo")
			tamper(t, e, c.stmts...)
			got := subjects(problems(t, e))
			for _, w := range c.want {
				if !got[w] {
					t.Errorf("seq %s not reported; got %v", w, got)
				}
			}
		})
	}
}

func TestSensitiveDetailsRejected(t *testing.T) {
	ctx := context.Background()
	for _, d := range []any{
		map[string]any{"email": "a@b.c"},
		map[string]any{"ok": 1, "nested": map[string]any{"Emirates_ID": "x"}},
		map[string]any{"list": []any{map[string]any{"iban": "x"}}},
		struct {
			Phone string `json:"phone"`
		}{"1"},
	} {
		if err := audit.Record(ctx, nil, "customer.updated", "c1", d); !errors.Is(err, audit.ErrSensitiveDetails) {
			t.Errorf("%v: err = %v", d, err)
		}
	}
	if err := audit.Record(ctx, nil, "customer.updated", "c1", []int{1}); err == nil {
		t.Error("non-object details accepted")
	}
}

func TestLockKeysDifferPerSchema(t *testing.T) {
	a, b := audit.LockKey("customers"), audit.LockKey("payments")
	if a == b {
		t.Fatal("same key")
	}
	for _, k := range []int64{a, b, audit.LockKey("demo")} {
		if k >= 7243001 && k <= 7243003 || k < 1<<48 {
			t.Fatalf("key %d in reserved range", k)
		}
	}
	if audit.LockKey("customers") != a {
		t.Fatal("not deterministic")
	}
	for _, bad := range []string{"", "Demo", "a-b", "ledger", "public", "pg_catalog", "1a", "a;drop"} {
		if _, err := audit.SQL(bad); err == nil {
			t.Errorf("SQL(%q) accepted", bad)
		}
	}
}

func TestTwoSchemasTakeTheirOwnLock(t *testing.T) {
	e := newEnv(t, "demo", "demo2")
	ctx := context.Background()
	for _, s := range []string{"demo", "demo2"} {
		tx, err := e.super.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('mizan.service','customers',true), set_config('mizan.actor','user:1',true)`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SELECT %s.audit('customer.created','c1','{}')`, s)); err != nil {
			t.Fatal(err)
		}
		var got int64
		if err := tx.QueryRow(ctx, `SELECT (classid::bigint << 32) | objid::bigint FROM pg_locks
			WHERE locktype = 'advisory' AND pid = pg_backend_pid()`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != audit.LockKey(s) {
			t.Errorf("%s held %d, want %d", s, got, audit.LockKey(s))
		}
		_ = tx.Rollback(ctx)
	}
}
