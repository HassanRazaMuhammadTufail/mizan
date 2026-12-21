package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
)

// testStepUpCode is the mocked step-up's one accepted answer in tests.
const testStepUpCode = "424242"

// recordedDecision is a payment's row in payments.fraud_decisions.
type recordedDecision struct {
	outcome, version, stepUpFor, reasons string
	codes                                []string
	escalated                            bool
}

// decision reads a payment's recorded fraud decision; found is false if
// there is none.
func (e *env) decision(t *testing.T, pid string) (recordedDecision, bool) {
	t.Helper()
	var d recordedDecision
	err := e.pdb.Super.QueryRow(context.Background(), `SELECT outcome, reason_codes, escalated, config_version,
		coalesce(step_up_payment_id::text, ''), reasons::text FROM payments.fraud_decisions WHERE payment_id = $1`, pid).
		Scan(&d.outcome, &d.codes, &d.escalated, &d.version, &d.stepUpFor, &d.reasons)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return d, true
}

// rejectedFor checks that the refused payment is rejected with reason and
// that the ledger has nothing under its key.
func (e *env) rejectedFor(t *testing.T, pid, reason string) {
	t.Helper()
	g := e.get(t, pid)
	if g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED || g.GetRejectReason() != reason {
		t.Fatalf("payment %s is %s (%s), want rejected (%s)", pid, g.GetState(), g.GetRejectReason(), reason)
	}
	if e.postings(t, pid) != 0 || e.ledgerTxns(t, pid, "hold") != 0 {
		t.Fatalf("payment %s refused by the fraud rules reached the ledger", pid)
	}
}

func withStepUp(req *paymentsv1.CreateInternalTransferRequest, pid, challenge, code string) *paymentsv1.CreateInternalTransferRequest {
	req.StepUp = &paymentsv1.StepUpConfirmation{PaymentId: pid, ChallengeId: challenge, Response: code}
	return req
}

// failingDecider is fraud rules that answer only with err.
type failingDecider struct{ err error }

func (f failingDecider) Decide(context.Context, fraud.PaymentContext) (fraud.Decision, error) {
	return fraud.Decision{}, f.err
}

