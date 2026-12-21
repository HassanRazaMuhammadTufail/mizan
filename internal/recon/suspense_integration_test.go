package recon_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/recon"
)

// pendingSuspenseCode is the proposed ledger migration
// 00005_recon_suspense.sql (docs/design/reconciliation.md, "Breaks to
// suspense"), applied the way goose would. Until the ledger carries it the
// test adds the code itself; once it does, ON CONFLICT makes this a no-op.
const pendingSuspenseCode = `INSERT INTO ledger.txn_codes VALUES
 ('recon_suspense', 'Reconciliation break moved to suspense by maker-checker, or its reversal when the break is resolved', '{recon}', '{posted}', '{settlement,suspense}')
ON CONFLICT (code) DO NOTHING`

func TestIntegrationBreaksToSuspense(t *testing.T) {
	d1 := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	e := newEnv(t, d1, ledgerv1.LedgerService_Post_FullMethodName, ledgerv1.LedgerService_Reverse_FullMethodName)
	ctx := e.ctx
	if _, err := e.ldb.Owner.Exec(ctx, pendingSuspenseCode); err != nil {
		t.Fatal(err)
	}
	a, err := e.prove.OpenAccount(e.as(), &ledgerv1.OpenAccountRequest{Code: "suspense:recon:AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SUSPENSE, Currency: "AED"})
	if err != nil {
		t.Fatal(err)
	}
	suspAcct := a.GetId()
	sus := &recon.Suspense{Pool: e.d.reconApp, Ledger: e.ledgerAs(recon.Service), SettlementAccountID: e.settle,
		SuspenseAccountID: suspAcct, Currency: "AED", Logger: e.rec.Logger}
	e.rec.Suspense = sus

	// One break of each type, and one matched payment.
	mm := e.railSend(false, 50000) // amount mismatch: rail 500.00, ledger 50.00
	id := uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: mm.uetr, e2e: mm.e2e, amount: 50000, txnID: e.postIn(id, 5000)})
	mp := e.railSend(false, 3300) // missing payment
	u5, _ := iso20022.NewUETR()   // missing on rail
	id = uuid.NewString()
	h, s := e.outboundSettle(id, 6000)
	e.insertPayment(pay{id: id, kind: "outbound", state: "settled", uetr: u5, e2e: "E2E" + u5[:8], amount: 6000, holdID: h, txnID: s})
	e.postIn(uuid.NewString(), 1200) // ledger without payment
	mpo := e.railSend(false, 8000)   // missing posting
	mpoID := e.insertPayment(pay{kind: "inbound", state: "created", uetr: mpo.uetr, e2e: mpo.e2e, amount: 8000})
	ok := e.railSend(false, 900)
	id = uuid.NewString()
	e.insertPayment(pay{id: id, kind: "inbound", state: "settled", uetr: ok.uetr, e2e: ok.e2e, amount: 900, txnID: e.postIn(id, 900)})
	e.closeDay()

	balance := func(acct string) int64 {
		t.Helper()
		a, err := e.prove.GetAccount(e.as(), &ledgerv1.GetAccountRequest{AccountId: acct})
		if err != nil {
			t.Fatal(err)
		}
		return a.GetPostedBalanceMinor()
	}
	byType := func() map[string]recon.SuspenseItem {
		t.Helper()
		items, err := sus.Items(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]recon.SuspenseItem{}
		for _, it := range items {
			m[it.BreakType] = it
		}
		return m
	}
	suspensePostings := func(ref string) (posts, reversals int) {
		t.Helper()
		err := e.ldb.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE reverses_id IS NULL), count(*) FILTER (WHERE reverses_id IS NOT NULL)
			FROM ledger.transactions WHERE code = 'recon_suspense' AND external_ref = $1`, ref).Scan(&posts, &reversals)
		if err != nil {
			t.Fatal(err)
		}
		return posts, reversals
	}

	var railNet int64
	t.Run("the reconciler proposes each break's difference, once", func(t *testing.T) {
		out, err := e.rec.Reconcile(ctx, d1)
		if err != nil || !strings.Contains(out, "5 breaks") || !strings.Contains(out, "suspense: 5 proposed, 0 posted") {
			t.Fatalf("eod outcome %q %v", out, err)
		}
		res, err := e.rec.Run(ctx, d1)
		if err != nil {
			t.Fatal(err)
		}
		railNet = res.Report.Rail["AED"].NetMinor
		want := map[string]int64{recon.BreakAmountMismatch: 45000, recon.BreakMissingPayment: 3300,
			recon.BreakMissingOnRail: 6000, recon.BreakLedgerWithoutPayment: -1200, recon.BreakMissingPosting: 8000}
		got := byType()
		if len(got) != 5 {
			t.Fatalf("items %+v", got)
		}
		for typ, amt := range want {
			it := got[typ]
			if it.AmountMinor != amt || it.Status != recon.SuspenseProposed || it.ProposedBy != recon.Actor || it.Seq != 1 ||
				it.PostKey() != "recon-suspense:2026-04-10:"+it.BreakID+":1" {
				t.Errorf("%s: %+v", typ, it)
			}
		}
		if out, err := e.rec.Reconcile(ctx, d1); err != nil || !strings.Contains(out, "suspense: 0 proposed, 0 posted, 0 withdrawn, 0 cleared") {
			t.Fatalf("re-run %q %v", out, err)
		}
		if p, _ := suspensePostings(got[recon.BreakAmountMismatch].BreakID); p != 0 {
			t.Fatal("posted before approval")
		}
	})

	t.Run("self-approval is refused; a rejected proposal posts nothing", func(t *testing.T) {
		it := byType()[recon.BreakMissingPosting]
		if _, err := sus.Approve(ctx, it.ID, recon.Actor, "x"); !errors.Is(err, recon.ErrBadRequest) {
			t.Fatalf("system checker: %v", err)
		}
		if _, err := sus.Approve(ctx, it.ID, "user:ops-1", ""); !errors.Is(err, recon.ErrBadRequest) {
			t.Fatalf("no reason: %v", err)
		}
		if _, err := sus.Reject(ctx, it.ID, "user:ops-1", "credit expected today, INC-7"); err != nil {
			t.Fatal(err)
		}
		staff, err := sus.Propose(ctx, it.BreakID, "user:ops-1")
		if err != nil || staff.Seq != 2 || staff.ProposedBy != "user:ops-1" {
			t.Fatalf("staff proposal %+v %v", staff, err)
		}
		if _, err := sus.Propose(ctx, it.BreakID, "user:ops-2"); !errors.Is(err, recon.ErrTransition) {
			t.Fatalf("second live item: %v", err)
		}
		if _, err := sus.Approve(ctx, staff.ID, "user:ops-1", "self"); !errors.Is(err, recon.ErrSelfApproval) {
			t.Fatalf("self-approval: %v", err)
		}
		if _, err := sus.Reject(ctx, staff.ID, "user:ops-1", "self"); !errors.Is(err, recon.ErrSelfApproval) {
			t.Fatalf("self-rejection: %v", err)
		}
		// The database holds the same rule for the app role.
		if _, err := e.d.reconApp.Exec(ctx, `UPDATE recon.suspense_items SET status = 'approved', decided_by = proposed_by,
			decided_at = now(), decision_reason = 'x' WHERE id = $1`, staff.ID); err == nil {
			t.Fatal("database allowed self-approval")
		}
		posted, err := sus.Approve(ctx, staff.ID, "user:ops-2", "INC-7 not credited by cut-off")
		if err != nil || posted.Status != recon.SuspensePosted || posted.LedgerTxnID == "" ||
			posted.PostKey() != "recon-suspense:2026-04-10:"+it.BreakID+":2" {
			t.Fatalf("approve %+v %v", posted, err)
		}
		if p, _ := suspensePostings(it.BreakID); p != 1 {
			t.Fatalf("%d postings", p)
		}
	})

	t.Run("approve posts once; retries and concurrent posts are safe", func(t *testing.T) {
		items := byType()
		it := items[recon.BreakAmountMismatch]
		first, err := sus.Approve(ctx, it.ID, "user:ops-2", "INC-12 under investigation")
		if err != nil || first.Status != recon.SuspensePosted {
			t.Fatalf("%+v %v", first, err)
		}
		again, err := sus.Approve(ctx, it.ID, "user:ops-2", "INC-12 under investigation")
		if err != nil || again.LedgerTxnID != first.LedgerTxnID {
			t.Fatalf("retry %+v %v", again, err)
		}
		if _, err := sus.Approve(ctx, it.ID, "user:ops-3", "late"); !errors.Is(err, recon.ErrTransition) {
			t.Fatalf("second checker: %v", err)
		}
		// Approved but not posted, as after a crash between the two
		// transactions: three callers at once post it once.
		mpIt := items[recon.BreakMissingPayment]
		if _, err := e.d.reconApp.Exec(ctx, `UPDATE recon.suspense_items SET status = 'approved', decided_by = 'user:ops-3',
			decided_at = now(), decision_reason = 'crash test' WHERE id = $1`, mpIt.ID); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		ids := make([]string, 3)
		errs := make([]error, 3)
		for i := range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := sus.Post(ctx, mpIt.ID)
				ids[i], errs[i] = r.LedgerTxnID, err
			}()
		}
		wg.Wait()
		for i := range 3 {
			if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
				t.Fatalf("concurrent posts %v %v", ids, errs)
			}
		}
		for _, ref := range []string{it.BreakID, mpIt.BreakID} {
			if p, r := suspensePostings(ref); p != 1 || r != 0 {
				t.Fatalf("break %s: %d postings %d reversals", ref, p, r)
			}
		}
		for _, typ := range []string{recon.BreakMissingOnRail, recon.BreakLedgerWithoutPayment} {
			if _, err := sus.Approve(ctx, items[typ].ID, "user:ops-2", "INC-13"); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("the settlement account equals the rail after posting", func(t *testing.T) {
		if got := balance(e.settle); got != railNet {
			t.Fatalf("settlement %d, rail %d", got, railNet)
		}
		if got := balance(suspAcct); got != 45000+3300+6000-1200+8000 {
			t.Fatalf("suspense %d", got)
		}
	})

	t.Run("resolving a break reverses its posting once", func(t *testing.T) {
		// The late inbound is credited the next day; staff resolve the break.
		e.post("payment_in", mpoID, leg(e.settle, debit, 8000), leg(e.customer, credit, 8000))
		bs, _ := e.store.Breaks(ctx, d1)
		var mpoBreak string
		for _, b := range bs {
			if b.Type == recon.BreakMissingPosting {
				mpoBreak = b.ID
			}
		}
		if _, err := sus.CloseBreak(ctx, mpoBreak, "user:ops-1"); !errors.Is(err, recon.ErrTransition) {
			t.Fatalf("closed an open break's item: %v", err)
		}
		if err := e.store.SetStatus(ctx, mpoBreak, recon.StatusResolved, "user:ops-1", "credited on 2026-04-11, INC-7"); err != nil {
			t.Fatal(err)
		}
		c, err := sus.CloseBreak(ctx, mpoBreak, "user:ops-1")
		if err != nil || c.Status != recon.SuspenseCleared || c.ReversalTxnID == "" || c.ClosedBy != "user:ops-1" {
			t.Fatalf("clear %+v %v", c, err)
		}
		again, err := sus.Close(ctx, c.ID, recon.Actor)
		if err != nil || again.ReversalTxnID != c.ReversalTxnID {
			t.Fatalf("again %+v %v", again, err)
		}
		if out, err := e.rec.Reconcile(ctx, d1); err != nil || !strings.Contains(out, "0 cleared") {
			t.Fatalf("sync %q %v", out, err)
		}
		if p, r := suspensePostings(mpoBreak); p != 1 || r != 1 {
			t.Fatalf("%d postings %d reversals", p, r)
		}
		if got := balance(e.settle); got != railNet {
			t.Fatalf("settlement %d, rail %d", got, railNet)
		}
	})

	t.Run("a break cleared by a re-run is reversed; its successor is proposed", func(t *testing.T) {
		old := byType()[recon.BreakMissingPayment]
		// Payments' recovery stores the missed inbound late, not yet credited.
		e.insertPayment(pay{kind: "inbound", state: "created", uetr: mp.uetr, e2e: mp.e2e, amount: 3300})
		out, err := e.rec.Reconcile(ctx, d1)
		if err != nil || !strings.Contains(out, "suspense: 1 proposed, 0 posted, 0 withdrawn, 1 cleared") {
			t.Fatalf("eod outcome %q %v", out, err)
		}
		o, _ := sus.Item(ctx, old.ID)
		if o.Status != recon.SuspenseCleared || o.ClosedBy != recon.Actor || o.BreakStatus != recon.StatusCleared {
			t.Fatalf("old %+v", o)
		}
		if got := balance(e.settle); got != railNet-3300 {
			t.Fatalf("settlement %d", got)
		}
		next := byType()[recon.BreakMissingPosting]
		if next.AmountMinor != 3300 || next.Status != recon.SuspenseProposed || next.BreakID == old.BreakID {
			t.Fatalf("successor %+v", next)
		}
		// Resolved before anyone approved it: withdrawn, nothing posted.
		if err := e.store.SetStatus(ctx, next.BreakID, recon.StatusResolved, "user:ops-1", "credited, INC-9"); err != nil {
			t.Fatal(err)
		}
		if _, err := sus.Approve(ctx, next.ID, "user:ops-2", "late"); !errors.Is(err, recon.ErrTransition) {
			t.Fatalf("approved for a resolved break: %v", err)
		}
		out, err = e.rec.Reconcile(ctx, d1)
		if err != nil || !strings.Contains(out, "1 withdrawn") {
			t.Fatalf("eod outcome %q %v", out, err)
		}
		if p, _ := suspensePostings(next.BreakID); p != 0 {
			t.Fatal("a withdrawn proposal was posted")
		}
	})

	t.Run("ageing", func(t *testing.T) {
		rep, err := sus.Ageing(ctx, d1.AddDate(0, 0, 10), 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Items) != 3 || rep.Overdue != 3 {
			t.Fatalf("%+v", rep)
		}
		b := rep.Buckets["AED"]["8-30"]
		if b.Items != 3 || b.NetMinor != 45000+6000-1200 || b.GrossMinor != 45000+6000+1200 {
			t.Fatalf("buckets %+v", rep.Buckets)
		}
		rep, _ = sus.Ageing(ctx, d1.AddDate(0, 0, 1), 7)
		if rep.Overdue != 0 || rep.Buckets["AED"]["0-1"].Items != 3 {
			t.Fatalf("day after %+v", rep)
		}
	})

	t.Run("the database guards suspense items", func(t *testing.T) {
		it := byType()[recon.BreakAmountMismatch]
		for name, q := range map[string]string{
			"rewrite amount":    `UPDATE recon.suspense_items SET amount_minor = 1 WHERE id = $1`,
			"unpost":            `UPDATE recon.suspense_items SET status = 'approved' WHERE id = $1`,
			"change ledger txn": `UPDATE recon.suspense_items SET ledger_txn_id = gen_random_uuid() WHERE id = $1`,
			"delete":            `DELETE FROM recon.suspense_items WHERE id = $1`,
		} {
			if _, err := e.d.reconApp.Exec(ctx, q, it.ID); err == nil {
				t.Errorf("%s: allowed", name)
			}
		}
		bs, _ := e.store.Breaks(ctx, d1)
		var open recon.Break
		for _, b := range bs {
			if b.Status == recon.StatusOpen {
				open = b
			}
		}
		if _, err := e.d.reconApp.Exec(ctx, `INSERT INTO recon.suspense_items (break_id, seq, business_date, currency, amount_minor,
			settlement_account_id, suspense_account_id, proposed_by) VALUES ($1, 9, $2, 'AED', 1, $3, $4, 'user:x')`,
			open.ID, d1, e.settle, suspAcct); err == nil {
			t.Error("inserted an amount that is not the break's")
		}
	})

	t.Run("audited, chain verifies, no personal data", func(t *testing.T) {
		au, err := e.store.Audit(ctx, d1)
		if err != nil {
			t.Fatal(err)
		}
		n := map[string]int{}
		for _, a := range au {
			n[a.Action]++
			if a.Action == recon.ActionSuspenseApproved && !strings.HasPrefix(a.Actor, "user:") {
				t.Errorf("approval by %s", a.Actor)
			}
		}
		if n[recon.ActionSuspenseProposed] != 7 || n[recon.ActionSuspenseApproved] != 4 || n[recon.ActionSuspenseRejected] != 1 ||
			n[recon.ActionSuspensePosted] != 5 || n[recon.ActionSuspenseCleared] != 2 || n[recon.ActionSuspenseWithdrawn] != 1 {
			t.Fatalf("audit counts %v", n)
		}
		rows, err := e.d.reconAudit.Query(ctx, `SELECT problem FROM recon.verify_audit()`)
		if err != nil {
			t.Fatal(err)
		}
		if probs, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(probs) != 0 {
			t.Fatalf("verify_audit: %v %v", probs, err)
		}
		rows, err = e.d.reconOwner.Query(ctx, `SELECT row_to_json(i)::text FROM recon.suspense_items i
			UNION ALL SELECT row_to_json(a)::text FROM recon.audit_log a`)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Join(stored, "\n") + e.logs.String()
		if !strings.Contains(e.logs.String(), "suspense posted") {
			t.Fatal("no posting was logged")
		}
		for _, s := range []string{e.orig, e.custIBAN, e.otherAcc, e.orig[len(e.orig)-8:], e.custIBAN[len(e.custIBAN)-8:],
			nameMizanCustomer, nameOther, "Layla", "Omar"} {
			if strings.Contains(all, s) {
				t.Errorf("found %q", s)
			}
		}
	})
}
