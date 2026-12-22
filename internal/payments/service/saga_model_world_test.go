package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The system half of the model-based saga test: the real payments service
// over gRPC, the real ledger and customers services, three Postgres
// databases, a scripted rail, and faults switched on for one step at a
// time. After every step the databases are compared with the model.

// sagaRuns plays sequences against one running system.
type sagaRuns struct {
	*sagaSystem
	seq     int
	covered map[string]int // what the sequences exercised
}

// sagaWorld is one sequence's customers and payments, with the model.
type sagaWorld struct {
	*sagaRuns
	ctx     context.Context
	m       *sagaModel
	name    string
	cust    [2]uuid.UUID
	acct    [2]uuid.UUID
	payee   uuid.UUID
	ids     []sagaIDs // by payment
	answers map[string]*paymentsv1.Payment
}

type sagaIDs struct{ id, uetr, e2e string }

// runSaga plays ops, comparing after each, then lets everything finish and
// checks the payments at rest. The step it failed at is in the error.
func (y *sagaRuns) runSaga(t *testing.T, ops []sagaOp) error {
	t.Helper()
	for {
		day := dubaiDay()
		err := y.runSagaOnce(t, ops)
		if day == dubaiDay() {
			return err
		}
		// The daily limit started again half-way: the model has one day.
	}
}

func dubaiDay() string {
	return time.Now().In(time.FixedZone("Asia/Dubai", 4*3600)).Format(time.DateOnly)
}

func (y *sagaRuns) runSagaOnce(t *testing.T, ops []sagaOp) (err error) {
	t.Helper()
	y.seq++
	w := &sagaWorld{sagaRuns: y, ctx: context.Background(), m: &sagaModel{}, name: fmt.Sprintf("saga-%d", y.seq),
		answers: map[string]*paymentsv1.Payment{}}
	w.cust[0], w.acct[0] = y.customer(t, true, sagaFundA)
	w.cust[1], w.acct[1] = y.customer(t, true, sagaFundB)
	w.payee = y.payee(t, w.cust[0], sqlcgen.PaymentsScreeningStatusClear)
	defer func() {
		if err != nil {
			// What a failed sequence left open must not reach the next one's
			// recovery passes.
			w.discard(t)
		}
	}()
	if err := w.passLease(w.ctx); err != nil {
		return err
	}
	for i, o := range ops {
		if err := w.step(o); err != nil {
			return fmt.Errorf("step %d %s: %w", i+1, o, err)
		}
	}
	return w.rest()
}

// step does o to the system and the model and compares them.
func (w *sagaWorld) step(o sagaOp) error {
	w.ledgerFaults.fault.Store(&o.Ledger)
	w.script.set(o.Rail)
	w.originators.down.Store(o.CustDown)
	w.originators.refuse.Store(o.CustRefuse)
	if o.Crash != "" {
		w.crashAt.Store(&o.Crash)
	}
	err := w.do(o)
	w.ledgerFaults.fault.Store(nil)
	w.script.set(railAccept)
	w.originators.down.Store(false)
	w.originators.refuse.Store(false)
	w.crashAt.Store(nil)
	if err != nil {
		return err
	}
	return w.compare()
}

func (w *sagaWorld) cover(what string) { w.covered[what]++ }

