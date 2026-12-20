package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
)

// TestScreeningSchema drives migration 00003's rules against the database
// as the app role: what the screening tables refuse whatever the service does.
func TestScreeningSchema(t *testing.T) {
	d := customerstest.New(t)
	ctx := context.Background()

	cid, rid, kid := uuid.New(), uuid.New(), uuid.New()
	if err := insertCustomer(ctx, d.App, onboarding, cid, 1, mac(1), "s1"); err != nil {
		t.Fatal(err)
	}
	hashes := `decode(repeat('ab', 32), 'hex')`
	insertResult := `INSERT INTO customers.screening_results (id, customer_id, trigger, list_version, un_list_sha256, pep_list_sha256,
		sanctions_band, sanctions_score_bp, sanctions_entry_id, pep_band) VALUES ($1, $2, 'onboarding', 'v1', ` + hashes + `, ` + hashes + `,
		$3, $4, $5, 'clear')`

	t.Run("a hit names an entry and a score; a clear result names neither", func(t *testing.T) {
		wantCode(t, exec(ctx, d.App, insertResult, rid, cid, "potential", nil, nil), "23514", "sanctions_entry_iff_hit")
		wantCode(t, exec(ctx, d.App, insertResult, rid, cid, "clear", 9000, "1001"), "23514", "sanctions_entry_iff_hit")
		wantCode(t, exec(ctx, d.App, insertResult, rid, cid, "potential", 10001, "1001"), "23514", "")
		if err := exec(ctx, d.App, insertResult, rid, cid, "potential", 9000, "1001"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("results are append-only, even for the owner", func(t *testing.T) {
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_results SET list_version = 'v2'`), "42501", "")
		wantCode(t, asOwner(ctx, d.Super, `UPDATE customers.screening_results SET list_version = 'v2'`), "MC004", "")
		wantCode(t, asOwner(ctx, d.Super, `DELETE FROM customers.screening_results`), "MC004", "")
	})

	insertCase := `INSERT INTO customers.screening_cases (id, customer_id, result_id, previous_status) VALUES ($1, $2, $3, 'pending')`
	t.Run("one live case per customer", func(t *testing.T) {
		if err := exec(ctx, d.App, insertCase, kid, cid, rid); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, insertCase, uuid.New(), cid, rid), "23505", "screening_one_live_case")
	})

	t.Run("case states move only along the table", func(t *testing.T) {
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissed' WHERE id = $1`, kid), "23514", "case_decided_iff_decision")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'confirmed', decided_at = now(),
			decided_by = 'user:alice' WHERE id = $1`, uuid.New()), "", "") // no row: fine
		if err := exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'confirmed', decided_at = now(),
			decided_by = 'user:alice' WHERE id = $1`, kid); err != nil {
			t.Fatal(err)
		}
		// confirmed is final
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissed', approved_at = now(),
			approved_by = 'user:bob' WHERE id = $1`, kid), "MC004", "")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'open', decided_at = NULL,
			decided_by = NULL WHERE id = $1`, kid), "MC004", "")
	})

	t.Run("the approver is a second person, in the database too", func(t *testing.T) {
		c2, r2, k2 := uuid.New(), uuid.New(), uuid.New()
		if err := insertCustomer(ctx, d.App, onboarding, c2, 1, mac(2), "s2"); err != nil {
			t.Fatal(err)
		}
		if err := exec(ctx, d.App, insertResult, r2, c2, "strong", 9900, "1002"); err != nil {
			t.Fatal(err)
		}
		if err := exec(ctx, d.App, insertCase, k2, c2, r2); err != nil {
			t.Fatal(err)
		}
		if err := exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissal_requested', decided_at = now(),
			decided_by = 'user:alice' WHERE id = $1`, k2); err != nil {
			t.Fatal(err)
		}
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissed', approved_at = now(),
			approved_by = 'user:alice' WHERE id = $1`, k2), "23514", "case_approver_is_second_person")
		// A job is not a person.
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissed', approved_at = now(),
			approved_by = 'system:job' WHERE id = $1`, k2), "23514", "")
		if err := exec(ctx, d.App, `UPDATE customers.screening_cases SET state = 'dismissed', approved_at = now(),
			approved_by = 'user:bob' WHERE id = $1`, k2); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("nothing is deleted, and a case cannot change its customer", func(t *testing.T) {
		wantCode(t, exec(ctx, d.App, `DELETE FROM customers.screening_cases`), "42501", "")
		wantCode(t, exec(ctx, d.App, `UPDATE customers.screening_cases SET customer_id = $1`, uuid.New()), "42501", "")
	})

	t.Run("a suspended customer may go back to pending, and the reader sees no name", func(t *testing.T) {
		if err := exec(ctx, d.App, `UPDATE customers.customers SET status = 'suspended' WHERE id = $1`, cid); err != nil {
			t.Fatal(err)
		}
		if err := exec(ctx, d.App, `UPDATE customers.customers SET status = 'pending' WHERE id = $1`, cid); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.Reader.QueryRow(ctx, `SELECT count(*) FROM customers.screening_cases`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("reader sees %d cases, %v", n, err)
		}
		if _, err := d.Reader.Exec(ctx, `SELECT full_name FROM customers.customers`); err == nil {
			t.Fatal("the reader selected a name")
		}
		if err := d.Reader.QueryRow(ctx, `SELECT count(*) FROM customers.customers WHERE enhanced_due_diligence`).Scan(&n); err != nil {
			t.Fatalf("reader cannot read the EDD flag: %v", err)
		}
	})
}
