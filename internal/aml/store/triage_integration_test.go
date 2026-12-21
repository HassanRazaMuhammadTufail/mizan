package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var triageID = db.Identity{Service: "aml-triage", Actor: "system:aml-triage"}

func exec(p *pgxpool.Pool, who db.Identity, q string) error {
	return db.WithIdentity(context.Background(), p, who, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), q)
		return err
	})
}

func drafted(alertID string, version int32) store.TriageDraft {
	return store.TriageDraft{AlertID: alertID, AlertVersion: version, Outcome: store.TriageDrafted, RiskLevel: "medium",
		RecommendedAction: "needs_review", Confidence: 0.65,
		Rationale: []store.TriagePoint{{Point: "Five inbound transfers from X1.", EvidenceIDs: []string{"p1:in"}}},
		Refs:      map[string]string{"E1": "p1:in", "C1": "c1", "X1": "ext-1"}, Model: "fake", PromptVersion: "triage-v1",
		PromptSHA256: make([]byte, 32), ResponseSHA256: make([]byte, 32), Latency: 1234 * time.Millisecond, Attempts: 2,
		PromptTokens: 900, CompletionTokens: 80}
}

func TestTriageDrafts(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	upsert(t, st, newAlert("a", 1))
	id := "structuring:c1:a"
	src := store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "payments.events.v1", Partition: 0}
	if err := db.WithIdentity(ctx, d.App, consumerI, func(tx pgx.Tx) error {
		_, err := st.InsertMovements(ctx, tx, src, []store.Movement{{ID: "p1:in", PaymentID: "p1", CustomerID: "c1",
			AccountRef: "a1", Direction: store.In, Channel: store.ChannelTransfer, AmountMinor: 950000, Currency: "AED",
			OccurredAt: t0, CounterpartyRef: "ext-1"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Staff read before any draft: the alert exists, the draft does not.
	if _, _, err := st.LatestTriageDraft(ctx, analyst, id); !errors.Is(err, store.ErrNoTriageDraft) {
		t.Fatalf("no draft yet: %v", err)
	}
	if _, _, err := st.LatestTriageDraft(ctx, analyst, "structuring:c1:none"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown alert: %v", err)
	}

	pending, err := st.PendingTriage(ctx, triageID, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending: %v %v", pending, err)
	}
	ev, err := st.TriageEvidence(ctx, triageID, pending[0].EvidenceIds)
	if err != nil || len(ev) != 1 || ev[0].AmountMinor != 950000 || ev[0].CounterpartyRef.String != "ext-1" {
		t.Fatalf("evidence: %+v %v", ev, err)
	}

	// One draft per version; the second save writes nothing.
	for i, want := range []bool{true, false} {
		ok, err := st.SaveTriageDraft(ctx, triageID, drafted(id, 1))
		if err != nil || ok != want {
			t.Fatalf("save %d: %v %v", i, ok, err)
		}
	}
	if pending, _ = st.PendingTriage(ctx, triageID, 10); len(pending) != 0 {
		t.Fatal("a drafted version is still pending")
	}
	a, got, err := st.LatestTriageDraft(ctx, analyst, id)
	if err != nil || a.Version != 1 || got.Confidence != 0.65 || got.RiskLevel != "medium" || got.Attempts != 2 ||
		got.Latency != 1234*time.Millisecond || got.Refs["X1"] != "ext-1" || len(got.Rationale) != 1 ||
		got.Rationale[0].EvidenceIDs[0] != "p1:in" || got.Actor != "system:aml-triage" || got.Service != "aml-triage" {
		t.Fatalf("read back: %+v %v", got, err)
	}

	// The engine extends the alert: the draft is now for an older version,
	// and the new version is pending.
	upsert(t, st, newAlert("a", 2))
	if pending, _ = st.PendingTriage(ctx, triageID, 10); len(pending) != 1 || pending[0].Version != 2 {
		t.Fatalf("version 2 not pending: %v", pending)
	}
	if a, got, _ = st.LatestTriageDraft(ctx, analyst, id); a.Version != 2 || got.AlertVersion != 1 {
		t.Fatalf("stale draft: alert v%d draft v%d", a.Version, got.AlertVersion)
	}
	// A refused draft keeps the code and hashes only.
	ref := store.TriageDraft{AlertID: id, AlertVersion: 2, Outcome: store.TriageRefused, RefusalCode: "unknown_evidence",
		Model: "fake", PromptVersion: "triage-v1", PromptSHA256: make([]byte, 32), ResponseSHA256: make([]byte, 32), Attempts: 1}
	if ok, err := st.SaveTriageDraft(ctx, triageID, ref); err != nil || !ok {
		t.Fatalf("refused: %v %v", ok, err)
	}
	// Closed or escalated alerts are not triaged.
	if _, err := st.EscalateAlert(ctx, analyst, id); err != nil {
		t.Fatal(err)
	}
	upsert(t, st, newAlert("a", 3))
	if pending, _ = st.PendingTriage(ctx, triageID, 10); len(pending) != 0 {
		t.Fatal("an escalated alert is pending triage")
	}

	// Audit: two drafts written, staff reads recorded.
	var n int
	if err := d.Auditor.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action IN ('triage.drafted','triage.refused')),
		count(*) FILTER (WHERE action = 'triage.viewed') FROM aml.audit_log WHERE subject = $1`, id).Scan(&n, new(int)); err != nil || n != 2 {
		t.Fatalf("audited drafts: %d %v", n, err)
	}

	// The schema's refusals. Alert b is open, so only the triage guard
	// stands in the way of the triage actor's writes.
	upsert(t, st, newAlert("b", 1))
	for _, c := range []struct {
		name string
		err  func() error
		code string
	}{
		{"draft ahead of its alert", func() error {
			_, err := st.SaveTriageDraft(ctx, triageID, drafted(id, 9))
			return err
		}, "MA011"},
		{"refused with a risk", func() error {
			return exec(d.App, triageID, `INSERT INTO aml.triage_drafts (alert_id, alert_version, outcome, risk_level,
				refusal_code, model, prompt_version, latency_ms, attempts, prompt_tokens, completion_tokens)
				VALUES ('`+id+`', 3, 'refused', 'high', 'x', 'fake', 'triage-v1', 0, 0, 0, 0)`)
		}, "23514"},
		{"drafted without a rationale", func() error {
			return exec(d.App, triageID, `INSERT INTO aml.triage_drafts (alert_id, alert_version, outcome, risk_level,
				recommended_action, confidence, model, prompt_version, latency_ms, attempts, prompt_tokens, completion_tokens)
				VALUES ('`+id+`', 3, 'drafted', 'high', 'escalate', 0.9, 'fake', 'triage-v1', 0, 1, 0, 0)`)
		}, "23514"},
		{"app edits a draft", func() error { return exec(d.App, triageID, "UPDATE aml.triage_drafts SET model = 'x'") }, "42501"},
		{"app deletes a draft", func() error { return exec(d.App, triageID, "DELETE FROM aml.triage_drafts") }, "42501"},
		{"owner edits a draft", func() error { return exec(d.Super, triageID, "UPDATE aml.triage_drafts SET model = 'x'") }, "MA004"},
		{"triage actor reviews an alert", func() error {
			_, err := st.AssignAlert(ctx, triageID, "structuring:c1:b", "user:a")
			return err
		}, "MA011"},
		{"triage actor raises an alert", func() error {
			return st.Engine(ctx, triageID, func(et *store.EngineTx) error {
				_, err := et.UpsertAlert(ctx, newAlert("z", 1))
				return err
			})
		}, "MA011"},
		{"triage actor writes an alert directly", func() error {
			return exec(d.App, triageID, "UPDATE aml.alerts SET status = 'closed_no_action', close_reason = 'low_risk' WHERE id = 'structuring:c1:b'")
		}, "MA011"},
		{"budget goes backwards", func() error {
			if _, err := st.ReserveTriageCall(ctx, triageID, t0, 10, 10); err != nil {
				return err
			}
			return exec(d.App, triageID, "UPDATE aml.triage_budget SET calls = 0")
		}, "MA011"},
	} {
		err := c.err()
		mapped := (c.code == "MA011" && errors.Is(err, store.ErrImmutable)) ||
			(c.code == "23514" && errors.Is(err, store.ErrInvalid))
		if pgCode(err) != c.code && !mapped {
			t.Errorf("%s: got %v, want %s", c.name, err, c.code)
		}
	}
	upsert(t, st, newAlert("c", 1)) // the engine still writes alerts
	if _, err := st.AssignAlert(ctx, analyst, "structuring:c1:b", "user:analyst-1"); err != nil {
		t.Fatalf("staff still review alerts: %v", err)
	}

	// The reader sees drafts.
	if err := d.Reader.QueryRow(ctx, "SELECT count(*) FROM aml.triage_drafts").Scan(&n); err != nil || n != 2 {
		t.Fatalf("reader: %d %v", n, err)
	}
}

func TestTriageBudget(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 1, 23, 59, 0, 0, time.UTC)
	for i, want := range []bool{true, true, false} {
		if ok, err := st.ReserveTriageCall(ctx, triageID, day, 2, 1000); err != nil || ok != want {
			t.Fatalf("call %d: %v %v", i, ok, err)
		}
	}
	// The next UTC day starts again.
	if ok, err := st.ReserveTriageCall(ctx, triageID, day.Add(2*time.Minute), 2, 1000); err != nil || !ok {
		t.Fatalf("next day: %v %v", ok, err)
	}
	// Tokens: at the cap, no more calls.
	if err := st.AddTriageTokens(ctx, triageID, day.Add(2*time.Minute), 1000); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.ReserveTriageCall(ctx, triageID, day.Add(2*time.Minute), 100, 1000); ok {
		t.Fatal("token cap ignored")
	}
	calls, tokens, err := st.TriageUsage(ctx, triageID, day.Add(2*time.Minute))
	if err != nil || calls != 1 || tokens != 1000 {
		t.Fatalf("usage: %d %d %v", calls, tokens, err)
	}
}

// TestTriageRoleGrants: the worker's own login (mizan_aml_triage) reads
// alerts and inserts a draft, and is refused everything else by privilege
// (42501), not by the MA011 trigger, which would answer differently.
func TestTriageRoleGrants(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	app, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	tst, err := store.New(d.Triage)
	if err != nil {
		t.Fatal(err)
	}
	upsert(t, app, newAlert("a", 1))
	id := "structuring:c1:a"

	pending, err := tst.PendingTriage(ctx, triageID, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("triage login reads alerts: %v %v", pending, err)
	}
	if ok, err := tst.SaveTriageDraft(ctx, triageID, drafted(id, 1)); err != nil || !ok {
		t.Fatalf("triage login inserts a draft: %v %v", ok, err)
	}
	if ok, err := tst.ReserveTriageCall(ctx, triageID, t0, 10, 1000); err != nil || !ok {
		t.Fatalf("triage login keeps the budget: %v %v", ok, err)
	}
	if err := tst.AddTriageTokens(ctx, triageID, t0, 50); err != nil {
		t.Fatalf("triage login adds tokens: %v", err)
	}

	// Refused by privilege. Each statement is allowed to the app login or
	// would hit a trigger, so 42501 can only come from the grants.
	for _, c := range []struct{ name, q string }{
		{"update alerts", "UPDATE aml.alerts SET status = 'closed_no_action', close_reason = 'low_risk'"},
		{"update alerts evidence", "UPDATE aml.alerts SET version = version + 1"},
		{"insert alerts", `INSERT INTO aml.alerts (id, rule, customer_id, customer_ids, window_start, window_end, evidence_ids, reason, version)
			VALUES ('structuring:c1:z', 'structuring', 'c1', '{c1}', now(), now(), '{p1:in}', 'x', 1)`},
		{"delete alerts", "DELETE FROM aml.alerts"},
		{"update drafts", "UPDATE aml.triage_drafts SET model = 'x'"},
		{"delete drafts", "DELETE FROM aml.triage_drafts"},
		{"update budget day", "UPDATE aml.triage_budget SET day = day + 1"},
		{"delete budget", "DELETE FROM aml.triage_budget"},
		{"insert movements", "INSERT INTO aml.movements (id) VALUES ('x')"},
		{"update movements", "UPDATE aml.movements SET state = 'evaluated'"},
		{"read alert history", "SELECT * FROM aml.alert_history"},
		{"read audit log", "SELECT * FROM aml.audit_log"},
		{"write audit log", "INSERT INTO aml.audit_log (service, actor, action, subject) VALUES ('a', 'b', 'c', 'd')"},
		{"insert draft with a forged actor", `INSERT INTO aml.triage_drafts (alert_id, alert_version, outcome, risk_level,
			recommended_action, confidence, rationale, model, prompt_version, latency_ms, attempts, prompt_tokens,
			completion_tokens, actor) VALUES ('` + id + `', 1, 'drafted', 'low', 'needs_review', 0.5, '[]', 'f', 'v', 0, 1, 0, 0, 'x')`},
	} {
		if err := exec(d.Triage, triageID, c.q); pgCode(err) != "42501" {
			t.Errorf("%s: got %v, want 42501", c.name, err)
		}
	}
	// The trigger is still there for a login that has the app's privileges.
	if err := exec(d.App, triageID, "UPDATE aml.alerts SET status = 'closed_no_action', close_reason = 'low_risk'"); pgCode(err) != "MA011" {
		t.Errorf("app login as the triage actor: %v, want MA011", err)
	}

	// Every other table in the schema, the STR tables included once they
	// exist, is closed to the triage role.
	rows, err := d.Super.Query(ctx, `SELECT c.relname, p
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace,
		     unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE', 'TRUNCATE', 'REFERENCES', 'TRIGGER']) p
		WHERE n.nspname = 'aml' AND c.relkind IN ('r', 'p', 'v', 'm', 'S')
		  AND has_table_privilege('mizan_aml_triage', c.oid, p)
		ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	allowed := map[string]bool{"alerts:SELECT": true, "movements:SELECT": true, "triage_drafts:SELECT": true,
		"triage_budget:SELECT": true}
	for rows.Next() {
		var rel, priv string
		if err := rows.Scan(&rel, &priv); err != nil {
			t.Fatal(err)
		}
		if !allowed[rel+":"+priv] {
			t.Errorf("triage role holds %s on aml.%s", priv, rel)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Column privileges: INSERT on drafts and budget, UPDATE on the counters.
	var n int
	if err := d.Super.QueryRow(ctx, `SELECT count(*) FROM information_schema.column_privileges
		WHERE grantee = 'mizan_aml_triage' AND table_schema = 'aml'
		  AND privilege_type <> 'SELECT' AND table_name NOT IN ('triage_drafts', 'triage_budget')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("write grants outside drafts and budget: %d %v", n, err)
	}
	if err := d.Super.QueryRow(ctx, `SELECT count(*) FROM information_schema.column_privileges
		WHERE grantee = 'mizan_aml_triage' AND table_name = 'triage_drafts' AND privilege_type <> 'INSERT'
		  AND privilege_type <> 'SELECT'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("drafts column grants beyond INSERT: %d %v", n, err)
	}
}