func (w *sagaWorld) do(o sagaOp) error {
	m := w.m
	switch o.Kind {
	case opOutbound, opInternal:
		p := &mPay{key: fmt.Sprintf("%s-%d", w.name, len(m.pays)+1), outbound: o.Kind == opOutbound, fromB: o.FromB,
			amt: o.Amt, state: "created"}
		m.touched(p)
		m.pays = append(m.pays, p)
		want := m.attempt(p, o)
		if err := w.create(p, o.copies(), want, false); err != nil {
			return err
		}
		return w.learnIDs(p)
	case opAdvance:
		m.advance()
		return w.passLease(w.ctx)
	case opRecover:
		m.recover(o)
		if _, err := w.svc.RecoverStale(w.ctx); err != nil {
			return fmt.Errorf("recovery: %w", err)
		}
		return nil
	case opScreen:
		blocked := o.Status != "clear"
		if blocked == m.payeeBlocked {
			return nil
		}
		m.payeeBlocked = blocked
		w.cover("payee screening changed to " + o.Status)
		_, err := w.store.RecordPayeeScreening(w.ctx, db.Identity{Service: "payments", Actor: "system:screening"}, w.payee,
			sqlcgen.PaymentsScreeningStatus(o.Status), "saga-model")
		return err
	}
	// The rest act on a payment that exists, and the rail's messages on an
	// outbound one.
	var from []int
	for i, p := range m.pays {
		if p.outbound || o.Kind == opRetry || o.Kind == opReuse {
			from = append(from, i)
		}
	}
	if o.Kind == opReturn && o.Pay%4 != 0 {
		// A bank returns what it was paid: mostly the settled ones.
		if paid := slices.DeleteFunc(slices.Clone(from), func(i int) bool {
			return m.pays[i].state != "settled" && m.pays[i].state != "returned"
		}); len(paid) > 0 {
			from = paid
		}
	}
	if len(from) == 0 {
		return nil
	}
	i := from[len(from)-1-o.Pay%len(from)]
	p := m.pays[i]
	switch o.Kind {
	case opRetry:
		if p.keyDone {
			w.cover("retry replayed")
			if p.state == "rejected" {
				return w.create(p, 1, p.reason, true)
			}
			return w.create(p, 1, ansOK, true)
		}
		if !p.keyStale {
			w.cover("retry refused: in progress")
			return w.create(p, 1, ansInProgress, false)
		}
		w.cover("retry took over")
		p.keyStale = false
		return w.create(p, 1, m.attempt(p, o), false)
	case opReuse:
		err := w.reuse(p, o)
		if got := paymentserr.Reason(err); got != ansReused {
			return fmt.Errorf("payment %d: another request under its key answered %s, want %s", i+1, fmt.Sprint(err), ansReused)
		}
		return nil
	}
	switch o.Kind {
	case opReport, opDecide, opRace:
		st := o.Status
		if o.Kind == opRace {
			st = "ACSC"
		}
		if st == "ACSC" || st == "RJCT" {
			switch {
			case p.refused: // the rail contradicts its refusal, or never had it
			case p.open() && !p.railHas:
				return nil // a rail decides only what it has
			case p.railFinal == "" && p.railHas:
				p.railFinal = st
			case p.railFinal != "" && p.rail != p.railFinal && p.open():
				st = p.railFinal // decided and not told yet: it tells the truth
			}
		} else if p.open() && !p.railHas && !p.refused {
			return nil
		}
		if o.Kind == opDecide {
			return nil
		}
		if o.Kind == opRace {
			return w.race(p, i, st)
		}
		return w.report(p, i, st, o)
	case opReturn:
		return w.giveBack(p, i, o)
	}
	return fmt.Errorf("unknown step %q", o.Kind)
}

// create sends the payment's request n times at once and checks the
// answers against want.
func (w *sagaWorld) create(p *mPay, n int, want string, replayed bool) error {
	type answer struct {
		p        *paymentsv1.Payment
		replayed bool
		err      error
	}
	out := make([]answer, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { out[i].p, out[i].replayed, out[i].err = w.send(p) })
	}
	wg.Wait()
	fresh := 0
	for _, a := range out {
		got := ansOK
		if a.err != nil {
			got = paymentserr.Reason(a.err)
		}
		if n > 1 && got == ansInProgress {
			continue // another copy holds the key; the first to claim it answers
		}
		if got != want {
			return fmt.Errorf("answered %q (%s), want %q", got, fmt.Sprint(a.err), want)
		}
		if a.err != nil {
			continue
		}
		if !a.replayed {
			fresh++
		} else if n == 1 && !replayed {
			return errors.New("answered as a replay; the request was not finished before")
		}
		if got := stateName(a.p.GetState()); got != p.answered {
			return fmt.Errorf("answered a %s payment, want %s", got, p.answered)
		}
		if first := w.answers[p.key]; first == nil {
			w.answers[p.key] = a.p
		} else if !proto.Equal(first, a.p) {
			return fmt.Errorf("a repeated request got another answer: %v, first %v", a.p, first)
		}
	}
	if want == ansOK && !replayed && fresh != 1 {
		return fmt.Errorf("%d fresh answers to %d copies, want 1", fresh, n)
	}
	if replayed && fresh != 0 {
		return errors.New("a finished request was run again")
	}
	return nil
}

