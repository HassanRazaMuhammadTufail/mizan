package store_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var onboarding = db.Identity{Service: "onboarding", Actor: "system:onboarding"}

// pgCode returns the SQLSTATE and constraint of err, or "" if it is not a
// Postgres error.
func pgCode(err error) (string, string) {
	pe, ok := db.AsPgError(err)
	if !ok {
		return "", ""
	}
	return pe.Code, pe.Constraint
}

func wantCode(t *testing.T, err error, code, constraint string) {
	t.Helper()
	c, k := pgCode(err)
	if c != code || (constraint != "" && k != constraint) {
		t.Fatalf("got %v (sqlstate %q, constraint %q), want sqlstate %q constraint %q", err, c, k, code, constraint)
	}
}

func mac(b byte) []byte    { return bytes.Repeat([]byte{b}, 32) }
func hash32() []byte       { return bytes.Repeat([]byte{0xcd}, 32) }
func fakeEnvelope() []byte { return append([]byte{1}, make([]byte, 40)...) }

const insertCustomerSQL = `INSERT INTO customers.customers
  (id, full_name, date_of_birth, nationality, mobile, email,
   emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac,
   create_idempotency_key, create_request_hash)
  VALUES ($1, 'Test Person', '1990-01-01', 'AE', '+971501234567', 'test@example.ae', $2, $3, $4, $5, $6)`

func insertCustomer(ctx context.Context, pool *pgxpool.Pool, id db.Identity, cid uuid.UUID, version int, m []byte, key string) error {
	return db.WithIdentity(ctx, pool, id, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, insertCustomerSQL, cid, fakeEnvelope(), version, m, key, hash32())
		return err
	})
}

