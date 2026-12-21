package tokens

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed tokens.sql.tmpl
var sqlTemplate string

var tmpl = template.Must(template.New("tokens").Parse(sqlTemplate))

var schemaRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// SQL renders the card_tokens table, its indexes and its grants for schema.
// The schema must exist and be owned by the role that runs it, and the roles
// mizan_<schema>_app, mizan_<schema>_tokenizer and mizan_<schema>_detokenizer
// must exist.
func SQL(schema string) (string, error) {
	if !schemaRE.MatchString(schema) {
		return "", fmt.Errorf("tokens: invalid schema name %q", schema)
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, struct{ Schema string }{schema}); err != nil {
		return "", err
	}
	return b.String(), nil
}

// DB is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Postgres is a TokenStore and a SecretStore on schema.card_tokens. Which
// methods work depends on the role it connects as: the tokenizer role can
// use the TokenStore methods only, the detokenizer role the SecretStore
// methods, the app role Masked only.
type Postgres struct {
	db    DB
	table string
}

var (
	_ TokenStore  = (*Postgres)(nil)
	_ SecretStore = (*Postgres)(nil)
)

// NewPostgres returns a store over schema.card_tokens.
func NewPostgres(db DB, schema string) (*Postgres, error) {
	if db == nil {
		return nil, errors.New("tokens: no database")
	}
	if !schemaRE.MatchString(schema) {
		return nil, fmt.Errorf("tokens: invalid schema name %q", schema)
	}
	return &Postgres{db: db, table: schema + ".card_tokens"}, nil
}

// IndexVersions implements TokenStore.
func (p *Postgres) IndexVersions(ctx context.Context) ([]int, error) {
	rows, err := p.db.Query(ctx, "SELECT DISTINCT index_key_version FROM "+p.table+" ORDER BY 1")
	if err != nil {
		return nil, dbErr("index versions", err)
	}
	vs, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, dbErr("index versions", err)
	}
	return vs, nil
}

// FindByIndex implements TokenStore.
func (p *Postgres) FindByIndex(ctx context.Context, version int, mac []byte) (Token, error) {
	var t string
	err := p.db.QueryRow(ctx, "SELECT token FROM "+p.table+" WHERE index_key_version = $1 AND index_mac = $2",
		version, mac).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", dbErr("find by index", err)
	}
	return Token(t), nil
}

// Insert implements TokenStore. A row with the same index (a concurrent
// tokenisation of the same number) wins; its token is returned.
func (p *Postgres) Insert(ctx context.Context, r NewRow) (Token, bool, error) {
	var t string
	err := p.db.QueryRow(ctx, "INSERT INTO "+p.table+
		" (token, index_key_version, index_mac, pan_envelope, kek_version, pan_first6, pan_last4, pan_length)"+
		" VALUES ($1, $2, $3, $4, $5, $6, $7, $8)"+
		" ON CONFLICT ON CONSTRAINT card_tokens_index_unique DO NOTHING RETURNING token",
		string(r.Token), r.IndexVersion, r.IndexMAC, r.Envelope, r.KEKVersion, r.First6, r.Last4, r.Length).Scan(&t)
	if err == nil {
		return Token(t), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, dbErr("insert", err)
	}
	existing, err := p.FindByIndex(ctx, r.IndexVersion, r.IndexMAC)
	if err != nil {
		return "", false, err
	}
	return existing, false, nil
}

// Masked implements TokenStore.
func (p *Postgres) Masked(ctx context.Context, t Token) (Masked, error) {
	m := Masked{Token: t}
	err := p.db.QueryRow(ctx, "SELECT pan_first6, pan_last4, pan_length FROM "+p.table+" WHERE token = $1",
		string(t)).Scan(&m.First6, &m.Last4, &m.Length)
	if errors.Is(err, pgx.ErrNoRows) {
		return Masked{}, ErrNotFound
	}
	if err != nil {
		return Masked{}, dbErr("masked", err)
	}
	return m, nil
}

const sealedCols = "token, pan_envelope, kek_version, index_key_version"

func scanSealed(row pgx.CollectableRow) (SealedRow, error) {
	var r SealedRow
	var t string
	err := row.Scan(&t, &r.Envelope, &r.KEKVersion, &r.IndexVersion)
	r.Token = Token(t)
	return r, err
}

// Sealed implements SecretStore.
func (p *Postgres) Sealed(ctx context.Context, t Token) (SealedRow, error) {
	rows, err := p.db.Query(ctx, "SELECT "+sealedCols+" FROM "+p.table+" WHERE token = $1", string(t))
	if err != nil {
		return SealedRow{}, dbErr("sealed", err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanSealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return SealedRow{}, ErrNotFound
	}
	if err != nil {
		return SealedRow{}, dbErr("sealed", err)
	}
	return r, nil
}

// OldestKEK implements SecretStore.
func (p *Postgres) OldestKEK(ctx context.Context, limit int) ([]SealedRow, error) {
	return p.oldest(ctx, "kek_version", limit)
}

// OldestIndex implements SecretStore.
func (p *Postgres) OldestIndex(ctx context.Context, limit int) ([]SealedRow, error) {
	return p.oldest(ctx, "index_key_version", limit)
}

func (p *Postgres) oldest(ctx context.Context, col string, limit int) ([]SealedRow, error) {
	if limit <= 0 {
		return nil, errors.New("tokens: limit must be positive")
	}
	rows, err := p.db.Query(ctx, "SELECT "+sealedCols+" FROM "+p.table+" ORDER BY "+col+", token LIMIT $1", limit)
	if err != nil {
		return nil, dbErr("oldest", err)
	}
	out, err := pgx.CollectRows(rows, scanSealed)
	if err != nil {
		return nil, dbErr("oldest", err)
	}
	return out, nil
}

// ReplaceEnvelope implements SecretStore.
func (p *Postgres) ReplaceEnvelope(ctx context.Context, t Token, old, next []byte, kekVersion int) error {
	if bytes.Equal(old, next) {
		return nil
	}
	tag, err := p.db.Exec(ctx, "UPDATE "+p.table+
		" SET pan_envelope = $3, kek_version = $4, updated_at = now() WHERE token = $1 AND pan_envelope = $2",
		string(t), old, next, kekVersion)
	if err != nil {
		return dbErr("replace envelope", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// SetIndex implements SecretStore.
func (p *Postgres) SetIndex(ctx context.Context, t Token, oldVersion, newVersion int, mac []byte) error {
	tag, err := p.db.Exec(ctx, "UPDATE "+p.table+
		" SET index_key_version = $3, index_mac = $4, updated_at = now() WHERE token = $1 AND index_key_version = $2",
		string(t), oldVersion, newVersion, mac)
	if err != nil {
		return dbErr("set index", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// dbErr reports a database failure by SQLSTATE and constraint only: a
// Postgres message or detail can quote a row's values.
func dbErr(op string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return &DBError{Op: op, Code: pe.Code, Constraint: pe.ConstraintName}
	}
	return fmt.Errorf("tokens: %s: %w", op, err)
}

// DBError is a Postgres error with its message and detail dropped.
type DBError struct {
	Op         string
	Code       string // SQLSTATE, e.g. 42501 insufficient privilege
	Constraint string
}

func (e *DBError) Error() string {
	s := "tokens: " + e.Op + ": SQLSTATE " + e.Code
	if e.Constraint != "" {
		s += " (" + e.Constraint + ")"
	}
	return s
}
