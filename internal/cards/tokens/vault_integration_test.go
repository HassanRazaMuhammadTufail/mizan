package tokens_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Same pinned images as compose.yaml.
const (
	openbaoImage  = "openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"
	postgresImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"
	pw            = "test-password"
)

var repoRoot = filepath.Join("..", "..", "..")

// syncBuffer collects log output from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func luhnOK(s string) bool {
	sum, dbl := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if dbl {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		dbl = !dbl
	}
	return sum%10 == 0
}

func testPAN(prefix string, n int) string {
	body := fmt.Sprintf("%s%0*d", prefix, 15-len(prefix), n)
	for d := 0; d <= 9; d++ {
		if s := body + string(rune('0'+d)); luhnOK(s) {
			return s
		}
	}
	panic("unreachable")
}

type env struct {
	bao, root                    string
	owner, app, tokSvc, detokSvc *pgxpool.Pool
	stranger                     *pgxpool.Pool
	tok                          *tokens.Tokenizer
	detok                        *tokens.Detokenizer
	tokTransit, detokTransit     *envelope.Transit
	logs                         *syncBuffer
}

func TestVaultAgainstOpenBaoAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	e := setup(ctx, t)

	var pans []string // every number used, for the log and storage checks
	pan := func(n int) iso8583.PAN {
		p := testPAN(tokens.DefaultBIN, n)
		pans = append(pans, p)
		return iso8583.PAN(p)
	}
	exp := iso8583.Expiry("2811")
	p1, p2 := pan(1001), pan(1002)

	r1, err := e.tok.Tokenize(ctx, p1, exp)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.tok.Tokenize(ctx, p2, iso8583.Expiry("2905"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("round trip", func(t *testing.T) {
		if !r1.Created || r1.Token == r2.Token {
			t.Fatalf("results %+v %+v", r1, r2)
		}
		if _, err := tokens.ParseToken(string(r1.Token)); err != nil {
			t.Fatal(err)
		}
		c, err := e.detok.Detokenize(ctx, r1.Token)
		if err != nil || c.PAN != p1 || c.Expiry != exp {
			t.Fatalf("detokenize: %v, %v", c, err)
		}
		c, err = e.detok.Detokenize(ctx, r2.Token)
		if err != nil || c.PAN != p2 || c.Expiry.Reveal() != "2905" {
			t.Fatalf("detokenize: %v, %v", c, err)
		}
		appStore, _ := tokens.NewPostgres(e.app, "cards")
		m, err := appStore.Masked(ctx, r1.Token)
		if err != nil || m.String() != p1.Masked() {
			t.Fatalf("masked as app: %v, %v", m, err)
		}
	})

	t.Run("same number gives the same token, whatever the expiry", func(t *testing.T) {
		for _, x := range []iso8583.Expiry{exp, "3001"} {
			r, err := e.tok.Tokenize(ctx, p1, x)
			if err != nil || r.Token != r1.Token || r.Created {
				t.Fatalf("got %+v, %v; want %s, not created", r, err, r1.Token)
			}
		}
		got, err := e.tok.Lookup(ctx, p1)
		if err != nil || got != r1.Token {
			t.Fatalf("lookup: %s, %v", got, err)
		}
		if _, err := e.tok.Lookup(ctx, pan(9999)); !errors.Is(err, tokens.ErrNotFound) {
			t.Fatalf("lookup of an unknown number: %v", err)
		}
		// The first expiry is what is stored.
		c, err := e.detok.Detokenize(ctx, r1.Token)
		if err != nil || c.Expiry != exp {
			t.Fatalf("detokenize: %v", err)
		}
	})

	t.Run("concurrent tokenisations of a new number agree", func(t *testing.T) {
		p := pan(2001)
		var wg sync.WaitGroup
		got := make([]tokens.Result, 8)
		errs := make([]error, 8)
		for i := range got {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				got[i], errs[i] = e.tok.Tokenize(ctx, p, exp)
			}(i)
		}
		wg.Wait()
		created := 0
		for i := range got {
			if errs[i] != nil || got[i].Token != got[0].Token {
				t.Fatalf("%d: %+v, %v", i, got[i], errs[i])
			}
			if got[i].Created {
				created++
			}
		}
		if created != 1 {
			t.Fatalf("%d created, want 1", created)
		}
	})

	t.Run("invalid numbers, other ranges and bad expiries are refused", func(t *testing.T) {
		before := count(ctx, t, e)
		good := testPAN(tokens.DefaultBIN, 3001)
		badLuhn := good[:15] + string(rune('0'+(int(good[15]-'0')+1)%10))
		for _, c := range []struct {
			pan  string
			exp  iso8583.Expiry
			want error
		}{
			{badLuhn, exp, tokens.ErrPAN},
			{"4111111111111111", exp, tokens.ErrBIN},
			{testPAN("510000", 5), exp, tokens.ErrBIN},
			{good, "2813", tokens.ErrExpiry},
		} {
			pans = append(pans, c.pan)
			if _, err := e.tok.Tokenize(ctx, iso8583.PAN(c.pan), c.exp); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", iso8583.PAN(c.pan), err, c.want)
			}
		}
		if _, err := e.tok.Lookup(ctx, "4111111111111111"); !errors.Is(err, tokens.ErrBIN) {
			t.Errorf("lookup outside range: %v", err)
		}
		if n := count(ctx, t, e); n != before {
			t.Fatalf("%d rows after refusals, want %d", n, before)
		}
	})

	t.Run("envelope moved to another token is refused", func(t *testing.T) {
		env1 := envelopeOf(ctx, t, e, r1.Token)
		env2 := envelopeOf(ctx, t, e, r2.Token)
		setEnvelope(ctx, t, e, r2.Token, env1)
		defer setEnvelope(ctx, t, e, r2.Token, env2)
		if _, err := e.detok.Detokenize(ctx, r2.Token); !errors.Is(err, envelope.ErrOpen) {
			t.Fatalf("got %v, want ErrOpen", err)
		}
	})

	t.Run("tampered ciphertext is refused", func(t *testing.T) {
		env1 := envelopeOf(ctx, t, e, r1.Token)
		bad := bytes.Clone(env1)
		bad[len(bad)-20] ^= 0x01
		setEnvelope(ctx, t, e, r1.Token, bad)
		defer setEnvelope(ctx, t, e, r1.Token, env1)
		if _, err := e.detok.Detokenize(ctx, r1.Token); !errors.Is(err, envelope.ErrOpen) {
			t.Fatalf("got %v, want ErrOpen", err)
		}
	})

	t.Run("unknown and malformed tokens are refused", func(t *testing.T) {
		if _, err := e.detok.Detokenize(ctx, "ctk_00000000000000000000000000000000"); !errors.Is(err, tokens.ErrNotFound) {
			t.Fatalf("unknown: %v", err)
		}
		for _, bad := range []tokens.Token{"", tokens.Token(p1.Reveal()), "ctk_' OR 1=1 --"} {
			if _, err := e.detok.Detokenize(ctx, bad); !errors.Is(err, tokens.ErrToken) {
				t.Fatalf("malformed: %v", err)
			}
		}
	})

	t.Run("rotate cards-pan, detokenise old and new, rewrap to latest", func(t *testing.T) {
		if code := baoCall(ctx, t, e.bao, e.root, http.MethodPost, "transit/keys/cards-pan/rotate", nil, nil); code/100 != 2 {
			t.Fatalf("rotate: HTTP %d", code)
		}
		p3 := pan(4001)
		r3, err := e.tok.Tokenize(ctx, p3, exp)
		if err != nil {
			t.Fatal(err)
		}
		if v := kekVersion(ctx, t, e, r3.Token); v != 2 {
			t.Fatalf("new envelope at version %d, want 2", v)
		}
		for _, r := range []tokens.Token{r1.Token, r3.Token} {
			if _, err := e.detok.Detokenize(ctx, r); err != nil {
				t.Fatalf("after rotation: %v", err)
			}
		}
		total := 0
		for {
			n, err := e.detok.Rewrap(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
			total += n
		}
		if total != 3 { // p1, p2 and the concurrent one were at version 1
			t.Fatalf("rewrapped %d, want 3", total)
		}
		var low int
		if err := e.owner.QueryRow(ctx, "SELECT count(*) FROM cards.card_tokens WHERE kek_version < 2").Scan(&low); err != nil || low != 0 {
			t.Fatalf("%d rows below version 2, %v", low, err)
		}
		// Old key versions can now be retired, and everything still opens.
		if code := baoCall(ctx, t, e.bao, e.root, http.MethodPost, "transit/keys/cards-pan/config",
			map[string]any{"min_decryption_version": 2}, nil); code/100 != 2 {
			t.Fatalf("config: HTTP %d", code)
		}
		for _, r := range []tokens.Token{r1.Token, r2.Token, r3.Token} {
			c, err := e.detok.Detokenize(ctx, r)
			if err != nil {
				t.Fatalf("after rewrap: %v", err)
			}
			if r == r1.Token && c.PAN != p1 {
				t.Fatal("wrong number after rewrap")
			}
		}
	})

	t.Run("rotate cards-index: lookups still match, reindex backfills", func(t *testing.T) {
		if code := baoCall(ctx, t, e.bao, e.root, http.MethodPost, "transit/keys/cards-index/rotate", nil, nil); code/100 != 2 {
			t.Fatalf("rotate: HTTP %d", code)
		}
		if got, err := e.tok.Lookup(ctx, p1); err != nil || got != r1.Token {
			t.Fatalf("lookup across versions: %s, %v", got, err)
		}
		if r, err := e.tok.Tokenize(ctx, p2, exp); err != nil || r.Token != r2.Token || r.Created {
			t.Fatalf("tokenize across versions: %+v, %v", r, err)
		}
		total := 0
		for {
			n, err := e.detok.Reindex(ctx, 3)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
			total += n
		}
		if total != 4 {
			t.Fatalf("reindexed %d, want 4", total)
		}
		if got, err := e.tok.Lookup(ctx, p1); err != nil || got != r1.Token {
			t.Fatalf("lookup after reindex: %s, %v", got, err)
		}
	})

	t.Run("the index and the stored rows do not reveal the number", func(t *testing.T) {
		var mac []byte
		if err := e.owner.QueryRow(ctx, "SELECT index_mac FROM cards.card_tokens WHERE token = $1", string(r1.Token)).Scan(&mac); err != nil {
			t.Fatal(err)
		}
		p := p1.Reveal()
		plain := sha256.Sum256([]byte(p))
		labelled := sha256.Sum256([]byte("mizan/blind-index/pan/v1\x00" + p))
		if len(mac) != 32 || bytes.Equal(mac, plain[:]) || bytes.Equal(mac, labelled[:]) ||
			bytes.Contains(mac, []byte(p[6:12])) {
			t.Fatal("index is an unkeyed hash of, or contains, the number")
		}
		rows, err := e.owner.Query(ctx, "SELECT row_to_json(t)::text FROM cards.card_tokens t")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			for _, q := range pans {
				if strings.Contains(s, q) || strings.Contains(s, q[6:12]) || strings.Contains(s, hex.EncodeToString([]byte(q))) {
					t.Fatal("a stored row contains a card number")
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("OpenBao: the tokenizer cannot detokenise, the detokenizer cannot tokenise", func(t *testing.T) {
		detokStore, _ := tokens.NewPostgres(e.detokSvc, "cards")
		wrong, err := tokens.NewDetokenizer(e.tokTransit, e.tokTransit, detokStore, tokens.Config{Logger: slog.New(slog.NewJSONHandler(e.logs, nil))})
		if err != nil {
			t.Fatal(err)
		}
		var te *envelope.TransitError
		if _, err := wrong.Detokenize(ctx, r1.Token); !errors.As(err, &te) || te.Status != http.StatusForbidden {
			t.Fatalf("detokenise with the tokenize token: %v, want 403", err)
		}
		tokStore, _ := tokens.NewPostgres(e.tokSvc, "cards")
		wrong2, err := tokens.NewTokenizer(e.detokTransit, e.detokTransit, tokStore, tokens.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wrong2.Tokenize(ctx, pan(5001), exp); !errors.As(err, &te) || te.Status != http.StatusForbidden {
			t.Fatalf("tokenise with the detokenize token: %v, want 403", err)
		}
	})

	t.Run("OpenBao: neither cards token can manage keys or touch other keys", func(t *testing.T) {
		toks := map[string]string{"tokenize": tokenOf(t, e.tokTransit), "detokenize": tokenOf(t, e.detokTransit)}
		for name, tk := range toks {
			for _, p := range []struct{ method, path string }{
				{http.MethodGet, "transit/keys/cards-pan"},
				{http.MethodGet, "transit/export/encryption-key/cards-pan"},
				{http.MethodGet, "transit/backup/cards-pan"},
				{http.MethodPost, "transit/keys/cards-pan/rotate"},
				{http.MethodPost, "transit/keys/cards-pan/config"},
				{http.MethodDelete, "transit/keys/cards-pan"},
				{http.MethodPost, "transit/encrypt/cards-pan"},
				{http.MethodPost, "transit/datakey/wrapped/cards-pan"},
				{http.MethodGet, "transit/export/hmac-key/cards-index"},
				{http.MethodPost, "transit/keys/cards-index/rotate"},
				{http.MethodPost, "transit/hmac/cards-pan/sha2-256"},
				{http.MethodPost, "transit/decrypt/customers-pii"},
				{http.MethodPost, "transit/hmac/customers-index/sha2-256"},
				{http.MethodPost, "transit/sign/ledger-seal"},
				{http.MethodGet, "sys/policies/acl/cards-tokenize"},
			} {
				if code := baoCall(ctx, t, e.bao, tk, p.method, p.path, map[string]any{}, nil); code != http.StatusForbidden {
					t.Errorf("%s token: %s %s: HTTP %d, want 403", name, p.method, p.path, code)
				}
			}
		}
	})

	t.Run("database grants", func(t *testing.T) {
		denied := func(p *pgxpool.Pool, who, q string) {
			t.Helper()
			_, err := p.Exec(ctx, q)
			pe, ok := db.AsPgError(err)
			if !ok || pe.Code != "42501" {
				t.Errorf("%s: %s: got %v, want 42501", who, q, err)
			}
		}
		for _, q := range []string{
			"SELECT pan_envelope FROM cards.card_tokens",
			"SELECT index_mac FROM cards.card_tokens",
			"SELECT kek_version FROM cards.card_tokens",
			"INSERT INTO cards.card_tokens (token) VALUES ('x')",
			"UPDATE cards.card_tokens SET pan_last4 = '0000'",
			"DELETE FROM cards.card_tokens",
		} {
			denied(e.app, "app", q)
		}
		for _, q := range []string{
			"SELECT pan_envelope FROM cards.card_tokens",
			"SELECT * FROM cards.card_tokens",
			"UPDATE cards.card_tokens SET pan_envelope = pan_envelope",
			"UPDATE cards.card_tokens SET index_mac = index_mac",
			"DELETE FROM cards.card_tokens",
		} {
			denied(e.tokSvc, "tokenizer", q)
		}
		for _, q := range []string{
			"INSERT INTO cards.card_tokens (token) VALUES ('x')",
			"UPDATE cards.card_tokens SET token = token",
			"UPDATE cards.card_tokens SET pan_first6 = pan_first6",
			"DELETE FROM cards.card_tokens",
			"TRUNCATE cards.card_tokens",
		} {
			denied(e.detokSvc, "detokenizer", q)
		}
		denied(e.stranger, "no role", "SELECT token FROM cards.card_tokens")
		// And through the store: the tokenizer's role cannot read an envelope.
		tokStore, _ := tokens.NewPostgres(e.tokSvc, "cards")
		var de *tokens.DBError
		if _, err := tokStore.Sealed(ctx, r1.Token); !errors.As(err, &de) || de.Code != "42501" {
			t.Errorf("Sealed as tokenizer: %v", err)
		}
	})

	t.Run("no number in the logs", func(t *testing.T) {
		out := e.logs.String()
		if !strings.Contains(out, string(r1.Token)) || !strings.Contains(out, "card detokenised") {
			t.Fatalf("expected log lines missing:\n%s", out)
		}
		for _, p := range pans {
			if strings.Contains(out, p) || strings.Contains(out, p[6:12]) {
				t.Fatalf("a card number reached the logs:\n%s", out)
			}
		}
	})
}

func count(ctx context.Context, t *testing.T, e *env) int {
	t.Helper()
	var n int
	if err := e.owner.QueryRow(ctx, "SELECT count(*) FROM cards.card_tokens").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func envelopeOf(ctx context.Context, t *testing.T, e *env, tok tokens.Token) []byte {
	t.Helper()
	var b []byte
	if err := e.owner.QueryRow(ctx, "SELECT pan_envelope FROM cards.card_tokens WHERE token = $1", string(tok)).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

func setEnvelope(ctx context.Context, t *testing.T, e *env, tok tokens.Token, b []byte) {
	t.Helper()
	if _, err := e.owner.Exec(ctx, "UPDATE cards.card_tokens SET pan_envelope = $2 WHERE token = $1", string(tok), b); err != nil {
		t.Fatal(err)
	}
}

func kekVersion(ctx context.Context, t *testing.T, e *env, tok tokens.Token) int {
	t.Helper()
	var v int
	if err := e.owner.QueryRow(ctx, "SELECT kek_version FROM cards.card_tokens WHERE token = $1", string(tok)).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// tokens issued in setup, by transit client.
var issued = map[*envelope.Transit]string{}

func tokenOf(t *testing.T, tr *envelope.Transit) string {
	t.Helper()
	s, ok := issued[tr]
	if !ok {
		t.Fatal("unknown transit client")
	}
	return s
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func setup(ctx context.Context, t *testing.T) *env {
	t.Helper()
	e := &env{root: randomHex(t), logs: &syncBuffer{}}
	e.bao = startOpenBao(ctx, t, e.root)

	// The cards policies and tokens come with the cards service (P7.4);
	// here the root token writes the policy files and issues one token each.
	for _, name := range []string{"cards-tokenize", "cards-detokenize"} {
		hcl, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "openbao", name+"-policy.hcl")) //nolint:gosec // fixed names under the repo
		if err != nil {
			t.Fatal(err)
		}
		if code := baoCall(ctx, t, e.bao, e.root, http.MethodPut, "sys/policies/acl/"+name, map[string]any{"policy": string(hcl)}, nil); code/100 != 2 {
			t.Fatalf("write policy %s: HTTP %d", name, code)
		}
	}
	newTransit := func(policy string) *envelope.Transit {
		var out struct {
			Auth struct {
				ClientToken string `json:"client_token"`
			} `json:"auth"`
		}
		if code := baoCall(ctx, t, e.bao, e.root, http.MethodPost, "auth/token/create", map[string]any{
			"policies": []string{policy}, "no_default_policy": true, "no_parent": true, "ttl": "1h",
		}, &out); code/100 != 2 || out.Auth.ClientToken == "" {
			t.Fatalf("create %s token: HTTP %d", policy, code)
		}
		tr, err := envelope.NewTransit(envelope.TransitConfig{
			Addr: e.bao, Token: out.Auth.ClientToken, PIIKey: tokens.PANKey, IndexKey: tokens.IndexKey,
			Timeout: 10 * time.Second, AllowPlaintext: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		issued[tr] = out.Auth.ClientToken
		return tr
	}
	e.tokTransit, e.detokTransit = newTransit("cards-tokenize"), newTransit("cards-detokenize")

	dsn := startPostgres(ctx, t)
	open := func(u, p string) *pgxpool.Pool {
		pool, err := db.Open(ctx, db.Config{DSN: dsn(u, p), AllowInsecureForTests: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	super := open("test", "test")
	for _, q := range []string{
		"CREATE ROLE mizan_cards_app NOLOGIN",
		"CREATE ROLE mizan_cards_tokenizer NOLOGIN",
		"CREATE ROLE mizan_cards_detokenizer NOLOGIN",
		"CREATE ROLE cards_owner LOGIN PASSWORD '" + pw + "'",
		"CREATE ROLE cards_app LOGIN PASSWORD '" + pw + "' IN ROLE mizan_cards_app",
		"CREATE ROLE cards_tok LOGIN PASSWORD '" + pw + "' IN ROLE mizan_cards_tokenizer",
		"CREATE ROLE cards_detok LOGIN PASSWORD '" + pw + "' IN ROLE mizan_cards_detokenizer",
		"CREATE ROLE stranger LOGIN PASSWORD '" + pw + "'",
		"CREATE SCHEMA cards AUTHORIZATION cards_owner",
		"GRANT USAGE ON SCHEMA cards TO stranger",
	} {
		if _, err := super.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	frag, err := tokens.SQL("cards")
	if err != nil {
		t.Fatal(err)
	}
	e.owner = open("cards_owner", pw)
	if _, err := e.owner.Exec(ctx, frag); err != nil {
		t.Fatalf("apply fragment: %v", err)
	}
	e.app, e.tokSvc, e.detokSvc, e.stranger = open("cards_app", pw), open("cards_tok", pw), open("cards_detok", pw), open("stranger", pw)

	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tokStore, err := tokens.NewPostgres(e.tokSvc, "cards")
	if err != nil {
		t.Fatal(err)
	}
	detokStore, err := tokens.NewPostgres(e.detokSvc, "cards")
	if err != nil {
		t.Fatal(err)
	}
	if e.tok, err = tokens.NewTokenizer(e.tokTransit, e.tokTransit, tokStore, tokens.Config{Logger: log}); err != nil {
		t.Fatal(err)
	}
	if e.detok, err = tokens.NewDetokenizer(e.detokTransit, e.detokTransit, detokStore, tokens.Config{Logger: log}); err != nil {
		t.Fatal(err)
	}
	return e
}

func startOpenBao(ctx context.Context, t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(repoRoot, "deploy", "openbao")
	files := []testcontainers.ContainerFile{
		{Reader: strings.NewReader(root + "\n"), ContainerFilePath: "/run/secrets/openbao_root_token", FileMode: 0o600},
		{Reader: strings.NewReader(randomHex(t) + "\n"), ContainerFilePath: "/run/secrets/openbao_ledger_token", FileMode: 0o600},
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

func startPostgres(ctx context.Context, t *testing.T) func(user, pass string) string {
	t.Helper()
	ctr, err := tcpostgres.Run(ctx, postgresImage,
		tcpostgres.WithUsername("test"), tcpostgres.WithPassword("test"),
		// The second "ready" line (the first is the temporary init server)
		// and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return func(u, p string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/postgres?sslmode=disable", u, p, host, port.Port())
	}
}

// baoCall makes a request to OpenBao, decodes the answer into out if given,
// and returns the HTTP status.
func baoCall(ctx context.Context, t *testing.T, addr, token, method, path string, in, out any) int {
	t.Helper()
	var body []byte
	if in != nil && method != http.MethodGet && method != http.MethodDelete {
		var err error
		if body, err = json.Marshal(in); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, addr+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", token)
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