func side(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (w *sagaWorld) send(p *mPay) (*paymentsv1.Payment, bool, error) {
	cid, acct := w.cust[side(p.fromB)], w.acct[side(p.fromB)]
	if p.outbound {
		r, err := w.client.CreateOutboundPayment(asCustomer(cid), outReq(p.key, cid, acct, w.payee, p.amt))
		return r.GetPayment(), r.GetReplayed(), err
	}
	r, err := w.client.CreateInternalTransfer(asCustomer(cid), transferReq(p.key, cid, acct, w.acct[side(!p.fromB)], p.amt))
	return r.GetPayment(), r.GetReplayed(), err
}

// reuse sends another request under the payment's key: another amount, or
// the other operation.
func (w *sagaWorld) reuse(p *mPay, o sagaOp) error {
	other := *p
	if o.Pay%2 == 0 || p.fromB {
		other.amt++
	} else {
		other.outbound = !p.outbound
	}
	_, _, err := w.send(&other)
	return err
}

// learnIDs reads the new payment's ids, which an unanswered request does
// not tell.
func (w *sagaWorld) learnIDs(p *mPay) error {
	var id sagaIDs
	if err := w.pdb.Super.QueryRow(w.ctx, `SELECT p.id::text, coalesce(p.uetr, ''), coalesce(p.end_to_end_id, '')
		FROM payments.payments p JOIN payments.idempotency_keys k ON k.payment_id = p.id WHERE k.key = $1`, p.key).
		Scan(&id.id, &id.uetr, &id.e2e); err != nil {
		return fmt.Errorf("read the new payment: %w", err)
	}
	w.ids = append(w.ids, id)
	return nil
}

func (w *sagaWorld) statusReport(i int, st string) iso20022.StatusReport {
	sr := iso20022.StatusReport{OriginalUETR: w.ids[i].uetr, OriginalEndToEndID: w.ids[i].e2e, Status: iso20022.TxStatus(st)}
	if st == "RJCT" {
		sr.ReasonCode = "AC04"
	}
	return sr
}

func (w *sagaWorld) report(p *mPay, i int, st string, o sagaOp) error {
	from := p.state
	if p.refused && p.state == "held" {
		from = "held, refused"
	}
	want, ok := w.m.report(p, st, o.Ledger)
	w.cover("report " + st + " on " + from + ": " + string(want))
	n := o.copies()
	got, errs := make([]StatusResult, n), make([]error, n)
	var wg sync.WaitGroup
	for c := range n {
		wg.Go(func() { got[c], errs[c] = w.svc.ApplyStatusReport(w.ctx, w.statusReport(i, st)) })
	}
	wg.Wait()
	for c := range n {
		switch {
		case ok != (errs[c] == nil):
			return fmt.Errorf("payment %d: %s report returned %s, want an answer: %v", i+1, st, fmt.Sprint(errs[c]), ok)
		case ok && got[c] != want && (n == 1 || want != StatusApplied || got[c] != StatusDuplicate):
			return fmt.Errorf("payment %d: %s report was %q, want %q", i+1, st, got[c], want)
		}
	}
	return nil
}

// race lets a recovery pass and the rail's ACSC run at the same time, right
// after the clock passed every lease. Whatever the order the payment
// settles; whether its key was completed too depends on the order.
func (w *sagaWorld) race(p *mPay, i int, st string) error {
	if st != "ACSC" || !p.open() || p.refused || !p.railHas || p.rail == "RJCT" {
		return nil
	}
	w.cover("ACSC raced recovery on " + p.state)
	w.m.advance()
	if err := w.passLease(w.ctx); err != nil {
		return err
	}
	keyDone := p.keyDone
	w.m.report(p, st, ledgerOK)
	p.keyDone = true // recovery leaves this one to us
	w.m.recover(sagaOp{Rail: railAccept})
	var wg sync.WaitGroup
	var rerr, serr error
	wg.Go(func() { _, rerr = w.svc.RecoverStale(w.ctx) })
	wg.Go(func() { _, serr = w.svc.ApplyStatusReport(w.ctx, w.statusReport(i, st)) })
	wg.Wait()
	if err := errors.Join(rerr, serr); err != nil {
		return fmt.Errorf("payment %d: ACSC racing recovery: %w", i+1, err)
	}
	if !keyDone {
		if err := w.pdb.Super.QueryRow(w.ctx, `SELECT state <> 'in_progress', locked_at < $2 FROM payments.idempotency_keys WHERE key = $1`,
			p.key, time.UnixMicro(w.staleSince.Load())).Scan(&p.keyDone, &p.keyStale); err != nil {
			return err
		}
		if p.keyDone {
			p.answered = "" // sent or settled, by who came first: read it
			var body []byte
			if err := w.pdb.Super.QueryRow(w.ctx, `SELECT response_body FROM payments.idempotency_keys WHERE key = $1`, p.key).Scan(&body); err != nil {
				return err
			}
			var r paymentsv1.CreateOutboundPaymentResponse
			if err := proto.Unmarshal(body, &r); err != nil {
				return err
			}
			p.answered = stateName(r.GetPayment().GetState())
			if p.answered != "sent" && p.answered != "settled" {
				return fmt.Errorf("payment %d: the stored answer is %q", i+1, p.answered)
			}
		}
	}
	return nil
}

func (w *sagaWorld) giveBack(p *mPay, i int, o sagaOp) error {
	amt := p.amt
	switch o.Amt { // the whole amount, half, or too much
	case 1:
		amt = max(p.amt/2, 1)
	case -1:
		amt = p.amt + 1
	}
	from := p.state
	want := w.m.giveBack(p, amt, o.Ledger)
	w.cover("return on " + from + ": " + string(want))
	n := o.copies()
	got, errs := make([]ReturnResult, n), make([]error, n)
	var wg sync.WaitGroup
	for c := range n {
		wg.Go(func() {
			got[c], errs[c] = w.svc.ApplyPaymentReturn(w.ctx, iso20022.PaymentReturn{OriginalUETR: w.ids[i].uetr,
				OriginalEndToEndID: w.ids[i].e2e, Amount: iso20022.Amount{Minor: amt, Currency: "AED"}, ReasonCode: "AC04"})
		})
	}
	wg.Wait()
	for c := range n {
		if errs[c] != nil || (got[c] != want && (n == 1 || want != ReturnApplied || got[c] != ReturnDuplicate)) {
			return fmt.Errorf("payment %d: return was %q (%s), want %q", i+1, got[c], fmt.Sprint(errs[c]), want)
		}
	}
	return nil
}

// rest stops the faults, lets the rail answer and recovery run, and checks
// that nothing is stuck: every payment and key is final within a few
// passes, and Mizan and the rail agree about every payment.
func (w *sagaWorld) rest() error {
	const passes = 4
	for range passes {
		if !slices.ContainsFunc(w.m.pays, func(p *mPay) bool { return !p.final() || !p.keyDone || (p.ret != nil && !p.ret.settled) }) {
			break
		}
		for _, o := range []sagaOp{{Kind: opAdvance}, {Kind: opRecover, Rail: railAccept}} {
			if err := w.step(o); err != nil {
				return fmt.Errorf("coming to rest, %s: %w", o.Kind, err)
			}
		}
		back := 0
		for i := len(w.m.pays) - 1; i >= 0; i-- {
			p := w.m.pays[i]
			if !p.outbound {
				continue
			}
			back++
			if p.open() && p.railHas {
				if err := w.step(sagaOp{Kind: opReport, Pay: back - 1, Status: "ACSC"}); err != nil {
					return fmt.Errorf("coming to rest, the rail's answer for payment %d: %w", i+1, err)
				}
			}
		}
	}
	for i, p := range w.m.pays {
		settled := p.state == "settled" || p.state == "returned"
		switch {
		case !p.final() || !p.keyDone:
			return fmt.Errorf("at rest: payment %d is stuck: %s, key finished: %v", i+1, p.state, p.keyDone)
		case p.ret != nil && !p.ret.settled:
			return fmt.Errorf("at rest: the return of payment %d is stuck", i+1)
		case p.risk219:
			// The documented loss, and only it: voided, whatever the rail did.
			if p.state != "voided" {
				return fmt.Errorf("at rest: payment %d is %s, refused after a crashed send (#219); want voided", i+1, p.state)
			}
			w.cover("KNOWN RISK #219: refused after a crashed send, voided though the rail has it")
		case p.outbound && settled != (p.railFinal == "ACSC"):
			return fmt.Errorf("at rest: payment %d is %s, the rail says %q", i+1, p.state, p.railFinal)
		}
		kind := "internal "
		if p.outbound {
			kind = "outbound "
		}
		w.cover("ended: " + kind + p.state)
		if p.refused && p.state == "rejected" {
			w.cover("ended: outbound rejected, refused after its hold (the payee changed)")
		}
	}
	// Every ledger, not only this sequence's part of it.
	var net int64
	if err := w.ldb.Owner.QueryRow(w.ctx, `SELECT coalesce(sum(CASE side WHEN 'debit' THEN amount ELSE -amount END), 0)
		FROM ledger.entries`).Scan(&net); err != nil || net != 0 {
		return fmt.Errorf("at rest: the ledger nets to %d (%w)", net, err)
	}
	return nil
}

func stateName(s paymentsv1.PaymentState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "PAYMENT_STATE_"))
}

