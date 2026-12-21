package prove

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	paymentsstore "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// ledgerCount counts transactions of kind touching acct on side, as the
// ledger auditor. Scenarios use a fresh customer, so every such
// transaction belongs to the scenario.
func (sv *Services) ledgerCount(ctx context.Context, kind string, acct, side string) (int, error) {
	var n int
	err := sv.LedgerAuditor.QueryRow(ctx, `SELECT count(DISTINCT t.id) FROM ledger.transactions t
		JOIN ledger.entries e ON e.transaction_id = t.id
		WHERE t.kind = $1::ledger.txn_kind AND e.account_id = $2::uuid AND e.side = $3::ledger.entry_side`, kind, acct, side).Scan(&n)
	return n, err
}

func (sv *Services) balances(ctx context.Context, acct string) (posted, pending int64, err error) {
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	a, err := sv.ledgerAdmin.GetAccount(c, &ledgerv1.GetAccountRequest{AccountId: acct})
	return a.GetPostedBalanceMinor(), a.GetPendingBalanceMinor(), err
}

// payee saves a screened-clear payee at the other bank for the customer,
// through the payments store as the api service would (payees have no RPC
// until P3.7).
func (sv *Services) payee(ctx context.Context, cid uuid.UUID) (uuid.UUID, error) {
	ib, err := iban.New("AE", "033", fmt.Sprintf("%016d", 7_000_000+sv.seq.Add(1)))
	if err != nil {
		return uuid.Nil, err
	}
	p, err := sv.payStore.AddPayee(ctx, db.Identity{Service: "api", Actor: "customer:" + cid.String()},
		paymentsstore.NewPayee{ID: uuid.New(), CustomerID: cid, Iban: ib.Electronic(), Name: "Omar Payeename Sample", AgentBic: otherBIC})
	if err != nil {
		return uuid.Nil, fmt.Errorf("add payee: %w", err)
	}
	if _, err := sv.payStore.RecordPayeeScreening(ctx, db.Identity{Service: "payments", Actor: "system:screening"},
		p.ID, sqlcgen.PaymentsScreeningStatusClear, sv.lists.Version()); err != nil {
		return uuid.Nil, fmt.Errorf("screen payee: %w", err)
	}
	return p.ID, nil
}

// call retries a payments call while its answer is "try again" (another
// attempt holds the key, or a dependency did not answer), as a client
// must, with the same request.
func call[T any](ctx context.Context, f func() (T, error)) (T, int, error) {
	var out T
	var err error
	for i := range 100 {
		out, err = f()
		switch status.Code(err) {
		case codes.Aborted, codes.Unavailable, codes.DeadlineExceeded:
			if !sleepCtx(ctx, 50*time.Millisecond) {
				return out, i + 1, err
			}
			continue
		}
		return out, i + 1, err
	}
	return out, 100, err
}

func (sv *Services) getPayment(ctx context.Context, pid string) (*paymentsv1.Payment, error) {
	r, err := sv.pay["console"].GetPayment(withActor(ctx, staffMaker), &paymentsv1.GetPaymentRequest{PaymentId: pid})
	return r.GetPayment(), err
}

// waitState polls a payment until it reaches want, running recovery passes
// meanwhile if recover is set.
func (sv *Services) waitState(ctx context.Context, pid string, want paymentsv1.PaymentState, runRecovery bool) (*paymentsv1.Payment, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		p, err := sv.getPayment(ctx, pid)
		if err != nil {
			return nil, err
		}
		if p.GetState() == want {
			return p, nil
		}
		if time.Now().After(deadline) {
			return p, fmt.Errorf("payment %s is %s after 30s, want %s", pid, p.GetState(), want)
		}
		if runRecovery {
			if _, err := sv.PaymentsSvc.RecoverStale(ctx); err != nil {
				return p, fmt.Errorf("recovery: %w", err)
			}
		}
		if !sleepCtx(ctx, 200*time.Millisecond) {
			return p, ctx.Err()
		}
	}
}

func transferReq(key string, cid uuid.UUID, from, to string, amount int64) *paymentsv1.CreateInternalTransferRequest {
	return &paymentsv1.CreateInternalTransferRequest{IdempotencyKey: key, CustomerId: cid.String(), DebtorAccountId: from,
		Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: to},
		AmountMinor: amount, Currency: currency}
}

// checkOnePosting is the transfer scenario's ledger check: one transfer
// posted from the debtor, for the amount.
func checkOnePosting(s *sc, postings int, posted, want int64) {
	s.check("one ledger posting from the debtor", "I3", postings == 1, "%d postings", postings)
	s.check("the debtor moved by the amount once", "I2", posted == want, "posted %d, want %d", posted, want)
}

