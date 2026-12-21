package prove

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

const maxCounterexamples = 20

// ledgerTxn is a transaction as the ledger's entries show it.
type ledgerTxn struct {
	ID          string
	Kind        ledgerv1.TransactionKind
	Code        string
	ExternalRef string
	Entries     []*ledgerv1.Entry
}

// view is what the ledger says, read from outside through the API.
type view struct {
	accounts map[string]*ledgerv1.Account
	// entries per account, oldest first.
	entries map[string][]*ledgerv1.ListEntriesResponse_Item
	txns    map[string]*ledgerTxn
	byRef   map[string][]string // external_ref -> transaction ids (from entries)
}

// auditView is what plain SELECTs as the auditor role show.
type auditView struct {
	ok bool
	// refTxns: external_ref -> transaction ids, all kinds (voids included).
	refTxns map[string][]string
	holds   []auditHold
	// stored is each account's raw counters after the delta queue drained.
	stored      map[string]storedCounters
	queued      int64
	ledgerTotal map[string]int64 // currency -> debits minus credits, whole ledger
}

type auditHold struct {
	ID, Ref        string
	ExpiresAt      *time.Time
	Resolutions    int
	ResolutionKind string
	ResolutionCode string
	ResolutionRef  string
	ResolvedAt     *time.Time
}

type storedCounters struct {
	DebitsPosted, CreditsPosted, DebitsPending, CreditsPending int64
}

type checker struct {
	res map[string]*InvariantResult
}

func (c *checker) inv(id string) *InvariantResult {
	if r, ok := c.res[id]; ok {
		return r
	}
	r := &InvariantResult{ID: id, Name: invariantNames[id], Counts: map[string]int64{}}
	c.res[id] = r
	return r
}

// ok records one passing fact under check name.
func (c *checker) ok(id, name string) {
	r := c.inv(id)
	r.Checked++
	r.Counts[name]++
}

// bad records one failing fact.
func (c *checker) bad(id, name, format string, a ...any) {
	r := c.inv(id)
	r.Checked++
	r.Failed++
	r.Counts[name]++
	r.Counts[name+".failed"]++
	if len(r.Counterexamples) < maxCounterexamples {
		r.Counterexamples = append(r.Counterexamples, name+": "+fmt.Sprintf(format, a...))
	}
}

func (c *checker) check(id, name string, good bool, format string, a ...any) {
	if good {
		c.ok(id, name)
	} else {
		c.bad(id, name, format, a...)
	}
}

func (c *checker) skip(id, what string) {
	r := c.inv(id)
	r.Skipped = append(r.Skipped, what)
}

