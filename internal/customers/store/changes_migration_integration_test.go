package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

func asActor(ctx context.Context, pool *pgxpool.Pool, actor, sql string, args ...any) error {
	return db.WithIdentity(ctx, pool, db.Identity{Service: "console", Actor: actor}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// TestChangeRequestSchema drives migration 00004's rules as the app role:
// what a change request refuses whatever the service does.
func TestChangeRequestSchema(t *testing.T) {
	d := customerstest.New(t)
	ctx := context.Background()

	cid := uuid.New()
	if err := insertCustomer(ctx, d.App, onboarding, cid, 1, mac(1), "c1"); err != nil {
		t.Fatal(err)
	}
	insert := func(actor string, id uuid.UUID, kind, extra string, ttl string) error {
		cols, vals := "", ""
		if extra != "" {
			cols, vals = ", "+extra, ", 'AED', 'single_payment'"
		}
		return asActor(ctx, d.App, actor, `INSERT INTO customers.change_requests (id, customer_id, kind, reason_code, expires_at,
			request_idempotency_key, request_hash`+cols+`) VALUES ($1, $2, $3, 'review', now() + $4::interval, $5,
			decode(repeat('ab', 32), 'hex')`+vals+`)`, id, cid, kind, ttl, id.String())
	}

	t.Run("the maker is the current person; the shape follows the kind; the window is bounded", func(t *testing.T) {
		wantCode(t, insert("system:job", uuid.New(), "edd_clear", "", "1 hour"), "23514", "change_requested_by_person")
		wantCode(t, insert("user:alice", uuid.New(), "tier_change", "", "1 hour"), "23514", "change_shape")
		wantCode(t, insert("user:alice", uuid.New(), "edd_clear", "", "31 days"), "23514", "change_expiry_window")
		// A freeze lift must name the customer's confirmed case (insert trigger).
		wantCode(t, insert("user:alice", uuid.New(), "freeze_lift", "", "1 hour"), "MC007", "")
		wantCode(t, asActor(ctx, d.App, "user:alice", `INSERT INTO customers.change_requests (id, customer_id, kind, reason_code,
			expires_at, request_idempotency_key, request_hash, limit_currency, limit_kind) VALUES ($1, $2, 'limit_override', 'r',
			now() + interval '1 hour', 'k', decode(repeat('ab', 32), 'hex'), 'USD', 'single_payment')`, uuid.New(), cid), "MC007", "")
		// The app cannot choose the maker, the state or a decision.
		wantCode(t, asActor(ctx, d.App, "user:alice", `INSERT INTO customers.change_requests (id, customer_id, kind, reason_code,
			expires_at, request_idempotency_key, request_hash, requested_by) VALUES ($1, $2, 'edd_clear', 'r', now() + interval '1 hour',
			'k2', decode(repeat('ab', 32), 'hex'), 'user:bob')`, uuid.New(), cid), "42501", "")
	})

	edd := uuid.New()
	t.Run("one pending request per kind", func(t *testing.T) {
		if err := insert("user:alice", edd, "edd_clear", "", "1 hour"); err != nil {
			t.Fatal(err)
		}
		var by, svc string
		if err := d.App.QueryRow(ctx, `SELECT requested_by, requested_service FROM customers.change_requests WHERE id = $1`, edd).Scan(&by, &svc); err != nil ||
			by != "user:alice" || svc != "console" {
			t.Fatalf("maker %q service %q %v", by, svc, err)
		}
		wantCode(t, insert("user:bob", uuid.New(), "edd_clear", "", "1 hour"), "23505", "change_one_pending")
	})

	t.Run("a decision is the current person's, not the maker's, and only the function approves", func(t *testing.T) {
		wantCode(t, asActor(ctx, d.App, "user:alice", `UPDATE customers.change_requests SET state = 'rejected', decided_at = now(),
			decided_by = 'user:alice' WHERE id = $1`, edd), "23514", "change_checker_is_second_person")
		wantCode(t, asActor(ctx, d.App, "user:bob", `UPDATE customers.change_requests SET state = 'rejected', decided_at = now(),
			decided_by = 'user:carol' WHERE id = $1`, edd), "MC005", "")
		wantCode(t, asActor(ctx, d.App, "user:bob", `UPDATE customers.change_requests SET state = 'approved', decided_at = now(),
			decided_by = 'user:bob' WHERE id = $1`, edd), "MC005", "")
		wantCode(t, asActor(ctx, d.App, "user:bob", `UPDATE customers.change_requests SET state = 'expired', decided_at = now() WHERE id = $1`, edd), "MC005", "")
		wantCode(t, asActor(ctx, d.App, "user:bob", `UPDATE customers.change_requests SET reason_code = 'other' WHERE id = $1`, edd), "42501", "")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE customers.change_requests SET reason_code = 'other' WHERE id = $1`, edd), "MC005", "")
		wantCode(t, asActor(ctx, d.App, "user:alice", `SELECT customers.approve_change($1)`, edd), "23514", "change_checker_is_second_person")
		if err := asActor(ctx, d.App, "user:bob", `SELECT customers.approve_change($1)`, edd); err != nil {
			t.Fatal(err)
		}
		var state, by string
		if err := d.App.QueryRow(ctx, `SELECT state::text, decided_by FROM customers.change_requests WHERE id = $1`, edd).Scan(&state, &by); err != nil ||
			state != "approved" || by != "user:bob" {
			t.Fatalf("%s %s %v", state, by, err)
		}
		// Final: approving again, rejecting or expiring it are refused.
		wantCode(t, asActor(ctx, d.App, "user:carol", `SELECT customers.approve_change($1)`, edd), "MC005", "")
		wantCode(t, asActor(ctx, d.App, "user:carol", `UPDATE customers.change_requests SET state = 'rejected', decided_at = now(),
			decided_by = 'user:carol' WHERE id = $1`, edd), "MC005", "")
	})

	t.Run("an expired request cannot be approved or rejected, only expired", func(t *testing.T) {
		stale := uuid.New()
		if err := insert("user:alice", stale, "limit_override", "limit_currency, limit_kind", "1 millisecond"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Super.Exec(ctx, `SELECT pg_sleep(0.05)`); err != nil {
			t.Fatal(err)
		}
		wantCode(t, asActor(ctx, d.App, "user:bob", `SELECT customers.approve_change($1)`, stale), "MC006", "")
		wantCode(t, asActor(ctx, d.App, "user:bob", `UPDATE customers.change_requests SET state = 'rejected', decided_at = now(),
			decided_by = 'user:bob' WHERE id = $1`, stale), "MC006", "")
		if err := asActor(ctx, d.App, "system:change-expiry", `UPDATE customers.change_requests SET state = 'expired', decided_at = now() WHERE id = $1`, stale); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the reader sees requests but not new contact details", func(t *testing.T) {
		var n int
		if err := d.Reader.QueryRow(ctx, `SELECT count(*) FROM customers.change_requests`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("reader sees %d, %v", n, err)
		}
		for _, col := range []string{"new_mobile", "new_email", "request_hash"} {
			if _, err := d.Reader.Exec(ctx, `SELECT `+col+` FROM customers.change_requests`); err == nil {
				t.Fatalf("the reader selected %s", col)
			}
		}
	})
}