func TestFraudRulesOnTransfers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	e := newEnv(t)
	version := fraud.DefaultConfig().Version()
	_, other := e.customer(t, true, 0)

	t.Run("allow: an ordinary transfer is decided, recorded and posted", func(t *testing.T) {
		cid, acct := e.customer(t, true, 1000_00)
		r, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-allow", cid, acct, other, 100_00))
		if err != nil {
			t.Fatal(err)
		}
		d, ok := e.decision(t, r.GetPayment().GetId())
		if !ok || d.outcome != "allow" || len(d.codes) != 0 || d.version != version || d.escalated || d.stepUpFor != "" {
			t.Fatalf("decision %+v %v", d, ok)
		}
		if e.postings(t, r.GetPayment().GetId()) != 1 {
			t.Fatal("not posted")
		}
	})

	t.Run("velocity: the eighth payment in an hour is held for review, nothing posted, replayed", func(t *testing.T) {
		cid, acct := e.customer(t, true, 1000_00)
		for i := 1; i <= 7; i++ {
			if _, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq(fmt.Sprintf("fr-vel-%d", i), cid, acct, other, 10_00)); err != nil {
				t.Fatalf("payment %d: %v", i, err)
			}
		}
		_, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-vel-8", cid, acct, other, 10_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_REVIEW)
		pid := paymentID(err)
		e.rejectedFor(t, pid, "fraud_review")
		if md := paymentserr.Info(err).GetMetadata(); len(md) != 1 {
			t.Fatalf("a review refusal tells more than the payment: %v", md)
		}
		if d, _ := e.decision(t, pid); d.outcome != "review" || strings.Join(d.codes, ",") != fraud.CodeVelocityReview {
			t.Fatalf("decision %+v", d)
		}
		if got := e.balance(t, acct); got != 1000_00-7*10_00 {
			t.Fatalf("balance %d", got)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-vel-8", cid, acct, other, 10_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_REVIEW)
		if paymentID(err) != pid {
			t.Fatal("the replay names another payment")
		}
	})

	t.Run("step-up: required, then passed once with the mocked code, replayed, never reused", func(t *testing.T) {
		cid, acct := e.customer(t, true, 10_000_00)
		for i := 1; i <= 4; i++ {
			if _, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq(fmt.Sprintf("fr-su-pre-%d", i), cid, acct, other, 1000_00)); err != nil {
				t.Fatalf("payment %d: %v", i, err)
			}
		}
		// The fifth in the hour, 5,000 AED in all: step-up.
		_, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-su-1", cid, acct, other, 1000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_REQUIRED)
		refused := paymentID(err)
		challenge := paymentserr.Info(err).GetMetadata()["challenge_id"]
		if challenge == "" {
			t.Fatal("no challenge")
		}
		e.rejectedFor(t, refused, "fraud_step_up_required")
		if d, _ := e.decision(t, refused); d.outcome != "step_up" || strings.Join(d.codes, ",") != fraud.CodeVelocityStepUp {
			t.Fatalf("decision %+v", d)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-su-1", cid, acct, other, 1000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_REQUIRED)
		if paymentID(err) != refused || paymentserr.Info(err).GetMetadata()["challenge_id"] != challenge {
			t.Fatal("the replay differs")
		}

		// Answers that do not fit: each is refused, nothing posted.
		for _, c := range []struct {
			name string
			ctx  context.Context
			req  *paymentsv1.CreateInternalTransferRequest
		}{
			{"wrong code", asCustomer(cid), withStepUp(transferReq("fr-su-bad-code", cid, acct, other, 1000_00), refused, challenge, "000000")},
			{"wrong challenge", asCustomer(cid), withStepUp(transferReq("fr-su-bad-ch", cid, acct, other, 1000_00), refused, "abc123", testStepUpCode)},
			{"other amount", asCustomer(cid), withStepUp(transferReq("fr-su-bad-amt", cid, acct, other, 999_00), refused, challenge, testStepUpCode)},
			{"other API client", callAs(API, actorOf(cid), "partner-app"), withStepUp(transferReq("fr-su-bad-cl", cid, acct, other, 1000_00), refused, challenge, testStepUpCode)},
			{"no such payment", asCustomer(cid), withStepUp(transferReq("fr-su-bad-pay", cid, acct, other, 1000_00), uuid.NewString(), challenge, testStepUpCode)},
		} {
			_, err := e.client.CreateInternalTransfer(c.ctx, c.req)
			wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_INVALID)
			e.rejectedFor(t, paymentID(err), "fraud_step_up_invalid")
		}

		r, err := e.client.CreateInternalTransfer(asCustomer(cid),
			withStepUp(transferReq("fr-su-2", cid, acct, other, 1000_00), refused, challenge, testStepUpCode))
		if err != nil {
			t.Fatal(err)
		}
		pid := r.GetPayment().GetId()
		d, _ := e.decision(t, pid)
		if d.outcome != "allow" || d.stepUpFor != refused || strings.Join(d.codes, ",") != fraud.CodeVelocityStepUp ||
			!strings.Contains(d.reasons, `"satisfied": true`) || e.postings(t, pid) != 1 {
			t.Fatalf("decision %+v", d)
		}
		again, err := e.client.CreateInternalTransfer(asCustomer(cid),
			withStepUp(transferReq("fr-su-2", cid, acct, other, 1000_00), refused, challenge, testStepUpCode))
		if err != nil || !again.GetReplayed() || again.GetPayment().GetId() != pid {
			t.Fatalf("replay %v %v", again, err)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(cid),
			withStepUp(transferReq("fr-su-3", cid, acct, other, 1000_00), refused, challenge, testStepUpCode))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_INVALID)
		if n := e.transfersFrom(t, acct); n != 5 {
			t.Fatalf("%d transfers posted, want 5", n)
		}
	})

	t.Run("a passed step-up never clears a review", func(t *testing.T) {
		e.useFraudRules(t, func(c *fraud.Config) {
			c.Velocity.StepUpCount, c.Velocity.StepUpTotal, c.Velocity.ReviewCount = 2, 1000_00, 3
		})
		cid, acct := e.customer(t, true, 10_000_00)
		if _, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-esc-1", cid, acct, other, 100_00)); err != nil {
			t.Fatal(err)
		}
		_, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-esc-2", cid, acct, other, 1000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_REQUIRED)
		refused, challenge := paymentID(err), paymentserr.Info(err).GetMetadata()["challenge_id"]
		// A small one in between (two payments, 110 AED: no step-up) makes the
		// retry the third in the hour: review, which the step-up cannot clear.
		if _, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-esc-3", cid, acct, other, 10_00)); err != nil {
			t.Fatal(err)
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(cid),
			withStepUp(transferReq("fr-esc-4", cid, acct, other, 1000_00), refused, challenge, testStepUpCode))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_REVIEW)
		pid := paymentID(err)
		e.rejectedFor(t, pid, "fraud_review")
		if d, _ := e.decision(t, pid); d.outcome != "review" || d.stepUpFor != refused {
			t.Fatalf("decision %+v", d)
		}
	})

	t.Run("fail closed: rules that do not answer leave the payment for a retry, rules that cannot judge refuse", func(t *testing.T) {
		cid, acct := e.customer(t, true, 1000_00)
		e.useFraud(t, failingDecider{err: fmt.Errorf("fraud: history: %w", context.DeadlineExceeded)})
		_, err := e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-fail-1", cid, acct, other, 10_00))
		wantReason(t, err, codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE)
		if st, _ := e.keyState(t, "fr-fail-1"); st != "in_progress" || e.transfersFrom(t, acct) != 0 {
			t.Fatalf("key %s, %d transfers", st, e.transfersFrom(t, acct))
		}
		// The rules answer again: recovery finishes the payment, once.
		e.fraud.cur.Store(nil)
		if e.recoverNow(t) < 1 || e.transfersFrom(t, acct) != 1 {
			t.Fatalf("not finished by recovery: %d transfers", e.transfersFrom(t, acct))
		}

		e.useFraud(t, failingDecider{err: fraud.ErrHistoryTooLarge})
		_, err = e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-fail-2", cid, acct, other, 10_00))
		wantReason(t, err, codes.Internal, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_CHECK_FAILED)
		pid := paymentID(err)
		e.rejectedFor(t, pid, "fraud_check_failed")
		if _, ok := e.decision(t, pid); ok {
			t.Fatal("a decision was recorded for rules that made none")
		}
		_, err = e.client.CreateInternalTransfer(asCustomer(cid), transferReq("fr-fail-2", cid, acct, other, 10_00))
		wantReason(t, err, codes.Internal, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_CHECK_FAILED)
		if e.transfersFrom(t, acct) != 1 {
			t.Fatal("posted after the rules failed")
		}
	})

	t.Run("no personal data in the logs or the decisions", func(t *testing.T) {
		noPersonalData(t, e)
	})
}

