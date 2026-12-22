package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var (
	engineID  = db.Identity{Service: "aml", Actor: "system:aml-engine"}
	analyst   = db.Identity{Service: "aml", Actor: "user:analyst-1"}
	consumerI = db.Identity{Service: "aml", Actor: "system:aml-consumer"}
	t0        = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
)

func newAlert(id string, version int32) store.NewAlert {
	return store.NewAlert{ID: "structuring:c1:" + id, Rule: "structuring", CustomerID: "c1", CustomerIds: []string{"c1"},
		WindowStart: t0, WindowEnd: t0.Add(time.Hour * time.Duration(version)), EvidenceIds: []string{"p1:in"},
		Reason: "5 inbound transfers", Version: version}
}

func upsert(t *testing.T, st *store.Store, a store.NewAlert) bool {
	t.Helper()
	var changed bool
	err := st.Engine(context.Background(), engineID, func(et *store.EngineTx) error {
		var err error
		changed, err = et.UpsertAlert(context.Background(), a)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func pgCode(err error) string {
	if pe, ok := db.AsPgError(err); ok {
		return pe.Code
	}
	return ""
}

func TestAlertLifecycle(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}

	// Raised once; the same version again changes nothing; a newer one extends.
	if !upsert(t, st, newAlert("a", 1)) || upsert(t, st, newAlert("a", 1)) {
		t.Fatal("raise, then replaying version 1, should write once")
	}
	if !upsert(t, st, newAlert("a", 2)) || upsert(t, st, newAlert("a", 1)) {
		t.Fatal("version 2 extends; an older version changes nothing")
	}
	id := "structuring:c1:a"
	// New evidence under a lower version (an engine restarted with stricter
	// thresholds) is added to what is stored, once.
	low := newAlert("merge", 5)
	low.EvidenceIds = []string{"p1:in", "p2:in"}
	upsert(t, st, low)
	low.Version, low.EvidenceIds, low.CustomerIds = 1, []string{"p3:in", "p2:in"}, []string{"c0", "c1"}
	if !upsert(t, st, low) || upsert(t, st, low) {
		t.Fatal("new evidence under a lower version should be applied once")
	}
	if m, _, err := st.GetAlert(ctx, analyst, low.ID); err != nil || m.Version != 6 ||
		!slices.Equal(m.EvidenceIds, []string{"p1:in", "p2:in", "p3:in"}) || !slices.Equal(m.CustomerIds, []string{"c0", "c1"}) {
		t.Fatalf("merged: %+v %v", m, err)
	}

	if _, err := st.CloseAlert(ctx, analyst, "structuring:c1:none", "false_positive"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closing an unknown alert: %v", err)
	}
	a, err := st.AssignAlert(ctx, analyst, id, "user:analyst-2")
	if err != nil || a.Status != store.StatusUnderReview || a.AssignedTo.String != "user:analyst-2" {
		t.Fatalf("assign: %+v %v", a, err)
	}
	if a, err = st.CloseAlert(ctx, analyst, id, "false_positive"); err != nil || a.Status != store.StatusClosedNoAction {
		t.Fatalf("close: %+v %v", a, err)
	}
	var se store.StatusError
	if _, err := st.EscalateAlert(ctx, analyst, id); !errors.As(err, &se) || se.Status != store.StatusClosedNoAction {
		t.Fatalf("escalating a closed alert: %v", err)
	}
	// New evidence reopens it.
	upsert(t, st, newAlert("a", 3))
	a, _, err = st.GetAlert(ctx, analyst, id)
	if err != nil || a.Status != store.StatusOpen || a.CloseReason.Valid || a.Version != 3 {
		t.Fatalf("reopened: %+v %v", a, err)
	}
	if a, err = st.EscalateAlert(ctx, analyst, id); err != nil || a.Status != store.StatusEscalated {
		t.Fatalf("escalate: %+v %v", a, err)
	}
	// An escalated alert cannot be assigned again (closing it, with no live
	// STR, is allowed: TestStrLifecycle).
	if _, err := st.AssignAlert(ctx, analyst, id, "user:x"); !errors.Is(err, store.ErrStatus) {
		t.Fatalf("assigning an escalated alert: %v", err)
	}
	// The engine still adds evidence to an escalated alert, which stays escalated.
	upsert(t, st, newAlert("a", 4))
	a, h, err := st.GetAlert(ctx, analyst, id)
	if err != nil || a.Status != store.StatusEscalated || a.Version != 4 {
		t.Fatalf("after extension: %+v %v", a, err)
	}
	var kinds []string
	for _, e := range h {
		kinds = append(kinds, string(e.Kind)+"/"+e.Actor)
	}
	want := []string{"raised/system:aml-engine", "extended/system:aml-engine", "assigned/user:analyst-1",
		"closed/user:analyst-1", "reopened/system:aml-engine", "escalated/user:analyst-1", "extended/system:aml-engine"}
	if len(kinds) != len(want) {
		t.Fatalf("history %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("history %v, want %v", kinds, want)
		}
	}

	// Paging, newest first.
	for _, s := range []string{"b", "c", "d"} {
		upsert(t, st, newAlert(s, 1))
	}
	var seen []string
	key := store.PageKey{}
	for {
		page, err := st.ListAlerts(ctx, analyst, store.Filter{CustomerID: "c1"}, key, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range page {
			seen = append(seen, a.ID)
		}
		if len(page) < 2 {
			break
		}
		key = store.PageKey{CreatedAt: page[1].CreatedAt, ID: page[1].ID}
	}
	if len(seen) != 5 {
		t.Fatalf("paged %v", seen)
	}
	open, err := st.ListAlerts(ctx, analyst, store.Filter{Statuses: []store.AlertStatus{store.StatusEscalated}}, store.PageKey{}, 10)
	if err != nil || len(open) != 1 || open[0].ID != id {
		t.Fatalf("status filter: %v %v", open, err)
	}

	// Every staff action and read is in the audit log, and the chain holds.
	var n int
	if err := d.Auditor.QueryRow(ctx, "SELECT count(*) FROM aml.audit_log WHERE subject = $1", id).Scan(&n); err != nil || n < 5 {
		t.Fatalf("audit rows for the alert: %d %v", n, err)
	}
	if probs, err := audit.Verify(ctx, d.Auditor, "aml"); err != nil || len(probs) != 0 {
		t.Fatalf("verify_audit: %v %v", probs, err)
	}
}

// TestSchemaRefuses: what the triggers and grants refuse, whoever asks.
func TestSchemaRefuses(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, _ := store.New(d.App)
	upsert(t, st, newAlert("a", 1))
	id := "structuring:c1:a"
	run := func(p *pgxpool.Pool, who db.Identity, q string, args ...any) error {
		return db.WithIdentity(ctx, p, who, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err })
	}
	for _, c := range []struct {
		name string
		pool *pgxpool.Pool
		who  db.Identity
		q    string
		code string
	}{
		{"staff edits evidence", d.App, analyst, "UPDATE aml.alerts SET reason = 'x', status = 'escalated' WHERE id = '" + id + "'", "MA002"},
		{"engine edits the review", d.App, engineID, "UPDATE aml.alerts SET version = 2, status = 'escalated' WHERE id = '" + id + "'", "MA002"},
		{"version backwards", d.App, engineID, "UPDATE aml.alerts SET version = 0 WHERE id = '" + id + "'", "MA002"},
		{"open to open", d.App, analyst, "UPDATE aml.alerts SET status = 'open' WHERE id = '" + id + "'", "MA001"},
		{"close without reason", d.App, analyst, "UPDATE aml.alerts SET status = 'closed_no_action' WHERE id = '" + id + "'", "23514"},
		{"review without assignee", d.App, analyst, "UPDATE aml.alerts SET status = 'under_review' WHERE id = '" + id + "'", "23514"},
		{"raise as escalated", d.App, engineID, "INSERT INTO aml.alerts (id, rule, customer_id, customer_ids, window_start, window_end, evidence_ids, reason, version, status) VALUES ('velocity:c2:x', 'velocity', 'c2', '{c2}', now(), now(), '{x:in}', 'r', 1, 'escalated')", "42501"},
		{"app deletes an alert", d.App, engineID, "DELETE FROM aml.alerts", "42501"},
		{"app writes history", d.App, engineID, "INSERT INTO aml.alert_history (alert_id, kind, to_status, version, service, actor) VALUES ('" + id + "', 'closed', 'closed_no_action', 1, 'aml', 'user:x')", "42501"},
		{"app writes the audit log", d.App, engineID, "INSERT INTO aml.audit_log (service, actor, action, subject) VALUES ('aml', 'user:x', 'a.b', 's')", "42501"},
		{"app reads the inbox", d.App, engineID, "SELECT * FROM aml.inbox", "42501"},
		{"reader updates", d.Reader, analyst, "UPDATE aml.alerts SET status = 'escalated'", "42501"},
		{"owner rewrites history", d.Super, analyst, "UPDATE aml.alert_history SET actor = 'user:other'", "MA004"},
		{"owner deletes an alert", d.Super, analyst, "DELETE FROM aml.alerts", "MA004"},
		{"owner deletes the cursor", d.Super, analyst, "DELETE FROM aml.engine_cursor", "MA004"},
		{"no identity", d.App, db.Identity{Service: "aml", Actor: "nobody"}, "UPDATE aml.alerts SET status = 'escalated' WHERE id = '" + id + "'", "MA003"},
	} {
		if err := run(c.pool, c.who, c.q); pgCode(err) != c.code {
			t.Errorf("%s: got %v, want SQLSTATE %s", c.name, err, c.code)
		}
	}

	// Movements: inserted pending, moved once, never edited or deleted.
	src := store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "payments.events.v1", Partition: 1}
	m := store.Movement{ID: "p9:in", PaymentID: "p9", CustomerID: "c1", AccountRef: "a1", Direction: store.In,
		Channel: store.ChannelTransfer, AmountMinor: 100, Currency: "AED", OccurredAt: t0}
	for i := 0; i < 2; i++ {
		var n int
		err := db.WithIdentity(ctx, d.App, consumerI, func(tx pgx.Tx) error {
			var err error
			n, err = st.InsertMovements(ctx, tx, src, []store.Movement{m})
			return err
		})
		if err != nil || n != 1-i {
			t.Fatalf("insert %d: %d %v", i, n, err)
		}
	}
	for _, c := range []struct{ q, code string }{
		{"UPDATE aml.movements SET amount_minor = 1", "42501"},
		{"UPDATE aml.movements SET state = 'pending'", "MA005"},
		{"DELETE FROM aml.movements", "42501"},
	} {
		if err := run(d.App, engineID, c.q); pgCode(err) != c.code {
			t.Errorf("%s: got %v, want %s", c.q, err, c.code)
		}
	}
	if err := run(d.App, engineID, "UPDATE aml.movements SET state = 'evaluated'"); err != nil {
		t.Fatal(err)
	}
	if err := run(d.App, engineID, "UPDATE aml.movements SET state = 'late'"); pgCode(err) != "MA005" {
		t.Fatalf("a finished movement is final: %v", err)
	}
	if err := run(d.Super, engineID, "DELETE FROM aml.movements"); pgCode(err) != "MA004" {
		t.Fatalf("movements are kept: %v", err)
	}
}

// TestMigrationRoundTrip: down and up again, as the owner.
func TestMigrationRoundTrip(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	if _, err := d.Migrations.DownTo(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.Reader.QueryRow(ctx, "SELECT count(*) FROM aml.engine_cursor").Scan(&n); err != nil || n != 1 {
		t.Fatalf("cursor after round trip: %d %v", n, err)
	}
}