// compare reads the databases and the rail and checks them against the
// model, and the invariants that need no model.
func (w *sagaWorld) compare() error {
	// The payments, their keys and returns.
	rows, err := w.pdb.Super.Query(w.ctx, `SELECT p.id::text, p.state::text, p.refused_reason IS NOT NULL, coalesce(p.rail_status::text, ''), k.state::text <> 'in_progress',
		  EXISTS (SELECT 1 FROM payments.payment_approvals a WHERE a.payment_id = p.id),
		  coalesce(r.state::text, ''), coalesce(r.amount_minor, 0), coalesce(r.id::text, '')
		FROM payments.payments p JOIN payments.idempotency_keys k ON k.payment_id = p.id
		LEFT JOIN payments.payments r ON r.original_payment_id = p.id
		WHERE p.customer_id = ANY($1) AND p.kind <> 'return' ORDER BY p.created_at, p.id`, w.cust[:])
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		id, state, rail    string
		keyDone, approved  bool
		refused            bool
		retState           string
		retAmt             int64
		retID              string
		holds, posts       int
		settles, voids     int
		returnPosts, other int
	}
	got := map[string]*row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.state, &r.refused, &r.rail, &r.keyDone, &r.approved, &r.retState, &r.retAmt, &r.retID); err != nil {
			return err
		}
		if got[r.id] != nil {
			return fmt.Errorf("payment %s has two returns", r.id)
		}
		got[r.id] = &r
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(got) != len(w.m.pays) {
		return fmt.Errorf("%d payments recorded, want %d", len(got), len(w.m.pays))
	}
	if err := w.checkEvents(); err != nil {
		return err
	}

	// Every ledger transaction on the two accounts, by the payment it names.
	byRef := map[string]*row{}
	for _, r := range got {
		byRef[r.id] = r
		if r.retID != "" {
			byRef[r.retID] = r
		}
	}
	trows, err := w.ldb.Owner.Query(w.ctx, `SELECT coalesce(t.external_ref, ''), t.kind::text, t.code,
		  (SELECT coalesce(sum(CASE side WHEN 'debit' THEN amount ELSE -amount END), 0)::bigint FROM ledger.entries WHERE transaction_id = t.id)
		FROM ledger.transactions t
		WHERE t.id IN (SELECT transaction_id FROM ledger.entries WHERE account_id = ANY($1))
		   OR t.pending_id IN (SELECT transaction_id FROM ledger.entries WHERE account_id = ANY($1))`, w.acct[:])
	if err != nil {
		return err
	}
	defer trows.Close()
	for trows.Next() {
		var ref, kind, code string
		var net int64
		if err := trows.Scan(&ref, &kind, &code, &net); err != nil {
			return err
		}
		if net != 0 {
			return fmt.Errorf("a %s %s transaction nets to %d", kind, code, net)
		}
		if ref == "" && code == "payment_in" {
			continue // the funding
		}
		r := byRef[ref]
		if r == nil {
			return fmt.Errorf("a %s %s transaction names no payment of this customer: %q", kind, code, ref)
		}
		switch {
		case kind == "pending":
			r.holds++
		case kind == "post_pending":
			r.settles++
		case kind == "void_pending":
			r.voids++
		case code == "transfer":
			r.posts++
		case code == "payment_return" && ref == r.retID:
			r.returnPosts++
		default:
			r.other++
		}
	}
	if err := trows.Err(); err != nil {
		return err
	}

	n := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	for i, p := range w.m.pays {
		r := got[w.ids[i].id]
		if r == nil {
			return fmt.Errorf("payment %d is gone", i+1)
		}
		bad := func(what string, got, want any) error {
			return fmt.Errorf("payment %d (%d fils): %s is %v, the model says %v", i+1, p.amt, what, got, want)
		}
		retState, retAmt := "", int64(0)
		if p.ret != nil {
			retState, retAmt = "created", p.ret.amt
			if p.ret.settled {
				retState = "settled"
			}
		}
		switch {
		case r.state != p.state:
			return bad("state", r.state, p.state)
		case r.refused != p.refused:
			return bad("refusal recorded", r.refused, p.refused)
		case r.rail != p.rail:
			return bad("rail status", r.rail, p.rail)
		case r.keyDone != p.keyDone:
			return bad("key finished", r.keyDone, p.keyDone)
		case r.approved != p.approved:
			return bad("approved", r.approved, p.approved)
		case r.retState != retState || r.retAmt != retAmt:
			return bad("return", fmt.Sprint(r.retState, " ", r.retAmt), fmt.Sprint(retState, " ", retAmt))
		case r.holds != n(p.hold != holdNone):
			return bad("holds in the ledger", r.holds, p.hold)
		case r.settles != n(p.hold == holdSettled):
			return bad("settlements in the ledger", r.settles, p.hold)
		case r.voids != n(p.hold == holdVoid):
			return bad("voids in the ledger", r.voids, p.hold)
		case r.posts != n(p.posted):
			return bad("postings in the ledger", r.posts, p.posted)
		case r.returnPosts != n(p.ret != nil && p.ret.posted):
			return bad("returns in the ledger", r.returnPosts, p.ret != nil && p.ret.posted)
		case r.other != 0:
			return bad("other ledger transactions", r.other, 0)
		}
		// Without the model: charged at most once, a finished payment holds
		// nothing, a settled one has exactly one settlement.
		charges, openHolds := r.posts+r.settles, r.holds-r.settles-r.voids
		settled := r.state == "settled" || r.state == "returned"
		switch {
		case charges > 1:
			return fmt.Errorf("payment %d charged %d times", i+1, charges)
		case openHolds < 0 || (p.final() && openHolds != 0):
			return fmt.Errorf("payment %d is %s with %d open holds", i+1, r.state, openHolds)
		case settled && charges != 1:
			return fmt.Errorf("payment %d is %s with %d settlements", i+1, r.state, charges)
		}
		if err := w.checkRail(p, i); err != nil {
			return err
		}
	}
	for b := range w.acct {
		posted, pending := w.m.balance(b == 1)
		a, err := w.ledgerFaults.GetAccount(w.ctx, "system:test", w.acct[b])
		if err != nil {
			return err
		}
		var gotPosted, gotPending int64
		if err := w.ldb.Owner.QueryRow(w.ctx, `SELECT credits_posted - debits_posted, debits_pending - credits_pending FROM ledger.accounts
			WHERE id = $1`, w.acct[b]).Scan(&gotPosted, &gotPending); err != nil {
			return err
		}
		if gotPosted != posted || gotPending != pending || a.AvailableMinor != posted-pending {
			return fmt.Errorf("customer %c has %d posted, %d held, %d available; the model says %d, %d, %d", 'A'+b,
				gotPosted, gotPending, a.AvailableMinor, posted, pending, posted-pending)
		}
	}
	return nil
}