// finish waits for the ledger to settle, reads it and checks every
// invariant.
func (r *runner) finish(ctx context.Context) (*RunReport, error) {
	maxDown := time.Duration(r.faults.Snapshot()["worker_kill.max_downtime_ms"]) * time.Millisecond
	bound := r.tgt.HoldExpiryEvery + maxDown + 2*time.Second

	// Wait until every short hold is past its expiry plus the bound.
	// Holds the harness resolved, and those that never expire soon, need
	// no wait.
	var last time.Time
	horizon := time.Now().Add(5 * time.Minute)
	for _, h := range r.oracle.Holds(time.Now(), nil) {
		if (h.Outcome == HoldOpen || h.Outcome == HoldExpired) && h.ExpiresAt.Before(horizon) && h.ExpiresAt.After(last) {
			last = h.ExpiresAt
		}
	}
	if wait := time.Until(last.Add(bound)); wait > 0 {
		r.progress("waiting %s for holds to expire (bound %s)", wait.Round(time.Millisecond), bound)
		if !sleepCtx(ctx, wait) {
			return nil, ctx.Err()
		}
	}

	// Expired holds must refuse a settle (I5).
	probes := 0
	for _, h := range r.oracle.Holds(time.Now(), nil) {
		if h.Outcome != HoldExpired || probes >= 10 {
			continue
		}
		op, _ := r.oracle.Op(h.Ref)
		r.resolve(ctx, h.Ref, op.Acks[0].Txn.GetId(), OpSettle, 0, true, modeNormal)
		r.faults.Add("expired_settle_probe.sent", 1)
		probes++
	}

	r.faultTallies()
	audit, err := r.readAudit(ctx)
	if err != nil {
		return nil, err
	}
	r.progress("reading the ledger back through the API")
	v, err := r.readView(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	landed := func(ref string) bool {
		if audit.ok {
			return len(audit.refTxns[ref]) > 0
		}
		return len(v.byRef[ref]) > 0
	}

	c := &checker{res: map[string]*InvariantResult{}}
	r.checkI1(c, v, audit)
	r.checkI2(c, v, audit, now, landed)
	r.checkI3(c, v, audit)
	r.checkI4(c)
	r.checkI5(c, audit, now, landed, bound)
	r.checkI6(c, v, now, landed)

	rep := &RunReport{
		Name: r.cfg.Name, Fault: r.cfg.Fault, Seed: r.cfg.Seed, Prefix: r.prefix, Workers: r.cfg.Workers, Ops: r.cfg.Ops,
		Accounts: len(r.oracle.Accounts()), Scenarios: r.scenarios.Snapshot(), FaultsLanded: r.faults.Snapshot(),
		Refusals: r.reasons.Snapshot(), Operations: map[string]map[string]int64{}, ExpiryBoundMS: bound.Milliseconds(),
	}
	for _, op := range r.oracle.Ops() {
		k := string(op.Kind)
		if op.Probe {
			k += "_probe"
		}
		if rep.Operations[k] == nil {
			rep.Operations[k] = map[string]int64{}
		}
		rep.Operations[k][string(op.State)]++
	}
	rep.Verdict = Pass
	for _, id := range []string{"I1", "I2", "I3", "I4", "I5", "I6"} {
		inv := c.inv(id)
		inv.Status = Pass
		if inv.Failed > 0 {
			inv.Status = Fail
			rep.Verdict = Fail
			rep.FailedChecks = append(rep.FailedChecks, id)
		} else if inv.Checked == 0 {
			inv.Status = Skip
		}
		rep.Invariants = append(rep.Invariants, *inv)
	}
	rep.LedgerSelf = r.selfCheck(ctx)
	if rep.LedgerSelf.Ran && rep.LedgerSelf.Problems > 0 {
		rep.Verdict = Fail
	}
	return rep, nil
}

func (r *runner) readView(ctx context.Context) (*view, error) {
	v := &view{
		accounts: map[string]*ledgerv1.Account{}, entries: map[string][]*ledgerv1.ListEntriesResponse_Item{},
		txns: map[string]*ledgerTxn{}, byRef: map[string][]string{},
	}
	for _, a := range r.oracle.Accounts() {
		c, cancel := context.WithTimeout(r.ctxAdmin(ctx), callTimeout)
		acc, err := r.admin.GetAccount(c, &ledgerv1.GetAccountRequest{AccountId: a.ID})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("prove: read account %s: %w", a.Code, err)
		}
		v.accounts[a.ID] = acc
		var items []*ledgerv1.ListEntriesResponse_Item
		token := ""
		for {
			c, cancel := context.WithTimeout(r.ctxAdmin(ctx), callTimeout)
			page, err := r.admin.ListEntries(c, &ledgerv1.ListEntriesRequest{AccountId: a.ID, PageSize: 500, PageToken: token})
			cancel()
			if err != nil {
				return nil, fmt.Errorf("prove: list entries of %s: %w", a.Code, err)
			}
			items = append(items, page.GetItems()...)
			if token = page.GetNextPageToken(); token == "" {
				break
			}
		}
		slices.Reverse(items) // newest first -> oldest first
		v.entries[a.ID] = items
		for _, it := range items {
			t, ok := v.txns[it.GetTransactionId()]
			if !ok {
				t = &ledgerTxn{ID: it.GetTransactionId(), Kind: it.GetKind(), Code: it.GetCode(), ExternalRef: it.GetExternalRef()}
				v.txns[t.ID] = t
				v.byRef[t.ExternalRef] = append(v.byRef[t.ExternalRef], t.ID)
			}
			t.Entries = append(t.Entries, it.GetEntry())
		}
	}
	return v, nil
}

