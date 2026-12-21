package triage_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/amltest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/triage"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

var (
	t0        = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	engineID  = db.Identity{Service: "aml", Actor: "system:aml-engine"}
	consumerI = db.Identity{Service: "aml", Actor: "system:aml-consumer"}
	triageID  = db.Identity{Service: "aml-triage", Actor: triage.Actor}
)

// seedAlert stores n inbound movements for cust and a structuring alert
// over them, as the consumer and the engine would.
func seedAlert(t *testing.T, st *store.Store, d amltest.DB, cust string, n int) string {
	t.Helper()
	ctx := context.Background()
	var ms []store.Movement
	var ids []string
	for i := range n {
		pid := fmt.Sprintf("%s-pay%d", cust, i)
		ms = append(ms, store.Movement{ID: pid + ":in", PaymentID: pid, CustomerID: cust, AccountRef: "acct-" + cust,
			Direction: store.In, Channel: store.ChannelTransfer, AmountMinor: 950000, Currency: "AED",
			OccurredAt: t0.Add(time.Duration(i) * 15 * time.Minute), CounterpartyRef: "ext.Zayna.Qutayba." + cust})
		ids = append(ids, pid+":in")
	}
	src := store.Source{Group: "aml.alerts", EventID: uuid.New(), Topic: "payments.events.v1", Partition: 0}
	if err := db.WithIdentity(ctx, d.App, consumerI, func(tx pgx.Tx) error {
		_, err := st.InsertMovements(ctx, tx, src, ms)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	id := "structuring:" + cust + ":" + ids[0]
	if err := st.Engine(ctx, engineID, func(et *store.EngineTx) error {
		_, err := et.UpsertAlert(ctx, store.NewAlert{ID: id, Rule: "structuring", CustomerID: cust, CustomerIds: []string{cust},
			WindowStart: t0, WindowEnd: t0.Add(time.Duration(n) * 15 * time.Minute), EvidenceIds: ids,
			Reason: fmt.Sprintf("%d inbound transfers", n), Version: 1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

type snapshot struct {
	alerts, history string
}

func snap(t *testing.T, d amltest.DB) snapshot {
	t.Helper()
	var s snapshot
	ctx := context.Background()
	if err := d.Reader.QueryRow(ctx, `SELECT coalesce(string_agg(row(a.*)::text, '|' ORDER BY id), '') FROM aml.alerts a`).Scan(&s.alerts); err != nil {
		t.Fatal(err)
	}
	if err := d.Reader.QueryRow(ctx, `SELECT coalesce(string_agg(row(h.*)::text, '|' ORDER BY id), '') FROM aml.alert_history h`).Scan(&s.history); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestWorkerOverDatabase: the worker drafts every pending alert once over
// the real schema and grants, leaves alerts and their history exactly as
// they were, counts the budget, and never sends an id.
func TestWorkerOverDatabase(t *testing.T) {
	d := amltest.New(t)
	ctx := context.Background()
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	// The worker runs as the least-privilege triage login; seeding and the
	// staff reads below use the app login.
	tst, err := store.New(d.Triage)
	if err != nil {
		t.Fatal(err)
	}
	good := seedAlert(t, st, d, "cust-000101", 5)
	bad := seedAlert(t, st, d, "cust-000102", 12)
	before := snap(t, d)

	f := &triage.Fake{Respond: func(r triage.Request) (triage.Response, error) {
		if strings.Contains(r.User, `"evidence_total":12`) {
			// Cites an event the prompt does not list.
			return triage.FakeAnswer(`{"risk_level":"high","recommended_action":"escalate","confidence":0.9,` +
				`"rationale":[{"point":"Twelve transfers.","evidence":["E1","E77"]}]}`)(r)
		}
		return triage.DefaultFakeAnswer(r)
	}}
	w, err := triage.New(triage.Options{Store: tst, Model: f, Identity: triageID, DailyCalls: 10, DailyTokens: 1 << 30,
		Now: func() time.Time { return t0 }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := w.RunOnce(ctx)
	if err != nil || stats.Drafted != 1 || stats.Refused != 1 {
		t.Fatalf("pass: %+v %v", stats, err)
	}
	if stats, err = w.RunOnce(ctx); err != nil || stats.Drafted+stats.Refused != 0 || len(f.Calls()) != 2 {
		t.Fatalf("second pass: %+v %v (%d calls)", stats, err, len(f.Calls()))
	}
	if after := snap(t, d); after != before {
		t.Fatalf("triage changed alerts or their history:\nbefore %+v\nafter  %+v", before, after)
	}
	for _, c := range f.Calls() {
		for _, raw := range []string{"cust-0001", "Zayna", "acct-", "-pay"} {
			if strings.Contains(c.User, raw) || strings.Contains(c.System, raw) {
				t.Fatalf("prompt carries %q", raw)
			}
		}
	}

	analyst := db.Identity{Service: "console", Actor: "user:analyst-1"}
	_, dg, err := st.LatestTriageDraft(ctx, analyst, good)
	if err != nil || dg.Outcome != store.TriageDrafted || dg.Rationale[0].EvidenceIDs[0] != "cust-000101-pay0:in" ||
		dg.Actor != triage.Actor || len(dg.PromptSHA256) != 32 {
		t.Fatalf("good draft: %+v %v", dg, err)
	}
	_, db2, err := st.LatestTriageDraft(ctx, analyst, bad)
	if err != nil || db2.Outcome != store.TriageRefused || db2.RefusalCode != triage.RefuseUnknownEvidence || db2.Rationale != nil {
		t.Fatalf("refused draft: %+v %v", db2, err)
	}
	calls, tokens, err := tst.TriageUsage(ctx, triageID, t0)
	if err != nil || calls != 2 || tokens == 0 {
		t.Fatalf("budget: %d calls %d tokens %v", calls, tokens, err)
	}
}