// checkEvents checks the recorded history: unbroken, and only through
// moves the design allows.
func (w *sagaWorld) checkEvents() error {
	rows, err := w.pdb.Super.Query(w.ctx, `SELECT p.id::text, p.kind::text, coalesce(e.from_state::text, ''), e.to_state::text
		FROM payments.payment_events e JOIN payments.payments p ON p.id = e.payment_id
		WHERE p.customer_id = ANY($1) ORDER BY e.id`, w.cust[:])
	if err != nil {
		return err
	}
	defer rows.Close()
	last := map[string]string{}
	for rows.Next() {
		var id, kind, from, to string
		if err := rows.Scan(&id, &kind, &from, &to); err != nil {
			return err
		}
		if from != last[id] {
			return fmt.Errorf("payment %s was %q and then moved from %q", id, last[id], from)
		}
		switch {
		case from == "" && to != "created":
			return fmt.Errorf("payment %s starts %s", id, to)
		case from != "" && from != to && !sagaTransitions[kind+" "+from+">"+to]:
			return fmt.Errorf("%s payment %s moved %s to %s, which the design does not allow", kind, id, from, to)
		}
		last[id] = to
	}
	return rows.Err()
}

// checkRail checks what the rail was sent for a payment: always the same
// payment (one UETR, the amount), and nothing for one never held.
func (w *sagaWorld) checkRail(p *mPay, i int) error {
	if !p.outbound {
		return nil
	}
	w.script.mu.Lock()
	defer w.script.mu.Unlock()
	sent := w.script.sent[w.ids[i].e2e]
	for _, ct := range sent {
		if ct.UETR != w.ids[i].uetr || ct.Amount.Minor != p.amt {
			return fmt.Errorf("payment %d was sent to the rail as %s for %d, it is %s for %d", i+1, ct.UETR, ct.Amount.Minor, w.ids[i].uetr, p.amt)
		}
	}
	if has := w.script.has[w.ids[i].uetr]; has != p.railHas {
		return fmt.Errorf("payment %d: the rail has it: %v, the model says %v", i+1, has, p.railHas)
	}
	if p.railHas && p.hold == holdVoid && p.rail != "RJCT" && !p.risk219 {
		return fmt.Errorf("payment %d is at the rail and its hold was released: nothing is left to pay it with", i+1)
	}
	if len(sent) > 0 && (p.state == "created" || p.state == "rejected") {
		return fmt.Errorf("payment %d is %s and was sent to the rail", i+1, p.state)
	}
	return nil
}