func (r *runner) readAudit(ctx context.Context) (*auditView, error) {
	a := &auditView{refTxns: map[string][]string{}, stored: map[string]storedCounters{}, ledgerTotal: map[string]int64{}}
	db := r.tgt.Auditor
	if db == nil {
		return a, nil
	}
	ids := []string{}
	for _, acc := range r.oracle.Accounts() {
		ids = append(ids, acc.ID)
	}
	// Hot accounts: wait for the worker to drain their queued deltas, so
	// the stored counters can be compared (ADR-008 I2).
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := db.QueryRow(ctx, `SELECT count(*) FROM ledger.balance_deltas WHERE account_id = ANY($1::uuid[])`, ids).Scan(&a.queued); err != nil {
			return nil, fmt.Errorf("prove: auditor: %w", err)
		}
		if a.queued == 0 || time.Now().After(deadline) {
			break
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return nil, ctx.Err()
		}
	}

	rows, err := db.Query(ctx, `SELECT external_ref, id::text FROM ledger.transactions
		WHERE left(external_ref, $2) = $1`, r.prefix+"-", len(r.prefix)+1)
	if err != nil {
		return nil, fmt.Errorf("prove: auditor: %w", err)
	}
	for rows.Next() {
		var ref, id string
		if err := rows.Scan(&ref, &id); err != nil {
			rows.Close()
			return nil, err
		}
		a.refTxns[ref] = append(a.refTxns[ref], id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query(ctx, `
		SELECT t.id::text, t.external_ref, t.expires_at, count(r.id)::int,
		       coalesce(min(r.kind::text), ''), coalesce(min(r.code), ''), coalesce(min(r.external_ref), ''), min(r.posted_at)
		FROM ledger.transactions t
		LEFT JOIN ledger.transactions r ON r.pending_id = t.id
		WHERE t.kind = 'pending' AND left(t.external_ref, $2) = $1
		GROUP BY t.id, t.external_ref, t.expires_at`, r.prefix+"-", len(r.prefix)+1)
	if err != nil {
		return nil, fmt.Errorf("prove: auditor: %w", err)
	}
	for rows.Next() {
		var h auditHold
		if err := rows.Scan(&h.ID, &h.Ref, &h.ExpiresAt, &h.Resolutions, &h.ResolutionKind, &h.ResolutionCode, &h.ResolutionRef, &h.ResolvedAt); err != nil {
			rows.Close()
			return nil, err
		}
		a.holds = append(a.holds, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query(ctx, `SELECT id::text, debits_posted, credits_posted, debits_pending, credits_pending
		FROM ledger.accounts WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("prove: auditor: %w", err)
	}
	for rows.Next() {
		var id string
		var s storedCounters
		if err := rows.Scan(&id, &s.DebitsPosted, &s.CreditsPosted, &s.DebitsPending, &s.CreditsPending); err != nil {
			rows.Close()
			return nil, err
		}
		a.stored[id] = s
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query(ctx, `SELECT currency::text, coalesce(sum(CASE side WHEN 'debit' THEN amount ELSE -amount END), 0)::bigint
		FROM ledger.entries GROUP BY currency`)
	if err != nil {
		return nil, fmt.Errorf("prove: auditor: %w", err)
	}
	for rows.Next() {
		var cur string
		var n int64
		if err := rows.Scan(&cur, &n); err != nil {
			rows.Close()
			return nil, err
		}
		a.ledgerTotal[cur] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	a.ok = true
	return a, nil
}

func (r *runner) selfCheck(ctx context.Context) SelfCheck {
	if r.tgt.Auditor == nil {
		return SelfCheck{Note: "no auditor connection"}
	}
	rows, err := r.tgt.Auditor.Query(ctx, `SELECT problem, subject FROM ledger.verify_ledger()`)
	if err != nil {
		return SelfCheck{Note: "verify_ledger failed: " + err.Error()}
	}
	defer rows.Close()
	sc := SelfCheck{Ran: true}
	for rows.Next() {
		var p, s string
		if err := rows.Scan(&p, &s); err != nil {
			return SelfCheck{Note: err.Error()}
		}
		sc.Problems++
		if len(sc.Rows) < maxCounterexamples {
			sc.Rows = append(sc.Rows, p+": "+s)
		}
	}
	if err := rows.Err(); err != nil {
		return SelfCheck{Note: err.Error()}
	}
	return sc
}

func signed(e *ledgerv1.Entry) int64 {
	if e.GetSide() == ledgerv1.EntrySide_ENTRY_SIDE_DEBIT {
		return e.GetAmountMinor()
	}
	return -e.GetAmountMinor()
}

// I1: every transaction nets to zero per currency, and so does the whole
// ledger.
func (r *runner) checkI1(c *checker, v *view, a *auditView) {
	total := map[string]int64{}
	for _, id := range sortedKeys(v.txns) {
		t := v.txns[id]
		per := map[string]int64{}
		for _, e := range t.Entries {
			per[e.GetCurrency()] += signed(e)
			total[e.GetCurrency()] += signed(e)
		}
		good := len(t.Entries) >= 2
		for _, n := range per {
			good = good && n == 0
		}
		c.check("I1", "transaction_nets_to_zero", good, "txn %s (%s) per-currency net %v over %d entries", t.ID, t.ExternalRef, per, len(t.Entries))
	}
	for cur, n := range total {
		c.check("I1", "run_accounts_net_to_zero", n == 0, "%s: debits minus credits over the run's accounts = %d", cur, n)
	}
	// The answers the harness got must balance too.
	for _, op := range r.oracle.Ops() {
		for _, ack := range op.Acks {
			if len(ack.Txn.GetEntries()) == 0 {
				continue // a void
			}
			per := map[string]int64{}
			for _, e := range ack.Txn.GetEntries() {
				per[e.GetCurrency()] += signed(e)
			}
			good := true
			for _, n := range per {
				good = good && n == 0
			}
			c.check("I1", "acknowledged_answer_nets_to_zero", good, "op %s answer %s net %v", op.Ref, ack.Txn.GetId(), per)
		}
	}
	if !a.ok {
		c.skip("I1", "whole-ledger net (needs the auditor connection)")
		return
	}
	for cur, n := range a.ledgerTotal {
		c.check("I1", "whole_ledger_nets_to_zero", n == 0, "%s: debits minus credits over every entry = %d", cur, n)
	}
}

// I2: every balance equals the sum of its entries and the oracle's
// expectation, computed from acknowledged requests only.
func (r *runner) checkI2(c *checker, v *view, a *auditView, now time.Time, landed func(string) bool) {
	exp := r.oracle.Expected(now, landed)
	for _, m := range r.oracle.Accounts() {
		acc := v.accounts[m.ID]
		e := exp[m.ID]
		c.check("I2", "ledger_balance_equals_oracle", acc.GetPostedBalanceMinor() == e.Posted && acc.GetPendingBalanceMinor() == e.Pending,
			"%s: oracle expects posted=%d pending=%d, ledger reports posted=%d pending=%d",
			m.Code, e.Posted, e.Pending, acc.GetPostedBalanceMinor(), acc.GetPendingBalanceMinor())
		var fromEntries int64
		for _, it := range v.entries[m.ID] {
			if k := it.GetKind(); k == ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED || k == ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING {
				fromEntries += m.Effect(it.GetEntry().GetSide(), it.GetEntry().GetAmountMinor())
			}
		}
		c.check("I2", "ledger_balance_equals_its_entries", fromEntries == acc.GetPostedBalanceMinor(),
			"%s: posted entries sum to %d, ledger reports posted=%d", m.Code, fromEntries, acc.GetPostedBalanceMinor())
		if !a.ok {
			continue
		}
		s := a.stored[m.ID]
		stored := s.CreditsPosted - s.DebitsPosted
		storedPending := s.DebitsPending
		if !m.creditNormal() {
			stored, storedPending = -stored, s.CreditsPending
		}
		c.check("I2", "stored_counters_equal_oracle", stored == e.Posted && storedPending == e.Pending,
			"%s (hot=%v): stored counters say posted=%d pending=%d, oracle expects posted=%d pending=%d",
			m.Code, m.Hot, stored, storedPending, e.Posted, e.Pending)
	}
	if !a.ok {
		c.skip("I2", "stored counters after the hot-account queue drains (needs the auditor connection)")
	} else {
		c.check("I2", "hot_queue_drained", a.queued == 0, "%d balance deltas still queued after 30s", a.queued)
	}
}

// I3: every acknowledged request is in the ledger exactly once; a rejected
// or unanswered request at most once.
func (r *runner) checkI3(c *checker, v *view, a *auditView) {
	refs := func(ref string) []string {
		if a.ok {
			return a.refTxns[ref]
		}
		return v.byRef[ref]
	}
	known := map[string]bool{}
	for _, op := range r.oracle.Ops() {
		known[op.Ref] = true
		if op.Kind == OpVoid && !a.ok {
			c.skip("I3", "voids have no entries; their presence needs the auditor connection")
			continue
		}
		in := refs(op.Ref)
		switch op.State {
		case StateAcked:
			ids := op.TxnIDs()
			if r.cutCommitted[op.Ref] {
				// The ledger had committed the cut call: the retry must
				// have been answered with the stored result, not posted
				// again.
				c.check("I3", "cut_after_commit_answered_as_replay", op.Replays() > 0 && len(ids) == 1,
					"op %s (%s): committed before the connection was cut, retry answered %d replays over %d transactions %v",
					op.Ref, op.Scenario, op.Replays(), len(ids), ids)
			}
			c.check("I3", "acknowledged_as_one_transaction", len(ids) == 1,
				"op %s (%s) was acknowledged as %d different transactions %v", op.Ref, op.Scenario, len(ids), ids)
			fresh := len(op.Acks) - op.Replays()
			c.check("I3", "one_fresh_answer_per_op", fresh <= 1,
				"op %s (%s) got %d answers that were not replays (keys %v)", op.Ref, op.Scenario, fresh, op.Keys)
			c.check("I3", "acknowledged_in_ledger_exactly_once", len(in) == 1 && in[0] == ids[0],
				"op %s (%s) acknowledged as %v, ledger has %d transactions %v", op.Ref, op.Scenario, ids, len(in), in)
		case StateRejected:
			c.check("I3", "rejected_not_in_ledger", len(in) == 0,
				"op %s (%s) was refused (%s) but the ledger has %v", op.Ref, op.Scenario, op.Reason, in)
		case StateUnknown, StatePending:
			c.check("I3", "unanswered_at_most_once", len(in) <= 1,
				"op %s (%s) never answered, ledger has it %d times %v", op.Ref, op.Scenario, len(in), in)
		}
	}
	for _, id := range sortedKeys(v.txns) {
		t := v.txns[id]
		c.check("I3", "no_unexplained_transaction", known[t.ExternalRef],
			"txn %s (%s, ref %q) touches the run's accounts but the harness never sent it", t.ID, t.Code, t.ExternalRef)
	}
	r.dedupeSkips(c, "I3")
}

func (r *runner) dedupeSkips(c *checker, id string) {
	inv := c.inv(id)
	inv.Skipped = slices.Compact(inv.Skipped)
}

// I4: a replay returns an identical response; the same key with a
// different body is refused.
func (r *runner) checkI4(c *checker) {
	for _, op := range r.oracle.Ops() {
		if len(op.Acks) < 2 {
			continue
		}
		first := proto.Clone(op.Acks[0].Txn).(*ledgerv1.Transaction)
		first.Replayed = false
		for _, ack := range op.Acks[1:] {
			t := proto.Clone(ack.Txn).(*ledgerv1.Transaction)
			t.Replayed = false
			c.check("I4", "replay_identical", proto.Equal(first, t),
				"op %s (%s): answer %s differs from the first answer %s", op.Ref, op.Scenario, compact(t), compact(first))
		}
	}
	for _, p := range r.oracle.Probes() {
		name := "different_body_refused"
		if p.SameBody {
			name = "same_body_replayed"
		}
		c.check("I4", name, p.OK, "op %s: %s", p.Ref, p.Outcome)
	}
}

func compact(t *ledgerv1.Transaction) string {
	s := t.String()
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return strings.Join(strings.Fields(s), " ")
}

// I5: settled plus released never exceeds the hold; every hold is resolved
// at most once; no hold stays open past its expiry plus the worker
// interval.
func (r *runner) checkI5(c *checker, a *auditView, now time.Time, landed func(string) bool, bound time.Duration) {
	ops := map[string]Op{}
	for _, op := range r.oracle.Ops() {
		ops[op.Ref] = op
	}
	holds := r.oracle.Holds(now, landed)
	for _, h := range holds {
		c.check("I5", "resolved_at_most_once", len(h.Resolutions) <= 1,
			"hold %s was resolved by %d acknowledged requests %v", h.Ref, len(h.Resolutions), h.Resolutions)
		hop := ops[h.Ref]
		holdCust := hop.Legs[0]
		for _, ref := range h.Resolutions {
			rop := ops[ref]
			if rop.Kind != OpSettle || len(rop.Acks) == 0 {
				continue
			}
			var settled int64
			for _, e := range rop.Acks[0].Txn.GetEntries() {
				if e.GetAccountId() == holdCust.Account && e.GetSide() == holdCust.Side {
					settled += e.GetAmountMinor()
				}
			}
			c.check("I5", "settled_within_hold", settled <= holdCust.Amount,
				"hold %s for %d was settled for %d", h.Ref, holdCust.Amount, settled)
		}
	}
	for _, op := range ops {
		if !op.Probe {
			continue
		}
		c.check("I5", "resolving_a_closed_hold_refused", op.State != StateAcked,
			"%s on hold %s was accepted: %v", op.Scenario, op.Hold, op.TxnIDs())
		if op.State == StateRejected {
			c.check("I5", "refusal_is_hold_not_open", op.Reason == "HOLD_NOT_OPEN",
				"%s on hold %s refused with %s, want HOLD_NOT_OPEN", op.Scenario, op.Hold, op.Reason)
		}
	}
	if !a.ok {
		c.skip("I5", "resolution timing and count in the ledger (needs the auditor connection); release is still checked through pending balances in I2")
		return
	}
	expect := map[string]HoldView{}
	for _, h := range holds {
		expect[h.Ref] = h
	}
	var maxLate time.Duration
	for _, h := range a.holds {
		c.check("I5", "ledger_resolved_at_most_once", h.Resolutions <= 1, "hold %s (%s) has %d resolutions", h.ID, h.Ref, h.Resolutions)
		if h.ExpiresAt != nil && h.ExpiresAt.Add(bound).Before(now) {
			c.check("I5", "expired_hold_released_in_time", h.Resolutions >= 1,
				"hold %s (%s) expired at %s and is still open at %s (bound %s)", h.ID, h.Ref, h.ExpiresAt.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), bound)
		}
		if h.ResolutionCode == "hold_expiry" && h.ExpiresAt != nil && h.ResolvedAt != nil {
			late := h.ResolvedAt.Sub(*h.ExpiresAt)
			maxLate = max(maxLate, late)
			c.check("I5", "expiry_release_within_bound", late <= bound && late >= 0,
				"hold %s (%s) released %s after its expiry (bound %s)", h.ID, h.Ref, late, bound)
		}
		e, ok := expect[h.Ref]
		if !ok {
			continue
		}
		var want string
		switch e.Outcome {
		case HoldSettled:
			want = "post_pending"
		case HoldVoided:
			want = "void_pending/" + e.Resolutions[0]
		case HoldExpired:
			want = "void_pending/hold_expiry"
		case HoldOpen:
			want = ""
		}
		got := h.ResolutionKind
		switch {
		case h.ResolutionKind == "void_pending" && h.ResolutionCode == "hold_expiry":
			got += "/hold_expiry"
		case h.ResolutionKind == "void_pending":
			got += "/" + h.ResolutionRef
		}
		c.check("I5", "ledger_outcome_matches_oracle", got == want,
			"hold %s (%s): oracle expects %q, ledger shows %q", h.ID, h.Ref, want, got)
	}
	c.inv("I5").Counts["max_expiry_lateness_ms"] = maxLate.Milliseconds()
}

// I6: no limited account below its limit: sampled during the run, over
// every prefix of its posted history, and at the end by the oracle.
func (r *runner) checkI6(c *checker, v *view, now time.Time, landed func(string) bool) {
	s := &r.limits
	s.mu.Lock()
	for _, viol := range s.violations {
		c.bad("I6", "sample_within_limit", "%s", viol)
	}
	if len(s.violations) == 0 && s.samples > 0 {
		inv := c.inv("I6")
		inv.Checked += s.samples
		inv.Counts["sample_within_limit"] += s.samples
	}
	s.mu.Unlock()
	exp := r.oracle.Expected(now, landed)
	for _, m := range r.oracle.Accounts() {
		if !m.Limited {
			continue
		}
		var run int64
		low := int64(0)
		for _, it := range v.entries[m.ID] {
			if k := it.GetKind(); k == ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED || k == ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING {
				run += m.Effect(it.GetEntry().GetSide(), it.GetEntry().GetAmountMinor())
				low = min(low, run)
			}
		}
		c.check("I6", "posted_history_within_limit", low >= -m.Overdraft,
			"%s: posted balance reached %d, limit -%d", m.Code, low, m.Overdraft)
		e := exp[m.ID]
		c.check("I6", "oracle_final_within_limit", e.Posted-e.Pending >= -m.Overdraft,
			"%s: oracle final posted=%d pending=%d, limit -%d", m.Code, e.Posted, e.Pending, m.Overdraft)
		acc := v.accounts[m.ID]
		c.check("I6", "ledger_final_within_limit", acc.GetPostedBalanceMinor()-acc.GetPendingBalanceMinor() >= -m.Overdraft,
			"%s: ledger final posted=%d pending=%d, limit -%d", m.Code, acc.GetPostedBalanceMinor(), acc.GetPendingBalanceMinor(), m.Overdraft)
	}
}