func scenarioTransferRetries(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund, amount, copies = 1_000_00, 100_00, 8
	cid, from, err := sv.verifiedCustomer(ctx, "", fund)
	if err != nil {
		return nil, "", err
	}
	_, to, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return nil, "", err
	}
	key := sv.prefix + "-xfer-" + cid.String()[:8]
	req := transferReq(key, cid, from, to, amount)
	type answer struct {
		r     *paymentsv1.CreateInternalTransferResponse
		tries int
		err   error
	}
	answers := make([]answer, copies)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, n, err := call(ctx, func() (*paymentsv1.CreateInternalTransferResponse, error) {
				return sv.pay["api"].CreateInternalTransfer(asCustomerAPI(ctx, cid.String()), proto.Clone(req).(*paymentsv1.CreateInternalTransferRequest))
			})
			answers[i] = answer{r, n, err}
		}()
	}
	close(start)
	wg.Wait()
	fresh, retried := 0, 0
	var first *paymentsv1.Payment
	identical := true
	for _, a := range answers {
		if !s.check("every copy answered", "", a.err == nil, "%v", a.err) {
			continue
		}
		retried += a.tries - 1
		if !a.r.GetReplayed() {
			fresh++
		}
		if first == nil {
			first = a.r.GetPayment()
		} else if !proto.Equal(first, a.r.GetPayment()) {
			identical = false
		}
	}
	s.check(fmt.Sprintf("%d concurrent copies of one request: one fresh answer, the rest replays (%d in-progress retries)", copies, retried), "I3", fresh == 1, "%d fresh answers", fresh)
	s.check("every answer is the same payment, identical", "I4", identical && first != nil, "")
	s.check("the payment settled", "", first.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, "%s", first.GetState())
	_, err = sv.pay["api"].CreateInternalTransfer(asCustomerAPI(ctx, cid.String()), transferReq(key, cid, from, to, amount+1))
	s.check("the key with a different body is refused IDEMPOTENCY_KEY_REUSED", "I4", paymentserr.Reason(err) == "IDEMPOTENCY_KEY_REUSED", "%v", err)
	postings, err := sv.ledgerCount(ctx, "posted", from, "debit")
	if err != nil {
		return nil, "", err
	}
	posted, _, err := sv.balances(ctx, from)
	if err != nil {
		return nil, "", err
	}
	checkOnePosting(s, postings, posted, fund-amount)

	// Control: a client without idempotency, sending each concurrent copy
	// under a fresh key.
	ccid, cfrom, err := sv.verifiedCustomer(ctx, "", fund)
	if err != nil {
		return nil, "", err
	}
	var cwg sync.WaitGroup
	for i := range 4 {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			_, _, _ = call(ctx, func() (*paymentsv1.CreateInternalTransferResponse, error) {
				return sv.pay["api"].CreateInternalTransfer(asCustomerAPI(ctx, ccid.String()),
					transferReq(fmt.Sprintf("%s-nokey-%d", key, i), ccid, cfrom, to, amount))
			})
		}()
	}
	cwg.Wait()
	cpostings, err := sv.ledgerCount(ctx, "posted", cfrom, "debit")
	if err != nil {
		return nil, "", err
	}
	cposted, _, err := sv.balances(ctx, cfrom)
	if err != nil {
		return nil, "", err
	}
	return control("the one-posting check over 4 concurrent copies sent each with a fresh key", func(c *sc) {
		checkOnePosting(c, cpostings, cposted, fund-amount)
	}), "", nil
}

// payer is a verified, funded customer with a screened payee.
type payer struct {
	cid         uuid.UUID
	acct, payee string
}

func (sv *Services) newPayer(ctx context.Context, fund int64) (payer, error) {
	cid, acct, err := sv.verifiedCustomer(ctx, "", fund)
	if err != nil {
		return payer{}, err
	}
	py, err := sv.payee(ctx, cid)
	return payer{cid: cid, acct: acct, payee: py.String()}, err
}

func (sv *Services) outbound(ctx context.Context, p payer, key string, amount int64) (*paymentsv1.CreateOutboundPaymentResponse, error) {
	return sv.pay["api"].CreateOutboundPayment(asCustomerAPI(ctx, p.cid.String()), &paymentsv1.CreateOutboundPaymentRequest{
		IdempotencyKey: key, CustomerId: p.cid.String(), DebtorAccountId: p.acct, PayeeId: p.payee, AmountMinor: amount,
		Currency: currency, Reference: "prove gate"})
}

