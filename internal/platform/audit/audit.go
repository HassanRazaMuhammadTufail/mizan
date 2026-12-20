// Package audit is the shared, tamper-evident audit log for services other
// than the ledger (customers, payments). It reproduces the ledger's audit
// design (migrations/ledger/00001): an append-only table per service schema,
// hash-chained in commit order under a per-schema advisory lock, written
// only through an audit() SQL function that reads the identity set by
// db.WithIdentity, and checked by verify_audit().
//
// A service migration includes the SQL rendered by SQL. Record then writes
// an audit row in the caller's transaction, so it commits or rolls back with
// the change it describes.
//
// Details must never carry PII (ADR-007): pass ids, not names, numbers or
// addresses. Record rejects details with a key that logging.IsSensitive
// flags, at any depth. Keys are checked, values are not; that is a
// backstop, not a license.
package audit

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

//go:embed audit.sql.tmpl
var sqlTemplate string

var tmpl = template.Must(template.New("audit").Parse(sqlTemplate))

var schemaRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`)

// ValidateSchema checks a schema name: lower-case identifier, not "ledger"
// (which keeps its own audit log), "public" or a pg_ name. Validated names
// are safe to splice into SQL unquoted.
func ValidateSchema(schema string) error {
	if !schemaRE.MatchString(schema) {
		return fmt.Errorf("audit: invalid schema name %q", schema)
	}
	if schema == "ledger" || schema == "public" || strings.HasPrefix(schema, "pg_") {
		return fmt.Errorf("audit: schema name %q is reserved", schema)
	}
	return nil
}

// LockKey is the advisory lock key serialising the hash chain of schema.
//
// It is the first six bytes of SHA-256("mizan.audit." + schema) under a fixed
// 0x4D5A prefix: deterministic, always positive, and far above the ledger's
// 7243001-7243003. Two schemas that collided (about 2^-48 per pair) would
// merely share a lock and serialise their audit writes; both chains stay
// correct, because the lock only orders writers and each chain is read from
// its own table. If that ever matters, rename a schema or add a column to
// the key in a new migration.
func LockKey(schema string) int64 {
	sum := sha256.Sum256([]byte("mizan.audit." + schema))
	key := int64(0x4D5A)<<48 | int64(binary.BigEndian.Uint32(sum[:4]))<<16 | int64(binary.BigEndian.Uint16(sum[4:6]))
	return key
}

// SQL renders the migration fragment that creates the audit log in schema.
// It contains goose statement markers, so it can be pasted or included in a
// goose SQL migration as is. The schema must exist and the roles
// mizan_<schema>_app and mizan_<schema>_auditor must exist.
func SQL(schema string) (string, error) {
	if err := ValidateSchema(schema); err != nil {
		return "", err
	}
	var b strings.Builder
	err := tmpl.Execute(&b, struct {
		Schema  string
		LockKey int64
	}{schema, LockKey(schema)})
	if err != nil {
		return "", err
	}
	return b.String(), nil
}

// ErrSensitiveDetails is returned when details carry a sensitive key.
var ErrSensitiveDetails = errors.New("audit: details contain a sensitive key; pass ids, not PII")

// Record writes one audit row in tx, which must carry an identity
// (db.WithIdentity). It calls audit() unqualified, so the connection's
// search_path must resolve to exactly one service schema; use
// Recorder.Record to name the schema.
func Record(ctx context.Context, tx pgx.Tx, action, subject string, details any) error {
	return record(ctx, tx, "", action, subject, details)
}

// Recorder records into a named schema.
type Recorder struct{ schema string }

// NewRecorder returns a Recorder for schema.
func NewRecorder(schema string) (Recorder, error) {
	if err := ValidateSchema(schema); err != nil {
		return Recorder{}, err
	}
	return Recorder{schema}, nil
}

// Record is Record with an explicit schema.
func (r Recorder) Record(ctx context.Context, tx pgx.Tx, action, subject string, details any) error {
	return record(ctx, tx, r.schema, action, subject, details)
}

func record(ctx context.Context, tx pgx.Tx, schema, action, subject string, details any) error {
	js, err := encodeDetails(details)
	if err != nil {
		return err
	}
	fn := "audit"
	if schema != "" {
		fn = schema + ".audit"
	}
	if _, err := tx.Exec(ctx, "SELECT "+fn+"($1, $2, $3::jsonb)", action, subject, js); err != nil {
		return fmt.Errorf("audit: record %s: %w", action, err)
	}
	return nil
}

func encodeDetails(details any) ([]byte, error) {
	if details == nil {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return nil, fmt.Errorf("audit: encode details: %w", err)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("audit: encode details: %w", err)
	}
	switch v.(type) {
	case nil:
		return []byte("{}"), nil
	case map[string]any:
	default:
		return nil, errors.New("audit: details must be a JSON object")
	}
	if k, bad := sensitiveKey(v); bad {
		return nil, fmt.Errorf("%w (%q)", ErrSensitiveDetails, k)
	}
	return raw, nil
}

func sensitiveKey(v any) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			if logging.IsSensitive(k) {
				return k, true
			}
			if sk, bad := sensitiveKey(c); bad {
				return sk, true
			}
		}
	case []any:
		for _, c := range x {
			if sk, bad := sensitiveKey(c); bad {
				return sk, true
			}
		}
	}
	return "", false
}

// Problem is one finding of Verify.
type Problem struct {
	Problem string
	Subject string // the audit seq
}

// Querier is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Verify runs schema.verify_audit() and returns what it finds. Run it as the
// auditor role. An empty result means the chain is intact; note that
// removing the newest rows cannot be seen from the table alone, so anchor
// the latest seq and hash elsewhere (the ledger's day seals do this).
func Verify(ctx context.Context, q Querier, schema string) ([]Problem, error) {
	if err := ValidateSchema(schema); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, "SELECT problem, subject FROM "+schema+".verify_audit()")
	if err != nil {
		return nil, fmt.Errorf("audit: verify: %w", err)
	}
	defer rows.Close()
	var out []Problem
	for rows.Next() {
		var p Problem
		if err := rows.Scan(&p.Problem, &p.Subject); err != nil {
			return nil, fmt.Errorf("audit: verify: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit: verify: %w", err)
	}
	return out, nil
}