// noPersonalData searches the captured logs and every recorded fraud
// decision for names, IBANs, the payer's references, the step-up code and
// (in the decisions) customer, account and payee ids.
func noPersonalData(t *testing.T, e *env) {
	t.Helper()
	ctx := context.Background()
	logs := e.logs.String()
	if !strings.Contains(logs, `"msg":"fraud decision"`) || !strings.Contains(logs, "FRAUD_") {
		t.Fatal("fraud decisions not logged")
	}
	strs := func(pool interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}, sql string) []string {
		rows, err := pool.Query(ctx, sql)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	names := strs(e.cdb.Super, `SELECT full_name FROM customers.customers`)
	ibans := strs(e.cdb.Super, `SELECT iban FROM customers.customer_accounts`)
	ibans = append(ibans, strs(e.pdb.Super, `SELECT iban FROM payments.payees`)...)
	secrets := append(append(names, ibans...), payeeName, "Payeename", outRef, "Mariam", "Testcustomer", testStepUpCode)
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			t.Fatalf("the logs contain %q", s)
		}
	}
	decisions := strings.Join(strs(e.pdb.Super, `SELECT reasons::text || array_to_string(reason_codes, ',') FROM payments.fraud_decisions`), "\n")
	if decisions == "" {
		t.Fatal("no decisions recorded")
	}
	ids := strs(e.pdb.Super, `SELECT customer_id::text FROM payments.payments WHERE customer_id IS NOT NULL
		UNION SELECT debtor_account_id::text FROM payments.payments WHERE debtor_account_id IS NOT NULL
		UNION SELECT creditor_account_id::text FROM payments.payments WHERE creditor_account_id IS NOT NULL
		UNION SELECT id::text FROM payments.payees`)
	for _, s := range append(secrets, ids...) {
		if strings.Contains(decisions, s) {
			t.Fatalf("a recorded decision contains %q", s)
		}
	}
}