// discard removes the sequence's open payments from recovery's sight, as
// the superuser with the triggers off. Test cleanup only.
func (w *sagaWorld) discard(t *testing.T) {
	t.Helper()
	if _, err := w.pdb.Super.Exec(w.ctx, `BEGIN; SET LOCAL session_replication_role = replica;
		DELETE FROM payments.idempotency_keys WHERE state = 'in_progress';
		DELETE FROM payments.payments WHERE state IN ('created', 'held', 'sent', 'unknown'); COMMIT`); err != nil {
		t.Fatalf("discard a failed sequence: %v", err)
	}
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		t.Fatalf("%s=%q is not a count", name, v)
	}
	return n
}

func sagaRand(seed, seq int) *rand.Rand {
	return rand.New(rand.NewPCG(uint64(seed), uint64(seq))) //nolint:gosec // a reproducible test sequence, not a secret; both are non-negative
}

// showSaga prints ops as Go, to be pasted into a test.
func showSaga(ops []sagaOp) string {
	var b strings.Builder
	for _, o := range ops {
		b.WriteString("\t" + o.String() + ",\n")
	}
	return "[]sagaOp{\n" + b.String() + "}"
}

// TestSagaModel plays random sequences of requests, rail answers, faults,
// clock jumps and recovery passes against the real payments service,
// ledger and databases, and after every step compares them with the model in
// saga_model_test.go (docs/design/payments.md, "Model-based saga test").
//
//	SAGA_MODEL_SEED        the seed (default 1)
//	SAGA_MODEL_SEQUENCES   how many sequences (default 20)
//	SAGA_MODEL_STEPS       steps in each, before coming to rest (default 40)
//	SAGA_MODEL_FIRST       the first sequence's number, to repeat one
func TestSagaModel(t *testing.T) {
	y := &sagaRuns{sagaSystem: newSagaSystem(t), covered: map[string]int{}}
	seed, steps := envInt(t, "SAGA_MODEL_SEED", 1), envInt(t, "SAGA_MODEL_STEPS", 40)
	first, sequences := envInt(t, "SAGA_MODEL_FIRST", 1), envInt(t, "SAGA_MODEL_SEQUENCES", 20)

	t.Run("the saga does what the model says", func(t *testing.T) {
		start, played := time.Now(), 0
		for n := first; n < first+sequences; n++ {
			ops := genSaga(sagaRand(seed, n), steps)
			err := y.runSaga(t, ops)
			played += len(ops)
			if err == nil {
				continue
			}
			short := shrink(ops, 150, func(c []sagaOp) bool { return y.runSaga(t, c) != nil })
			t.Fatalf("seed %d, sequence %d: %v\nrepeat it with SAGA_MODEL_SEED=%d SAGA_MODEL_FIRST=%d SAGA_MODEL_SEQUENCES=1 SAGA_MODEL_STEPS=%d\n"+
				"shortest failing sequence found (%d of %d steps): %v\n%s",
				seed, n, err, seed, n, steps, len(short), len(ops), y.runSaga(t, short), showSaga(short))
		}
		t.Logf("seed %d: %d sequences, %d steps, in %s", seed, sequences, played, time.Since(start).Round(time.Millisecond))
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range y.covered {
				if !yield(k) {
					return
				}
			}
		}) {
			t.Logf("%6d  %s", y.covered[k], k)
		}
	})

	// The negative control: the same test over a saga whose ledger requests
	// are not repeatable (a new id each time) must fail, and shrink to a
	// request that is run twice.
	t.Run("control: a saga that repeats its ledger requests under new ids is caught", func(t *testing.T) {
		y.ledgerFaults.newIDs.Store(true)
		defer y.ledgerFaults.newIDs.Store(false)
		ops := []sagaOp{{Kind: opInternal, Amt: 100, Ledger: ledgerLost}, {Kind: opAdvance}, {Kind: opRecover, Rail: railAccept}}
		if err := y.runSaga(t, ops); err == nil {
			t.Fatal("not caught")
		} else {
			t.Logf("caught: %v", err)
		}
	})

	// The path of decision 69, which random sequences reach rarely: the
	// payee changes after the hold, the release's answer is lost (or the
	// process dies before it), and the payee is cleared again before the
	// next attempt, by recovery or by the client's retry.
	t.Run("the payee changes after the hold, then is cleared: the payment is rejected, never sent", func(t *testing.T) {
		for _, lost := range []sagaOp{
			{Kind: opRecover, Rail: railAccept, Ledger: ledgerVoidLost},
			{Kind: opRecover, Rail: railAccept, Crash: "after_refusal"},
			{Kind: opRetry, Rail: railAccept, Ledger: ledgerVoidLost},
		} {
			for _, finish := range []sagaOp{{Kind: opRecover, Rail: railAccept}, {Kind: opRetry, Rail: railAccept}} {
				ops := []sagaOp{
					{Kind: opOutbound, Amt: 100, Rail: railAccept, Crash: "after_hold"},
					{Kind: opScreen, Status: "potential_match"},
					{Kind: opAdvance}, lost,
					{Kind: opScreen, Status: "clear"},
					{Kind: opAdvance}, finish,
				}
				if err := y.runSaga(t, ops); err != nil {
					t.Fatalf("%v\n%s", err, showSaga(ops))
				}
			}
		}
	})

	// The second one: a saga that releases the hold of a refused payment
	// without having recorded the refusal (decision 67).
	t.Run("control: a release before its refusal is recorded is caught", func(t *testing.T) {
		stored := y.svc.store
		y.svc.store = forgetfulStore{stored}
		defer func() { y.svc.store = stored }()
		ops := []sagaOp{{Kind: opOutbound, Amt: 100, Rail: railRefuse, Ledger: ledgerOK}}
		if err := y.runSaga(t, ops); err == nil {
			t.Fatal("not caught")
		} else {
			t.Logf("caught: %v", err)
		}
	})

	// The third: the same, for a created payment whose payee changed after
	// its hold (decision 69).
	t.Run("control: a release after the hold before its refusal is recorded is caught", func(t *testing.T) {
		stored := y.svc.store
		y.svc.store = forgetfulStore{stored}
		defer func() { y.svc.store = stored }()
		ops := []sagaOp{
			{Kind: opOutbound, Amt: 100, Rail: railAccept, Crash: "after_hold"},
			{Kind: opScreen, Status: "potential_match"},
			{Kind: opAdvance},
			{Kind: opRecover, Rail: railAccept, Ledger: ledgerVoidLost},
		}
		if err := y.runSaga(t, ops); err == nil {
			t.Fatal("not caught")
		} else {
			t.Logf("caught: %v", err)
		}
	})
}

// forgetfulStore answers RecordRefusal and RecordHoldRefusal without
// recording anything.
type forgetfulStore struct{ Store }

func (s forgetfulStore) RecordRefusal(ctx context.Context, id db.Identity, pid uuid.UUID, reason string) (store.Payment, error) {
	p, err := s.GetPayment(ctx, id, pid)
	p.RefusedReason = pgtype.Text{String: reason, Valid: true}
	return p, err
}

func (s forgetfulStore) RecordHoldRefusal(ctx context.Context, id db.Identity, pid, holdID uuid.UUID, reason string) (store.Payment, error) {
	p, err := s.GetPayment(ctx, id, pid)
	p.RefusedReason = pgtype.Text{String: reason, Valid: true}
	p.LedgerHoldID = pgtype.UUID{Bytes: holdID, Valid: true}
	return p, err
}
