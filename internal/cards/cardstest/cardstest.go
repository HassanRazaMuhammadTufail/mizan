// Package cardstest builds a throwaway cards database and OpenBao for
// integration tests, the way every environment builds them: the bootstrap
// SQL as a superuser (deploy/postgres/init/01 and 08), the goose migrations
// as mizan_cards_owner through the mizan_cards_migrate login, and a pool
// that logs in as mizan_cards_app_login (a member of mizan_cards_app and
// mizan_cards_tokenizer only), so the grants are exercised for real.
// OpenBao runs deploy/openbao/init.sh, and the tokenizer gets a token with
// the cards-tokenize policy only. It needs Docker and skips under -short.
package cardstest

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/moby/moby/api/types/container"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Same pinned images as compose.yaml.
const (
	PostgresImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	OpenBaoImage  = "openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"
)

const password = "test-only-password"

// DB is a migrated cards database.
type DB struct {
	// Super is the superuser, for checks the service cannot make.
	Super *pgxpool.Pool
	// App logs in as mizan_cards_app_login.
	App *pgxpool.Pool
	// Publisher is the DSN of mizan_cards_publisher_login, for the outbox
	// publisher.
	Publisher string
}

// RepoRoot is found from this file's location.
func RepoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cardstest: cannot locate source file")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// NewDB starts Postgres, bootstraps and migrates the cards database.
func NewDB(t testing.TB) DB {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	root := RepoRoot(t)
	initDir := filepath.Join(root, "deploy", "postgres", "init")
	ctr, err := tcpostgres.Run(ctx, PostgresImage,
		tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("test"),
		tcpostgres.WithOrderedInitScripts(filepath.Join(initDir, "01-databases.sql"), filepath.Join(initDir, "08-cards-roles.sql")),
		// The init scripts run on a temporary server: wait for the second
		// "ready" line and the port.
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
		return fmt.Sprintf("postgres://%s:%s@%s/cards?sslmode=disable", user, pw, hostPort)
	}
	open := func(user, pw string) *pgxpool.Pool {
		var p *pgxpool.Pool
		var err error
		for attempt := 0; attempt < 20; attempt++ {
			p, err = db.Open(ctx, db.Config{DSN: dsn(user, pw), MaxConns: 16, AllowInsecureForTests: true})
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
		fmt.Sprintf("ALTER ROLE mizan_cards_migrate PASSWORD '%s'", password),
		fmt.Sprintf("ALTER ROLE mizan_cards_app_login PASSWORD '%s'", password),
		fmt.Sprintf("ALTER ROLE mizan_cards_publisher_login PASSWORD '%s'", password),
	} {
		if _, err := out.Super.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	mdb, err := sql.Open("pgx", dsn("mizan_cards_migrate", password))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mdb.Close() })
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(root, "migrations", "cards")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Up(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	out.App = open("mizan_cards_app_login", password)
	out.Publisher = dsn("mizan_cards_publisher_login", password)
	return out
}

// Bao is a running OpenBao with the transit keys of deploy/openbao/init.sh.
type Bao struct {
	Addr, Root string
}

func randomHex(t testing.TB) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// StartOpenBao starts OpenBao as compose does.
func StartOpenBao(t testing.TB) Bao {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	b := Bao{Root: randomHex(t)}
	dir := filepath.Join(RepoRoot(t), "deploy", "openbao")
	files := []testcontainers.ContainerFile{
		{Reader: strings.NewReader(b.Root + "\n"), ContainerFilePath: "/run/secrets/openbao_root_token", FileMode: 0o600},
		{Reader: strings.NewReader(randomHex(t) + "\n"), ContainerFilePath: "/run/secrets/openbao_ledger_token", FileMode: 0o600},
	}
	for _, f := range []string{"entrypoint.sh", "init.sh", "ledger-seal-policy.hcl"} {
		files = append(files, testcontainers.ContainerFile{
			HostFilePath: filepath.Join(dir, f), ContainerFilePath: "/usr/local/share/openbao/" + f, FileMode: 0o644,
		})
	}
	ctr, err := testcontainers.Run(ctx, OpenBaoImage,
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
	if b.Addr, err = ctr.PortEndpoint(ctx, "8200/tcp", "http"); err != nil {
		t.Fatal(err)
	}
	return b
}

// TokenizerTransit writes the cards-tokenize policy and returns a transit
// client whose token has that policy only.
func (b Bao) TokenizerTransit(t testing.TB) *envelope.Transit {
	t.Helper()
	ctx := context.Background()
	hcl, err := os.ReadFile(filepath.Join(RepoRoot(t), "deploy", "openbao", "cards-tokenize-policy.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if code := b.call(ctx, t, http.MethodPut, "sys/policies/acl/cards-tokenize", map[string]any{"policy": string(hcl)}, nil); code/100 != 2 {
		t.Fatalf("write policy: HTTP %d", code)
	}
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if code := b.call(ctx, t, http.MethodPost, "auth/token/create", map[string]any{
		"policies": []string{"cards-tokenize"}, "no_default_policy": true, "no_parent": true, "ttl": "2h",
	}, &out); code/100 != 2 || out.Auth.ClientToken == "" {
		t.Fatalf("create token: HTTP %d", code)
	}
	tr, err := envelope.NewTransit(envelope.TransitConfig{
		Addr: b.Addr, Token: out.Auth.ClientToken, PIIKey: tokens.PANKey, IndexKey: tokens.IndexKey,
		Timeout: 10 * time.Second, AllowPlaintext: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func (b Bao) call(ctx context.Context, t testing.TB, method, path string, in, out any) int {
	t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.Addr+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", b.Root)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode
}
