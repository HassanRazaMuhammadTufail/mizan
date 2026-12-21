package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var (
	drafter  = db.Identity{Service: "aml", Actor: "user:analyst-1"}
	other    = db.Identity{Service: "aml", Actor: "user:analyst-2"} // staff, not an officer
	officer1 = db.Identity{Service: "aml", Actor: "user:co-1"}
	officer2 = db.Identity{Service: "aml", Actor: "user:co-2"}
	entity   = goaml.Entity{RentityID: 4021}
)

// A name that must never leave the case: not in logs, audit rows or errors.
const secretName = "Rashid Almaren"

const narrative = "Customer " + secretName + " split cash deposits below the threshold.\nSee case notes."

// strFixture is a migrated database with two compliance officers and, for
// each suffix, an escalated structuring alert over two AED movements.
func strFixture(t *testing.T, suffixes ...string) (amltest.DB, *store.Store) {
	t.Helper()
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Super.Exec(ctx, "INSERT INTO aml.compliance_officers (actor) VALUES ('user:co-1'), ('user:co-2')"); err != nil {
		t.Fatal(err)
	}
	for _, s := range suffixes {
		ms := []store.Movement{
			{ID: "p" + s + "1:in", PaymentID: "p" + s + "1", CustomerID: "c1", AccountRef: "acct-1", Direction: store.In,
				Channel: store.ChannelTransfer, AmountMinor: 4_900_000, Currency: "AED", OccurredAt: t0, CounterpartyRef: "ext-9f2c"},
			{ID: "p" + s + "2:out", PaymentID: "p" + s + "2", CustomerID: "c1", AccountRef: "acct-1", Direction: store.Out,
				Channel: store.ChannelTransfer, AmountMinor: 4_850_000, Currency: "AED", OccurredAt: t0.Add(time.Hour)},
		}
		err := db.WithIdentity(ctx, d.App, consumerI, func(tx pgx.Tx) error {
			_, err := st.InsertMovements(ctx, tx, store.Source{Group: "aml.alerts", EventID: uuid.New(),
				Topic: "payments.events.v1", Partition: 0}, ms)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		a := newAlert(s, 1)
		a.EvidenceIds = []string{ms[1].ID, ms[0].ID}
		upsert(t, st, a)
		if _, err := st.EscalateAlert(ctx, analyst, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	return d, st
}

func TestStrLifecycle(t *testing.T) {
	d, st := strFixture(t, "a", "b", "c")
	ctx := context.Background()
	alertA := "structuring:c1:a"

	// Drafting needs an escalated alert.
	upsert(t, st, newAlert("open", 1))
	var se store.StatusError
	if _, err := st.DraftStr(ctx, drafter, "structuring:c1:open", "STRUCTURING", narrative); !errors.As(err, &se) {
		t.Fatalf("draft from an open alert: %v", err)
	}
	if _, err := st.DraftStr(ctx, drafter, "structuring:c1:none", "STRUCTURING", narrative); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("draft from no alert: %v", err)
	}

	c, err := st.DraftStr(ctx, drafter, alertA, "STRUCTURING", narrative)
	if err != nil || c.State != store.StrDrafted || c.DraftedBy != drafter.Actor || len(c.EvidenceIds) != 2 {
		t.Fatalf("draft: %+v %v", c, err)
	}
	if _, err := st.DraftStr(ctx, other, alertA, "STRUCTURING", "again"); !errors.Is(err, store.ErrLiveStr) {
		t.Fatalf("a second live STR: %v", err)
	}
	if _, err := st.CloseAlert(ctx, analyst, alertA, "false_positive"); !errors.Is(err, store.ErrLiveStr) {
		t.Fatalf("closing an alert with a live STR: %v", err)
	}

	// Export before approval, self-approval, approval by staff who is not an
	// officer: all refused.
	if _, err := st.ExportStr(ctx, officer1, c.ID, entity); !errors.Is(err, store.ErrStrState) {
		t.Fatalf("export of a draft: %v", err)
	}
	if _, err := st.ApproveStr(ctx, drafter, c.ID); !errors.Is(err, store.ErrSeparation) {
		t.Fatalf("self-approval: %v", err)
	}
	if _, err := st.ApproveStr(ctx, other, c.ID); !errors.Is(err, store.ErrNotOfficer) {
		t.Fatalf("approval by a non-officer: %v", err)
	}
	if _, err := st.ApproveStr(ctx, officer1, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("approving no STR: %v", err)
	}
	if c, err = st.ApproveStr(ctx, officer1, c.ID); err != nil || c.State != store.StrApproved ||
		c.ApprovedBy.String != officer1.Actor || !c.ApprovedAt.Valid {
		t.Fatalf("approve: %+v %v", c, err)
	}
	if _, err := st.ApproveStr(ctx, officer2, c.ID); !errors.Is(err, store.ErrStrState) {
		t.Fatalf("approving twice: %v", err)
	}
	if _, err := st.ExportStr(ctx, other, c.ID, entity); !errors.Is(err, store.ErrNotOfficer) {
		t.Fatalf("export by a non-officer: %v", err)
	}

	x1, err := st.ExportStr(ctx, officer2, c.ID, entity)
	if err != nil || x1.Str.State != store.StrExported || x1.SHA256 != sha256.Sum256(x1.XML) {
		t.Fatalf("export: %+v %v", x1.Str, err)
	}
	xml := string(x1.XML)
	for _, want := range []string{"<entity_reference>MZN-STR-" + c.ID.String() + "</entity_reference>",
		"<report_code>STR</report_code>", "<rentity_id>4021</rentity_id>", "<indicator>STRUCTURING</indicator>",
		"<account>acct-1</account>", "<account>ext-9f2c</account>", "<account>UNKNOWN</account>",
		"<transactionnumber>pa1:in</transactionnumber>"} {
		if !strings.Contains(xml, want) {
			t.Errorf("export lacks %s:\n%s", want, xml)
		}
	}
	if strings.Contains(xml, "<iban>") {
		t.Error("the AML store holds no IBAN, so the export must carry none")
	}
	if strings.Index(xml, "pa1:in") > strings.Index(xml, "pa2:out") {
		t.Error("transactions are in time order")
	}

	// The engine extends the alert; the case's snapshot keeps the export
	// identical, byte for byte, for another officer too.
	ext := newAlert("a", 2)
	ext.EvidenceIds = []string{"pa2:out", "pa1:in", "pb1:in"}
	upsert(t, st, ext)
	x2, err := st.ExportStr(ctx, officer1, c.ID, entity)
	if err != nil || !bytes.Equal(x1.XML, x2.XML) || x1.SHA256 != x2.SHA256 {
		t.Fatalf("second export differs: %v", err)
	}
	got, exports, err := st.GetStr(ctx, analyst, c.ID)
	if err != nil || got.State != store.StrExported || len(exports) != 2 ||
		!bytes.Equal(exports[0].XmlSha256, exports[1].XmlSha256) || exports[1].ExportedBy != officer1.Actor {
		t.Fatalf("get: %+v %+v %v", got, exports, err)
	}
	for _, f := range []func() error{
		func() error { _, err := st.WithdrawStr(ctx, officer1, c.ID, "duplicate"); return err },
		func() error { _, err := st.RejectStr(ctx, officer1, c.ID, "not_suspicious"); return err },
	} {
		if err := f(); !errors.Is(err, store.ErrStrState) {
			t.Fatalf("an exported STR is final: %v", err)
		}
	}

	// Reject: by an officer, not the drafter; then the alert may be closed.
	b, err := st.DraftStr(ctx, officer1, "structuring:c1:b", "RAPID_IN_OUT", narrative)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RejectStr(ctx, officer1, b.ID, "not_suspicious"); !errors.Is(err, store.ErrSeparation) {
		t.Fatalf("an officer rejecting their own draft: %v", err)
	}
	if b, err = st.RejectStr(ctx, officer2, b.ID, "not_suspicious"); err != nil || b.State != store.StrRejected ||
		b.DecidedBy.String != officer2.Actor || b.EndReason.AmlStrEndReason != "not_suspicious" {
		t.Fatalf("reject: %+v %v", b, err)
	}
	if a, err := st.CloseAlert(ctx, analyst, "structuring:c1:b", "false_positive"); err != nil || a.Status != store.StatusClosedNoAction {
		t.Fatalf("closing after rejection: %+v %v", a, err)
	}

	// Withdraw: a draft only by its drafter; then it can be drafted again;
	// an approved one only by an officer.
	w, err := st.DraftStr(ctx, drafter, "structuring:c1:c", "STRUCTURING", narrative)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WithdrawStr(ctx, officer1, w.ID, "drafted_in_error"); !errors.Is(err, store.ErrSeparation) {
		t.Fatalf("withdrawing someone else's draft: %v", err)
	}
	if w, err = st.WithdrawStr(ctx, drafter, w.ID, "drafted_in_error"); err != nil || w.State != store.StrWithdrawn {
		t.Fatalf("withdraw: %+v %v", w, err)
	}
	w2, err := st.DraftStr(ctx, drafter, "structuring:c1:c", "STRUCTURING", narrative)
	if err != nil {
		t.Fatalf("redraft after withdrawal: %v", err)
	}
	if _, err := st.ApproveStr(ctx, officer2, w2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WithdrawStr(ctx, drafter, w2.ID, "needs_rework"); !errors.Is(err, store.ErrNotOfficer) {
		t.Fatalf("the drafter withdrawing an approved STR: %v", err)
	}
	if w2, err = st.WithdrawStr(ctx, officer1, w2.ID, "needs_rework"); err != nil || w2.State != store.StrWithdrawn {
		t.Fatalf("officer withdraws an approved STR: %+v %v", w2, err)
	}

	list, err := st.ListStrs(ctx, analyst, store.StrFilter{States: []store.StrState{store.StrWithdrawn}}, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("list withdrawn: %d %v", len(list), err)
	}

	// Audit: every change, by the trigger, and the reads, by the store.
	// The chain holds and no audit row carries the narrative.
	rows, err := d.Auditor.Query(ctx, "SELECT action, actor FROM aml.audit_log WHERE subject = $1 ORDER BY seq", c.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	var trail []string
	for rows.Next() {
		var a, who string
		if err := rows.Scan(&a, &who); err != nil {
			t.Fatal(err)
		}
		trail = append(trail, a+"/"+who)
	}
	want := []string{"str.drafted/user:analyst-1", "str.approved/user:co-1", "str.export_recorded/user:co-2",
		"str.exported/user:co-2", "str.export_recorded/user:co-1", "str.viewed/user:analyst-1"}
	if strings.Join(trail, " ") != strings.Join(want, " ") {
		t.Fatalf("audit trail\n got %v\nwant %v", trail, want)
	}
	var leaks int
	if err := d.Auditor.QueryRow(ctx, "SELECT count(*) FROM aml.audit_log WHERE details::text LIKE '%' || $1 || '%' OR subject LIKE '%' || $1 || '%'",
		"Almaren").Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("narrative in the audit log: %d %v", leaks, err)
	}
	if probs, err := audit.Verify(ctx, d.Auditor, "aml"); err != nil || len(probs) != 0 {
		t.Fatalf("verify_audit: %v %v", probs, err)
	}
}

// TestStrNotReportable: a movement that is not AED fails at draft, naming
// the field and not the value.
func TestStrNotReportable(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, _ := store.New(d.App)
	m := store.Movement{ID: "pu:in", PaymentID: "pu", CustomerID: "c1", AccountRef: "acct-1", Direction: store.In,
		Channel: store.ChannelTransfer, AmountMinor: 100, Currency: "USD", OccurredAt: t0}
	if err := db.WithIdentity(ctx, d.App, consumerI, func(tx pgx.Tx) error {
		_, err := st.InsertMovements(ctx, tx, store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "payments.events.v1"},
			[]store.Movement{m})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	a := newAlert("u", 1)
	a.EvidenceIds = []string{"pu:in"}
	upsert(t, st, a)
	if _, err := st.EscalateAlert(ctx, analyst, a.ID); err != nil {
		t.Fatal(err)
	}
	_, err := st.DraftStr(ctx, drafter, a.ID, "STRUCTURING", narrative)
	var fe *goaml.FieldError
	if !errors.Is(err, store.ErrNotReportable) || !errors.As(err, &fe) || strings.Contains(err.Error(), "USD") {
		t.Fatalf("draft over a USD movement: %v", err)
	}
}

// TestStrSchemaRefuses: the state machine holds for direct SQL as the app
// role, whatever identity it claims.
func TestStrSchemaRefuses(t *testing.T) {
	d, st := strFixture(t, "a", "b")
	ctx := context.Background()
	c, err := st.DraftStr(ctx, drafter, "structuring:c1:a", "STRUCTURING", narrative)
	if err != nil {
		t.Fatal(err)
	}
	id := c.ID.String()
	upsert(t, st, newAlert("o", 1))
	run := func(p *pgxpool.Pool, who db.Identity, q string, args ...any) error {
		return db.WithIdentity(ctx, p, who, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err })
	}
	hash := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	customer := db.Identity{Service: "aml", Actor: "customer:c1"}
	steps := []struct {
		name string
		pool *pgxpool.Pool
		who  db.Identity
		q    string
		args []any
		code string
	}{
		{"draft as a customer", d.App, customer, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids) VALUES ('structuring:c1:b', 'X', 'n', 'r', '{pb1:in}')", nil, "MA009"},
		{"draft from an open alert", d.App, drafter, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids) VALUES ('structuring:c1:o', 'X', 'n', 'r', '{pb1:in}')", nil, "MA006"},
		{"draft with unknown evidence", d.App, drafter, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids) VALUES ('structuring:c1:b', 'X', 'n', 'r', '{nope:in}')", nil, "MA006"},
		{"draft already approved", d.App, drafter, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids, state) VALUES ('structuring:c1:b', 'X', 'n', 'r', '{pb1:in}', 'approved')", nil, "42501"},
		{"second live STR", d.App, drafter, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids) VALUES ('structuring:c1:a', 'X', 'n', 'r', '{pa1:in}')", nil, "23505"},
		{"control character in narrative", d.App, drafter, "INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids) VALUES ('structuring:c1:b', 'X', E'a\\x07b', 'r', '{pb1:in}')", nil, "23514"},
		{"drafted to exported", d.App, officer1, "UPDATE aml.strs SET state = 'exported' WHERE id = $1", []any{id}, "MA006"},
		{"self-approval", d.App, drafter, "UPDATE aml.strs SET state = 'approved' WHERE id = $1", []any{id}, "MA008"},
		{"approval by staff", d.App, other, "UPDATE aml.strs SET state = 'approved' WHERE id = $1", []any{id}, "MA009"},
		{"reject without reason", d.App, officer1, "UPDATE aml.strs SET state = 'rejected' WHERE id = $1", []any{id}, "MA006"},
		{"approver set by hand", d.App, officer1, "UPDATE aml.strs SET approved_by = 'user:co-1' WHERE id = $1", []any{id}, "42501"},
		{"narrative edited", d.App, drafter, "UPDATE aml.strs SET narrative = 'x' WHERE id = $1", []any{id}, "42501"},
		{"export of a draft", d.App, officer1, "INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes) VALUES ($1, $2, 10)", []any{id, hash(1)}, "MA006"},
		{"close with a live STR", d.App, analyst, "UPDATE aml.alerts SET status = 'closed_no_action', close_reason = 'low_risk' WHERE id = 'structuring:c1:a'", nil, "MA007"},
		{"app registers an officer", d.App, officer1, "INSERT INTO aml.compliance_officers (actor) VALUES ('user:analyst-1')", nil, "42501"},
		{"app deletes a case", d.App, officer1, "DELETE FROM aml.strs", nil, "42501"},
		{"reader reads the narrative", d.Reader, officer1, "SELECT narrative FROM aml.strs", nil, "42501"},
		// Approve properly, then the rest.
		{"approve", d.App, officer1, "UPDATE aml.strs SET state = 'approved' WHERE id = $1", []any{id}, ""},
		{"approved to drafted", d.App, officer1, "UPDATE aml.strs SET state = 'drafted' WHERE id = $1", []any{id}, "MA006"},
		{"exported without an export row", d.App, officer1, "UPDATE aml.strs SET state = 'exported' WHERE id = $1", []any{id}, "MA006"},
		{"export by staff", d.App, other, "INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes) VALUES ($1, $2, 10)", []any{id, hash(1)}, "MA009"},
		{"export", d.App, officer1, "INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes) VALUES ($1, $2, 10)", []any{id, hash(1)}, ""},
		{"export that differs", d.App, officer2, "INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes) VALUES ($1, $2, 10)", []any{id, hash(2)}, "MA010"},
		{"exporter set by hand", d.App, officer1, "INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes, exported_by) VALUES ($1, $2, 10, 'user:co-2')", []any{id, hash(1)}, "42501"},
		{"export row edited", d.App, officer1, "UPDATE aml.str_exports SET xml_bytes = 11", nil, "42501"},
		{"owner deletes an export", d.Super, officer1, "DELETE FROM aml.str_exports", nil, "MA004"},
		{"owner deletes a case", d.Super, officer1, "DELETE FROM aml.strs", nil, "MA004"},
	}
	for _, s := range steps {
		err := run(s.pool, s.who, s.q, s.args...)
		if pgCode(err) != s.code || (s.code == "" && err != nil) {
			t.Errorf("%s: got %v, want SQLSTATE %q", s.name, err, s.code)
		}
	}
}