func exec(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	return db.WithIdentity(ctx, pool, onboarding, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// asOwner runs sql as mizan_customers_owner through the superuser pool.
func asOwner(ctx context.Context, super *pgxpool.Pool, sql string, args ...any) error {
	tx, err := super.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE mizan_customers_owner;
		SELECT set_config('mizan.service', 'onboarding', true), set_config('mizan.actor', 'system:test', true)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func TestCustomersSchema(t *testing.T) {
	d := customerstest.New(t)
	ctx := context.Background()

	t.Run("down then up again", func(t *testing.T) {
		if _, err := d.Migrations.DownTo(ctx, 0); err != nil {
			t.Fatalf("down: %v", err)
		}
		var gone, canConnect bool
		if err := d.Super.QueryRow(ctx, `SELECT to_regnamespace('customers') IS NULL,
			has_database_privilege('mizan_customers_app', 'customers', 'CONNECT')`).Scan(&gone, &canConnect); err != nil {
			t.Fatal(err)
		}
		if !gone || canConnect {
			t.Fatalf("after down: schema gone %v, app CONNECT %v; want true, false", gone, canConnect)
		}
		if _, err := d.Migrations.Up(ctx); err != nil {
			t.Fatalf("up again: %v", err)
		}
		var owner string
		if err := d.Super.QueryRow(ctx, `SELECT nspowner::regrole::text FROM pg_namespace WHERE nspname = 'customers'`).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if owner != "mizan_customers_owner" {
			t.Fatalf("schema owner %q", owner)
		}
	})

	t.Run("the migration refuses to run as anyone but the owner", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(customerstest.RepoRoot(t), migrationFile))
		if err != nil {
			t.Fatal(err)
		}
		up := string(b)[strings.Index(string(b), "-- +goose Up"):strings.Index(string(b), "-- +goose Down")]
		// One simple-protocol query: an implicit transaction, rolled back on error.
		_, err = d.Super.Exec(ctx, up)
		if err == nil || !strings.Contains(err.Error(), "must run as mizan_customers_owner, not postgres") {
			t.Fatalf("superuser ran the migration: %v", err)
		}
	})

	c1 := uuid.New()
	t.Run("the app creates a customer; the service comes from mizan.service", func(t *testing.T) {
		if err := insertCustomer(ctx, d.App, onboarding, c1, 1, mac(1), "k1"); err != nil {
			t.Fatal(err)
		}
		var svc, status, tier, screening string
		if err := d.App.QueryRow(ctx, `SELECT create_service, status, tier, screening_status
			FROM customers.customers WHERE id = $1`, c1).Scan(&svc, &status, &tier, &screening); err != nil {
			t.Fatal(err)
		}
		if svc != "onboarding" || status != "pending" || tier != "basic" || screening != "not_screened" {
			t.Fatalf("got %s %s %s %s", svc, status, tier, screening)
		}
	})

	t.Run("no identity, no insert", func(t *testing.T) {
		_, err := d.App.Exec(ctx, insertCustomerSQL, uuid.New(), fakeEnvelope(), 1, mac(2), "k-noid", hash32())
		wantCode(t, err, "MC003", "")
	})

	t.Run("idempotency keys are per service", func(t *testing.T) {
		err := insertCustomer(ctx, d.App, onboarding, uuid.New(), 1, mac(3), "k1")
		wantCode(t, err, "23505", "customers_idempotency_per_service")
		if err := insertCustomer(ctx, d.App, db.Identity{Service: "prove", Actor: "system:prove"}, uuid.New(), 1, mac(3), "k1"); err != nil {
			t.Fatalf("same key from another service: %v", err)
		}
	})

	t.Run("one Emirates ID index per key version", func(t *testing.T) {
		err := insertCustomer(ctx, d.App, onboarding, uuid.New(), 1, mac(1), "k-dup")
		wantCode(t, err, "23505", "customers_emirates_id_index_key")
		// The same MAC under another key version is a different index.
		if err := insertCustomer(ctx, d.App, onboarding, uuid.New(), 2, mac(1), "k-v2"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CHECK constraints", func(t *testing.T) {
		cases := []struct {
			name, col, val string
		}{
			{"email not lower case", "email", "Test@Example.ae"},
			{"mobile not E.164", "mobile", "0501234567"},
			{"nationality lower case", "nationality", "ae"},
			{"name with a control character", "full_name", "Test\x07Person"},
			{"empty name", "full_name", ""},
			{"date of birth before 1900", "date_of_birth", "1899-12-31"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sql := fmt.Sprintf(`INSERT INTO customers.customers
					(id, full_name, date_of_birth, nationality, mobile, email,
					 emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac,
					 create_idempotency_key, create_request_hash)
					SELECT $1, v.full_name, v.date_of_birth, v.nationality, v.mobile, v.email, $2, 1, $3, $4, $5
					FROM (SELECT 'Test Person'::text AS full_name, DATE '1990-01-01' AS date_of_birth, 'AE'::char(2) AS nationality,
					             '+971501234567'::text AS mobile, 'test@example.ae'::text AS email) v0,
					LATERAL (SELECT %s) v`, overrideSelect(tc.col))
				err := exec(ctx, d.App, sql, uuid.New(), fakeEnvelope(), mac(9), "k-"+uuid.NewString()[:8], hash32(), tc.val)
				wantCode(t, err, "23514", "")
			})
		}
		t.Run("envelope of an unknown format version", func(t *testing.T) {
			env := fakeEnvelope()
			env[0] = 2
			err := exec(ctx, d.App, insertCustomerSQL, uuid.New(), env, 1, mac(10), "k-env", hash32())
			wantCode(t, err, "23514", "")
		})
		t.Run("index MAC not 32 bytes", func(t *testing.T) {
			err := exec(ctx, d.App, insertCustomerSQL, uuid.New(), fakeEnvelope(), 1, mac(11)[:31], "k-mac", hash32())
			wantCode(t, err, "23514", "")
		})
		t.Run("screened without a time", func(t *testing.T) {
			err := exec(ctx, d.App, `UPDATE customers.customers SET screening_status = 'clear' WHERE id = $1`, c1)
			wantCode(t, err, "23514", "screened_has_time")
		})
		t.Run("screened with time and list", func(t *testing.T) {
			if err := exec(ctx, d.App, `UPDATE customers.customers SET screening_status = 'clear', screened_at = now(),
				screening_list_version = 'un-2026-12-01' WHERE id = $1`, c1); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("the app cannot change columns it has no business changing", func(t *testing.T) {
		for _, col := range []string{"id", "full_name", "date_of_birth", "nationality", "mobile", "email",
			"create_service", "create_idempotency_key", "create_request_hash", "created_at", "updated_at"} {
			err := exec(ctx, d.App, fmt.Sprintf(`UPDATE customers.customers SET %s = %s WHERE id = $1`, col, col), c1)
			wantCode(t, err, "42501", "")
		}
		// Nor insert a status, screening result or calling service of its choosing.
		for _, col := range []string{"status", "screening_status", "create_service", "created_at"} {
			err := exec(ctx, d.App, fmt.Sprintf(`INSERT INTO customers.customers (id, %s) VALUES ($1, DEFAULT)`, col), uuid.New())
			wantCode(t, err, "42501", "")
		}
		for _, tbl := range []string{"customers", "kyc_records", "customer_accounts", "audit_log", "tiers", "tier_limits"} {
			err := exec(ctx, d.App, `DELETE FROM customers.`+tbl)
			wantCode(t, err, "42501", "")
		}
		for _, sql := range []string{
			`UPDATE customers.tier_limits SET amount_minor = 1`,
			`INSERT INTO customers.tiers VALUES ('vip', 'x')`,
			`INSERT INTO customers.kyc_transitions VALUES ('rejected', 'verified')`,
			`INSERT INTO customers.customer_status_transitions VALUES ('closed', 'active')`,
			`UPDATE customers.customer_accounts SET iban = iban`,
		} {
			wantCode(t, exec(ctx, d.App, sql), "42501", "")
		}
	})

	t.Run("customer status transitions", func(t *testing.T) {
		if err := exec(ctx, d.App, `UPDATE customers.customers SET status = 'active', tier = 'standard' WHERE id = $1`, c1); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.customers SET status = 'pending' WHERE id = $1`, c1), "MC002", "")
		if err := exec(ctx, d.App, `UPDATE customers.customers SET status = 'closed' WHERE id = $1`, c1); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.customers SET status = 'active' WHERE id = $1`, c1), "MC002", "")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.customers SET tier = 'gold' WHERE id = $1`, c1), "23503", "")
	})

	c2 := uuid.New()
	if err := insertCustomer(ctx, d.App, onboarding, c2, 1, mac(20), "k-c2"); err != nil {
		t.Fatal(err)
	}
	submit := func(key string) (uuid.UUID, error) {
		k := uuid.New()
		return k, exec(ctx, d.App, `INSERT INTO customers.kyc_records
			(id, customer_id, method, document_expires_on, submit_idempotency_key, submit_request_hash)
			VALUES ($1, $2, 'emirates_id_mock', '2030-01-01', $3, $4)`, k, c2, key, hash32())
	}

	t.Run("KYC state machine", func(t *testing.T) {
		k1, err := submit("kyc-1")
		if err != nil {
			t.Fatal(err)
		}
		var svc string
		if err := d.App.QueryRow(ctx, `SELECT submit_service FROM customers.kyc_records WHERE id = $1`, k1).Scan(&svc); err != nil || svc != "onboarding" {
			t.Fatalf("submit_service %q, %v", svc, err)
		}
		_, err = submit("kyc-2")
		wantCode(t, err, "23505", "kyc_one_open_per_customer")
		_, err = submit("kyc-1")
		wantCode(t, err, "23505", "") // same key: idempotency or open record, either refuses

		// The app cannot insert a record in any state but pending (no grant),
		// and even the owner cannot (trigger).
		wantCode(t, exec(ctx, d.App, `INSERT INTO customers.kyc_records (id, customer_id, method, state,
			submit_idempotency_key, submit_request_hash) VALUES ($1, $2, 'emirates_id_mock', 'verified', 'x', $3)`,
			uuid.New(), c2, hash32()), "42501", "")
		wantCode(t, asOwner(ctx, d.Super, `INSERT INTO customers.kyc_records (id, customer_id, method, state,
			submit_idempotency_key, submit_request_hash) VALUES ($1, $2, 'emirates_id_mock', 'verified', 'x', $3)`,
			uuid.New(), c2, hash32()), "MC001", "")

		verify := `UPDATE customers.kyc_records SET state = 'verified', decided_at = now(), decided_by = 'system:kyc-mock',
			expires_at = %s WHERE id = $1`
		wantCode(t, exec(ctx, d.App, fmt.Sprintf(verify, "NULL"), k1), "23514", "kyc_verified_has_expiry")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'verified', expires_at = now() WHERE id = $1`, k1),
			"23514", "kyc_decided_iff_not_pending")
		if err := exec(ctx, d.App, fmt.Sprintf(verify, "now() + interval '1 year'"), k1); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'pending', decided_at = NULL, decided_by = NULL WHERE id = $1`, k1), "MC001", "")
	})

	t.Run("KYC transitions follow the table", func(t *testing.T) {
		var k1 uuid.UUID
		if err := d.App.QueryRow(ctx, `SELECT id FROM customers.kyc_records WHERE customer_id = $1`, c2).Scan(&k1); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'rejected', rejection_reason = 'x' WHERE id = $1`, k1), "MC001", "")
		if err := exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'expired' WHERE id = $1`, k1); err != nil {
			t.Fatal(err)
		}
		// Final: nothing changes an expired record, not even its expiry.
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET expires_at = now() WHERE id = $1`, k1), "MC001", "")
		// A new submission is allowed now that nothing is open.
		k2, err := submit("kyc-3")
		if err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'rejected', decided_at = now(),
			decided_by = 'user:7' WHERE id = $1`, k2), "23514", "kyc_rejected_has_reason")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'rejected', decided_at = now(),
			decided_by = 'user:7', rejection_reason = 'Free text with a name' WHERE id = $1`, k2), "23514", "")
		if err := exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'rejected', decided_at = now(),
			decided_by = 'user:7', rejection_reason = 'document_unreadable' WHERE id = $1`, k2); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.kyc_records SET state = 'verified' WHERE id = $1`, k2), "MC001", "")
	})

	t.Run("IBANs are valid and unique", func(t *testing.T) {
		link := `INSERT INTO customers.customer_accounts (ledger_account_id, customer_id, iban, currency, product_code)
			VALUES ($1, $2, $3, 'AED', 'current')`
		if err := exec(ctx, d.App, link, uuid.New(), c2, "AE070331234567890123456"); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, link, uuid.New(), c2, "AE070331234567890123456"), "23505", "customer_accounts_iban_key")
		wantCode(t, exec(ctx, d.App, link, uuid.New(), c2, "AE080331234567890123456"), "23514", "customer_accounts_iban_valid")
		wantCode(t, exec(ctx, d.App, link, uuid.New(), c2, "GB82WEST12345698765432"), "23514", "customer_accounts_iban_valid")
		wantCode(t, exec(ctx, d.App, link, uuid.New(), uuid.New(), "AE770331234567890123457"), "23503", "customer_accounts_customer_id_fkey")
	})

	t.Run("reader and auditor see no PII", func(t *testing.T) {
		for _, pool := range []*pgxpool.Pool{d.Reader, d.Auditor} {
			for _, col := range []string{"full_name", "date_of_birth", "nationality", "mobile", "email",
				"emirates_id_envelope", "emirates_id_index_mac", "create_idempotency_key"} {
				_, err := pool.Exec(ctx, `SELECT `+col+` FROM customers.customers`)
				wantCode(t, err, "42501", "")
			}
			_, err := pool.Exec(ctx, `SELECT iban FROM customers.customer_accounts`)
			wantCode(t, err, "42501", "")
			if _, err := pool.Exec(ctx, `SELECT id, status, tier, screening_status FROM customers.customers`); err != nil {
				t.Fatal(err)
			}
		}
		_, err := d.Reader.Exec(ctx, `SELECT * FROM customers.audit_log`)
		wantCode(t, err, "42501", "")
	})

	t.Run("audit log: append-only, written only through audit(), chain verifies", func(t *testing.T) {
		rec, err := audit.NewRecorder("customers")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if err := db.WithIdentity(ctx, d.App, onboarding, func(tx pgx.Tx) error {
				return rec.Record(ctx, tx, "customer.created", c2.String(), map[string]any{"n": i})
			}); err != nil {
				t.Fatal(err)
			}
		}
		wantCode(t, exec(ctx, d.App, `INSERT INTO customers.audit_log (seq, service, actor, action, subject, hash)
			VALUES (99, 'x', 'system:x', 'a.b', 's', '\x00')`), "42501", "")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.audit_log SET actor = 'user:evil'`), "42501", "")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE customers.audit_log SET actor = 'user:evil'`), "ML014", "")
		wantCode(t, asOwner(ctx, d.Super, `DELETE FROM customers.audit_log`), "ML014", "")

		problems, err := audit.Verify(ctx, d.Auditor, "customers")
		if err != nil || len(problems) != 0 {
			t.Fatalf("verify: %v %v", problems, err)
		}
		// An insider who bypasses the triggers is detected, not prevented.
		if _, err := d.Super.Exec(ctx, `BEGIN; SET LOCAL session_replication_role = replica;
			UPDATE customers.audit_log SET actor = 'user:evil' WHERE seq = 2; COMMIT;`); err != nil {
			t.Fatal(err)
		}
		problems, err = audit.Verify(ctx, d.Auditor, "customers")
		if err != nil || len(problems) == 0 {
			t.Fatalf("tampering not detected: %v %v", problems, err)
		}
	})
}

// overrideSelect builds a SELECT list that takes every column from v0
// except col, which comes from parameter $6.
func overrideSelect(col string) string {
	out := ""
	for i, c := range []string{"full_name", "date_of_birth", "nationality", "mobile", "email"} {
		if i > 0 {
			out += ", "
		}
		if c == col {
			switch c {
			case "date_of_birth":
				out += "$6::date AS " + c
			case "nationality":
				out += "$6::char(2) AS " + c
			default:
				out += "$6::text AS " + c
			}
		} else {
			out += "v0." + c
		}
	}
	return out
}