func (sv *Services) rule(r rail.Rule) error {
	r.Participant, r.Remaining = mizanBIC, 1
	_, err := sv.Rail.AddRule(r)
	return err
}

func (sv *Services) railRecords(uetr string) (int, rail.State) {
	n, st := 0, rail.State("")
	for _, x := range sv.Rail.Transfers() {
		if x.UETR == uetr {
			n++
			st = x.State
		}
	}
	return n, st
}

func (sv *Services) position() int64 { return sv.Rail.Position()["MIZNAEA0"]["AED"] }

// settledOnce is what an outbound payment that settled once leaves: one
// hold and one settlement against the debtor, no void, the debtor down by
// the amount with nothing pending, and the rail's one record of it.
type settledObs struct {
	holds, settles, voids int
	posted, pending       int64
	railRecords           int
	railState             rail.State
	positionMoved         int64
}

func (sv *Services) observeSettled(ctx context.Context, acct, uetr string, pos0 int64) (settledObs, error) {
	var o settledObs
	var err error
	if o.holds, err = sv.ledgerCount(ctx, "pending", acct, "debit"); err != nil {
		return o, err
	}
	if o.settles, err = sv.ledgerCount(ctx, "post_pending", acct, "debit"); err != nil {
		return o, err
	}
	var voids int
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT count(*) FROM ledger.transactions r JOIN ledger.transactions p ON p.id = r.pending_id
		WHERE r.kind = 'void_pending' AND EXISTS (SELECT 1 FROM ledger.entries e WHERE e.transaction_id = p.id AND e.account_id = $1::uuid)`, acct).Scan(&voids); err != nil {
		return o, err
	}
	o.voids = voids
	if o.posted, o.pending, err = sv.balances(ctx, acct); err != nil {
		return o, err
	}
	o.railRecords, o.railState = sv.railRecords(uetr)
	o.positionMoved = sv.position() - pos0
	return o, nil
}

func checkSettledOnce(s *sc, o settledObs, fund, amount int64) {
	s.check("one hold against the debtor", "I3", o.holds == 1, "%d holds", o.holds)
	s.check("settled once, never voided", "I5", o.settles == 1 && o.voids == 0, "%d settlements, %d voids", o.settles, o.voids)
	s.check("debtor down by the amount once, nothing pending", "I2", o.posted == fund-amount && o.pending == 0,
		"posted %d pending %d, want %d and 0", o.posted, o.pending, fund-amount)
	s.check("the rail holds one settled transfer for the UETR", "", o.railRecords == 1 && o.railState == rail.StateSettled, "%d records, %s", o.railRecords, o.railState)
	s.check("Mizan's rail position moved by the amount once", "", o.positionMoved == -amount, "moved %d", o.positionMoved)
}

func scenarioRailTimeout(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund, amount = 1_000_00, 300_00
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return nil, "", err
	}
	pos0 := sv.position()
	if err := sv.rule(rail.Rule{Mode: rail.ModeTimeout}); err != nil {
		return nil, "", err
	}
	key := sv.prefix + "-out-timeout"
	r, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) { return sv.outbound(ctx, p, key, amount) })
	if err != nil {
		return nil, "", fmt.Errorf("outbound: %w", err)
	}
	pay := r.GetPayment()
	s.check("the rail did not answer: payment UNKNOWN", "", pay.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN, "%s", pay.GetState())
	// The rail settled it silently; the payment does not know.
	deadline := time.Now().Add(10 * time.Second)
	for _, st := sv.railRecords(pay.GetUetr()); st != rail.StateSettled && time.Now().Before(deadline); _, st = sv.railRecords(pay.GetUetr()) {
		sleepCtx(ctx, 50*time.Millisecond)
	}
	posted, pending, err := sv.balances(ctx, p.acct)
	if err != nil {
		return nil, "", err
	}
	s.check("while unknown, the hold is kept: nothing released, nothing posted", "I5", posted == fund && pending == amount, "posted %d pending %d", posted, pending)
	// Recovery after the lease: resubmits the same UETR; the rail answers
	// with its record, and the ACSC settles the payment.
	sleepCtx(ctx, gateLease+200*time.Millisecond)
	done, err := sv.waitState(ctx, pay.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, true)
	s.check("recovery settles it", "", err == nil, "%v", err)
	if err == nil {
		s.check("settled on the rail's ACSC", "", done.GetRailStatus() == paymentsv1.RailStatus_RAIL_STATUS_ACSC, "%s", done.GetRailStatus())
	}
	o, err := sv.observeSettled(ctx, p.acct, pay.GetUetr(), pos0)
	if err != nil {
		return nil, "", err
	}
	checkSettledOnce(s, o, fund, amount)
	// A client retry now is a replay of the same payment.
	rr, err := sv.outbound(ctx, p, key, amount)
	s.check("a retry is answered as a replay of the same payment", "I4", err == nil && rr.GetReplayed() && rr.GetPayment().GetId() == pay.GetId(), "%v %v", rr, err)

	// Control: the client resends the payment under a fresh key (no
	// idempotency): the debtor is charged twice.
	r2, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) {
		return sv.outbound(ctx, p, key+"-fresh", amount)
	})
	if err != nil {
		return nil, "", fmt.Errorf("control outbound: %w", err)
	}
	if _, err := sv.waitState(ctx, r2.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, true); err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	co, err := sv.observeSettled(ctx, p.acct, pay.GetUetr(), pos0)
	if err != nil {
		return nil, "", err
	}
	return control("the settled-once check after the same payment was resent under a fresh key", func(c *sc) { checkSettledOnce(c, co, fund, amount) }), "", nil
}

func scenarioRailDuplicate(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund, amount = 500_00, 100_00
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return nil, "", err
	}
	pos0 := sv.position()
	if err := sv.rule(rail.Rule{Mode: rail.ModeDuplicate}); err != nil {
		return nil, "", err
	}
	r, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) {
		return sv.outbound(ctx, p, sv.prefix+"-out-dup", amount)
	})
	if err != nil {
		return nil, "", fmt.Errorf("outbound: %w", err)
	}
	pay, err := sv.waitState(ctx, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false)
	s.check("settled", "", err == nil, "%v", err)
	sleepCtx(ctx, 500*time.Millisecond) // let the second pacs.002 land
	var events int
	if err := sv.PaymentsAuditor.QueryRow(ctx, `SELECT count(*) FROM payments.payment_events
		WHERE payment_id = $1::uuid AND rail_status::text = 'ACSC' AND from_state IS DISTINCT FROM to_state`, pay.GetId()).Scan(&events); err != nil {
		s.check("ACSC applied once (payments events)", "", false, "query: %v", err)
	} else {
		s.check("ACSC applied once (payments events)", "", events == 1, "%d state changes on ACSC", events)
	}
	o, err := sv.observeSettled(ctx, p.acct, pay.GetUetr(), pos0)
	if err != nil {
		return nil, "", err
	}
	checkSettledOnce(s, o, fund, amount)
	return nil, "", nil
}

func scenarioCrashAfterHold(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund, amount = 1_000_00, 100_00
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return nil, "", err
	}
	pos0 := sv.position()
	key := sv.prefix + "-out-crash"
	sv.holdCrash.armed.Store(true)
	_, err = sv.outbound(ctx, p, key, amount)
	s.check("the call after the lost hold answer fails UNAVAILABLE", "", status.Code(err) == codes.Unavailable && sv.holdCrash.crashed.Load() == 1,
		"%v (crashes %d)", err, sv.holdCrash.crashed.Load())
	_, pending, err := sv.balances(ctx, p.acct)
	if err != nil {
		return nil, "", err
	}
	s.check("the ledger made the hold the payment never recorded", "", pending == amount, "pending %d", pending)
	// The client retries with the same key once the lease has passed.
	sleepCtx(ctx, gateLease+200*time.Millisecond)
	r, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) { return sv.outbound(ctx, p, key, amount) })
	if err != nil {
		return nil, "", fmt.Errorf("retry: %w", err)
	}
	pay, err := sv.waitState(ctx, r.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false)
	s.check("the retry finishes the payment", "", err == nil, "%v", err)
	o, err := sv.observeSettled(ctx, p.acct, pay.GetUetr(), pos0)
	if err != nil {
		return nil, "", err
	}
	checkSettledOnce(s, o, fund, amount)

	// Control: the same crash, but the client retries under a fresh key.
	cp, err := sv.newPayer(ctx, fund)
	if err != nil {
		return nil, "", err
	}
	cpos := sv.position()
	sv.holdCrash.armed.Store(true)
	_, _ = sv.outbound(ctx, cp, key+"-c1", amount)
	cr, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) {
		return sv.outbound(ctx, cp, key+"-c2", amount)
	})
	if err != nil {
		return nil, "", fmt.Errorf("control retry: %w", err)
	}
	cpay, err := sv.waitState(ctx, cr.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false)
	if err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	co, err := sv.observeSettled(ctx, cp.acct, cpay.GetUetr(), cpos)
	if err != nil {
		return nil, "", err
	}
	return control("the one-hold check after the same crash, retried under a fresh key", func(c *sc) { checkSettledOnce(c, co, fund, amount) }), "", nil
}