func TestFraudRulesOnOutboundPayments(t *testing.T) {
	e := newOutboundEnv(t)
	payer := func(t *testing.T, fund int64) (uuid.UUID, uuid.UUID) {
		t.Helper()
		return e.customer(t, true, fund)
	}
	screened := sqlcgen.PaymentsScreeningStatusClear
	sent := func(t *testing.T, cid uuid.UUID, req *paymentsv1.CreateOutboundPaymentRequest) string {
		t.Helper()
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), req)
		if err != nil {
			t.Fatal(err)
		}
		if s := r.GetPayment().GetState(); s != paymentsv1.PaymentState_PAYMENT_STATE_SENT && s != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
			t.Fatalf("answered %s", s)
		}
		return r.GetPayment().GetId()
	}
	notSent := func(t *testing.T, pid, reason string) {
		t.Helper()
		e.rejectedFor(t, pid, reason)
		if n, _ := e.railRecord(t, e.get(t, pid).GetUetr()); n != 0 {
			t.Fatal("a payment refused by the fraud rules reached the rail")
		}
	}

	t.Run("new-payee 24h cap: past 10,000 AED to new payees is blocked, nothing held or sent", func(t *testing.T) {
		// The cap alone: the step-up rules for new payees off.
		e.useFraudRules(t, func(c *fraud.Config) { c.NewPayeeAmount.Enabled, c.CoolingOffFirst.Enabled = false, false })
		cid, acct := payer(t, 30_000_00)
		a, b := e.payee(t, cid, screened), e.payee(t, cid, screened)
		sent(t, cid, outReq("fr-cap-1", cid, acct, a, 6000_00))
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("fr-cap-2", cid, acct, b, 5000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_BLOCKED)
		if md := paymentserr.Info(err).GetMetadata(); len(md) != 1 {
			t.Fatalf("a block tells more than the payment: %v", md)
		}
		pid := paymentID(err)
		notSent(t, pid, "fraud_blocked")
		if d, _ := e.decision(t, pid); d.outcome != "block" || strings.Join(d.codes, ",") != fraud.CodeNewPayeeCap {
			t.Fatalf("decision %+v", d)
		}
		// Up to the cap is allowed; one fil more, to a third new payee, is not.
		sent(t, cid, outReq("fr-cap-3", cid, acct, b, 4000_00))
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("fr-cap-4", cid, acct, e.payee(t, cid, screened), 1))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_BLOCKED)
		// 10,000 AED left the account (held or settled), no more.
		if posted, pending := e.balances(t, acct); posted-pending != 30_000_00-10_000_00 {
			t.Fatalf("posted %d pending %d", posted, pending)
		}
	})

	t.Run("default rules: a large first payment to a payee added moments ago escalates to review", func(t *testing.T) {
		cid, acct := payer(t, 10_000_00)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("fr-esc-1", cid, acct, e.payee(t, cid, screened), 3000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_REVIEW)
		pid := paymentID(err)
		notSent(t, pid, "fraud_review")
		d, _ := e.decision(t, pid)
		if d.outcome != "review" || !d.escalated ||
			strings.Join(d.codes, ",") != fraud.CodeNewPayeeAmount+","+fraud.CodeCoolingOffFirst {
			t.Fatalf("decision %+v", d)
		}
		// A small first payment is allowed.
		sent(t, cid, outReq("fr-esc-2", cid, acct, e.payee(t, cid, screened), 500_00))
	})

	t.Run("step-up on an outbound payment: bound to the payee, passed, then the payee is no longer new to the rules", func(t *testing.T) {
		e.useFraudRules(t, func(c *fraud.Config) { c.CoolingOffFirst.Enabled = false })
		cid, acct := payer(t, 20_000_00)
		payee, another := e.payee(t, cid, screened), e.payee(t, cid, screened)
		_, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("fr-osu-1", cid, acct, payee, 3000_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_REQUIRED)
		refused, challenge := paymentID(err), paymentserr.Info(err).GetMetadata()["challenge_id"]
		notSent(t, refused, "fraud_step_up_required")
		su := &paymentsv1.StepUpConfirmation{PaymentId: refused, ChallengeId: challenge, Response: testStepUpCode}

		wrong := outReq("fr-osu-2", cid, acct, another, 3000_00)
		wrong.StepUp = su
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), wrong)
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_INVALID)
		notSent(t, paymentID(err), "fraud_step_up_invalid")

		ok := outReq("fr-osu-3", cid, acct, payee, 3000_00)
		ok.StepUp = su
		pid := sent(t, cid, ok)
		if d, _ := e.decision(t, pid); d.outcome != "allow" || d.stepUpFor != refused || d.codes[0] != fraud.CodeNewPayeeAmount {
			t.Fatalf("decision %+v", d)
		}
		r, err := e.client.CreateOutboundPayment(asCustomer(cid), ok)
		if err != nil || !r.GetReplayed() || r.GetPayment().GetId() != pid {
			t.Fatalf("replay %v %v", r, err)
		}
		// Paid once: the next 3,000 AED to it is not a first payment.
		next := sent(t, cid, outReq("fr-osu-4", cid, acct, payee, 3000_00))
		if d, _ := e.decision(t, next); d.outcome != "allow" || len(d.codes) != 0 {
			t.Fatalf("decision %+v", d)
		}
	})

	t.Run("no personal data in the logs or the decisions", func(t *testing.T) {
		noPersonalData(t, e)
	})
}
