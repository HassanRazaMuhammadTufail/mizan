package prove

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	payledger "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	paymentssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	paymentsstore "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// The two phase 3 race scenarios of ADR-008: the daily limit under
// concurrent payments, and KYC expiring while a payment waits.

// PostTransfer loses the answer to one posting after the ledger made it.
func (c *crashingLedger) PostTransfer(ctx context.Context, actor string, t payledger.Transfer) (uuid.UUID, error) {
	id, err := c.Ledger.PostTransfer(ctx, actor, t)
	if err == nil && c.postArmed.CompareAndSwap(true, false) {
		return uuid.Nil, status.Error(codes.Unavailable, "prove: answer lost after the ledger posted")
	}
	return id, err
}

// paymentsVariant runs a second payments service on the same database,
// ledger, customers service and rail, with edit applied to what it is built
// from, and returns it with a client that calls it as api. The rail's
// answers still go to the main service, which shares the database.
func (sv *Services) paymentsVariant(ctx context.Context, edit func(*paymentssvc.Deps)) (*paymentssvc.Service, paymentsv1.PaymentServiceClient, error) {
	d := sv.payDeps
	edit(&d)
	svc, err := paymentssvc.New(d)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := mtls.ServerConfig(sv.emb.certs["payments"])
	if err != nil {
		return nil, nil, err
	}
	srv := paymentssvc.NewGRPCServer(svc, paymentssvc.ServerOptions{Credentials: credentials.NewTLS(cfg),
		Policy: paymentssvc.PaymentsPolicy(), Caller: paymentssvc.CertService, Logger: d.Logger})
	addr, err := sv.emb.serve(ctx, func(ln net.Listener) error { return srv.Serve(ln) }, func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(c)
	})
	if err != nil {
		return nil, nil, err
	}
	cc, err := sv.emb.dialTLS(addr, "api", grpc.WithUnaryInterceptor(sv.idp.KongInterceptor(customerIssuer)))
	if err != nil {
		return nil, nil, err
	}
	return svc, paymentsv1.NewPaymentServiceClient(cc), nil
}

// ---------------------------------------------------------------------------
// The daily limit
// ---------------------------------------------------------------------------

const (
	raceLimit  = 1_000_00
	raceFund   = 20_000_00
	raceCopies = 24
)

// limitedPayer is a funded payer whose daily limit staff lowered to
// raceLimit, by the maker-checker change a bank would use.
func (sv *Services) limitedPayer(ctx context.Context, fund int64) (payer, error) {
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return p, err
	}
	c, cx := sv.cctx(ctx, "console", staffMaker)
	r, err := c.RequestCustomerChange(cx, &customersv1.RequestCustomerChangeRequest{IdempotencyKey: "daily-" + p.cid.String(),
		CustomerId: p.cid.String(), ReasonCode: "prove_daily_limit",
		Change: &customersv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{
			Kind: customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW, Currency: currency, AmountMinor: raceLimit}}})
	if err != nil {
		return p, fmt.Errorf("request the daily limit: %w", err)
	}
	c, cx = sv.cctx(ctx, "console", staffChecker)
	if _, err := c.ApproveCustomerChange(cx, &customersv1.ApproveCustomerChangeRequest{ChangeId: r.GetChange().GetId()}); err != nil {
		return p, fmt.Errorf("approve the daily limit: %w", err)
	}
	return p, nil
}

// payVia sends one payment through client, internal to creditor or, with
// creditor "", outbound to the payer's payee, retrying while it is told to.
func (sv *Services) payVia(ctx context.Context, client paymentsv1.PaymentServiceClient, p payer, key, creditor string, amount int64) (*paymentsv1.Payment, error) {
	if creditor != "" {
		r, _, err := call(ctx, func() (*paymentsv1.CreateInternalTransferResponse, error) {
			return client.CreateInternalTransfer(sv.asCustomerAPI(ctx, p.cid), transferReq(key, p.cid, p.acct, creditor, amount))
		})
		return r.GetPayment(), err
	}
	r, _, err := call(ctx, func() (*paymentsv1.CreateOutboundPaymentResponse, error) {
		return client.CreateOutboundPayment(sv.asCustomerAPI(ctx, p.cid), &paymentsv1.CreateOutboundPaymentRequest{
			IdempotencyKey: key, CustomerId: p.cid.String(), DebtorAccountId: p.acct, PayeeId: p.payee, AmountMinor: amount,
			Currency: currency, Reference: "prove gate"})
	})
	return r.GetPayment(), err
}

// isDailyRefusal reports whether err is the daily limit's refusal.
func isDailyRefusal(err error) bool {
	return paymentserr.Reason(err) == "LIMIT_EXCEEDED" && paymentserr.Info(err).GetMetadata()["limit"] == "daily_outflow"
}

// limitRaceObs is what a burst of payments against one daily limit left.
type limitRaceObs struct {
	sent, internalOK, outboundOK, refused int
	accepted                              int64 // the sum of the accepted payments
	smallestRefused                       int64
	wrongAnswers                          []string // neither accepted nor the daily limit's refusal
	// perDay is what counts towards the limit, by the business date the
	// database approved it for.
	perDay map[string]int64
	// moved is how much the debtor's posted balance fell; pending is what is
	// still held.
	moved, pending                 int64
	refusedOther, refusedTxns      int // refused payments not rejected for the daily limit; ledger transactions naming one
	refusedAtRail, unsettledAccept int
}

func (sv *Services) limitRace(ctx context.Context, client paymentsv1.PaymentServiceClient, creditor, name string) (limitRaceObs, error) {
	o := limitRaceObs{sent: raceCopies, smallestRefused: math.MaxInt64, perDay: map[string]int64{}}
	p, err := sv.limitedPayer(ctx, raceFund)
	if err != nil {
		return o, err
	}
	type answer struct {
		p   *paymentsv1.Payment
		err error
	}
	answers := make([]answer, raceCopies)
	// 90 to 160 dirhams each, 3,000 in all: each fits 1,000 alone.
	amountOf := func(i int) int64 { return int64(90_00 + 10_00*(i/2%8)) }
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range raceCopies {
		to := creditor
		if i%2 == 1 {
			to = ""
		}
		wg.Go(func() {
			<-start
			answers[i].p, answers[i].err = sv.payVia(ctx, client, p, fmt.Sprintf("%s-%s-%d", sv.prefix, name, i), to, amountOf(i))
		})
	}
	close(start)
	wg.Wait()

	var refused []string
	for i, a := range answers {
		switch {
		case a.err == nil:
			o.accepted += amountOf(i)
			if a.p.GetKind() == paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND {
				o.outboundOK++
			} else {
				o.internalOK++
			}
			if _, err := sv.waitState(ctx, a.p.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false); err != nil {
				o.unsettledAccept++
			}
		case isDailyRefusal(a.err):
			o.refused++
			o.smallestRefused = min(o.smallestRefused, amountOf(i))
			refused = append(refused, paymentserr.Info(a.err).GetMetadata()["payment_id"])
		default:
			o.wrongAnswers = append(o.wrongAnswers, a.err.Error())
		}
	}
	for _, pid := range refused {
		r, err := sv.getPayment(ctx, pid)
		if err != nil {
			return o, err
		}
		if r.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED || r.GetRejectReason() != "limit_exceeded_daily_outflow" {
			o.refusedOther++
		}
		if r.GetUetr() != "" {
			n, _ := sv.railRecords(r.GetUetr())
			o.refusedAtRail += n
		}
	}
	if err := sv.LedgerAuditor.QueryRow(ctx, `SELECT count(*) FROM ledger.transactions WHERE external_ref = ANY($1)`, refused).Scan(&o.refusedTxns); err != nil {
		return o, err
	}
	rows, err := sv.PaymentsAuditor.Query(ctx, `SELECT a.business_date::text, sum(a.amount_minor)::bigint FROM payments.payment_approvals a
		JOIN payments.payments p ON p.id = a.payment_id
		WHERE a.customer_id = $1 AND p.state NOT IN ('rejected', 'voided') GROUP BY 1`, p.cid)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var sum int64
		if err := rows.Scan(&day, &sum); err != nil {
			return o, err
		}
		o.perDay[day] = sum
	}
	if err := rows.Err(); err != nil {
		return o, err
	}
	posted, pending, err := sv.balances(ctx, p.acct)
	o.moved, o.pending = raceFund-posted, pending
	return o, err
}

// checkLimitRace is the race's check. A run that crosses midnight in Dubai
// has two days, each with its own limit.
func checkLimitRace(s *sc, o limitRaceObs) {
	over, total := "", int64(0)
	for day, sum := range o.perDay {
		total += sum
		if sum > raceLimit {
			over = fmt.Sprintf("%s: %d approved, limit %d", day, sum, raceLimit)
		}
	}
	s.check(fmt.Sprintf("%d payments at once (%d internal and %d outbound accepted, %d refused): the accepted total is within the daily limit",
		o.sent, o.internalOK, o.outboundOK, o.refused), "", over == "" && total == o.accepted, "accepted %d, limit %d. %s", o.accepted, raceLimit, over)
	s.check("the debtor moved by the accepted total, nothing pending", "I2", o.moved == o.accepted && o.pending == 0 && o.unsettledAccept == 0,
		"moved %d, accepted %d, pending %d, %d accepted not settled", o.moved, o.accepted, o.pending, o.unsettledAccept)
	s.check("every other payment was refused LIMIT_EXCEEDED, daily_outflow", "", len(o.wrongAnswers) == 0 && o.refused > 0 &&
		o.refused+o.internalOK+o.outboundOK == o.sent, "%d refused, other answers %v", o.refused, o.wrongAnswers)
	s.check("refused payments are rejected with that reason, with no hold, no posting and nothing at the rail", "I3",
		o.refusedOther == 0 && o.refusedTxns == 0 && o.refusedAtRail == 0, "%d not rejected so, %d ledger transactions, %d at the rail",
		o.refusedOther, o.refusedTxns, o.refusedAtRail)
	// Nothing gave its share back during the race, so a refused payment did
	// not fit in what is left either.
	s.check("nothing was refused that still fitted", "", len(o.perDay) > 1 || o.accepted+o.smallestRefused > raceLimit,
		"accepted %d, smallest refused %d, limit %d", o.accepted, o.smallestRefused, raceLimit)
}

// racyLimits is the negative control: a store that checks the daily limit
// itself, by reading the total and then approving, without the lock.
type racyLimits struct {
	paymentssvc.Store
	db *pgxpool.Pool
}

func (r racyLimits) Approve(ctx context.Context, id db.Identity, pid uuid.UUID, l paymentsstore.Limits) (paymentsstore.Approval, error) {
	p, err := r.GetPayment(ctx, id, pid)
	if err != nil {
		return paymentsstore.Approval{}, err
	}
	var today int64
	if err := r.db.QueryRow(ctx, `SELECT coalesce(sum(a.amount_minor), 0)::bigint FROM payments.payment_approvals a
		JOIN payments.payments p ON p.id = a.payment_id WHERE a.customer_id = $1 AND p.state NOT IN ('rejected', 'voided')
		AND a.business_date = (now() AT TIME ZONE 'Asia/Dubai')::date`, uuid.UUID(p.CustomerID.Bytes)).Scan(&today); err != nil {
		return paymentsstore.Approval{}, err
	}
	if today+p.AmountMinor > l.Daily {
		return paymentsstore.Approval{}, paymentsstore.ErrDailyLimit
	}
	sleepCtx(ctx, time.Second) // the window between the check and the write
	l.Daily, l.Monthly = math.MaxInt64/2, math.MaxInt64/2
	return r.Store.Approve(ctx, id, pid, l)
}

func scenarioDailyLimitRace(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	// The velocity rule would hold a burst of payments for review before the
	// limit is asked, so it is off here; the other fraud rules are on.
	cfg := fraud.DefaultConfig()
	cfg.Velocity.Enabled = false
	rules, err := fraud.New(cfg, paymentssvc.NewFraudHistory(sv.payStore, cfg.MaxHistory))
	if err != nil {
		return nil, "", err
	}
	_, client, err := sv.paymentsVariant(ctx, func(d *paymentssvc.Deps) { d.Fraud = rules })
	if err != nil {
		return nil, "", err
	}
	_, creditor, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return nil, "", err
	}
	o, err := sv.limitRace(ctx, client, creditor, "limit-race")
	if err != nil {
		return nil, "", err
	}
	checkLimitRace(s, o)

	// A payment in flight holds its share; when the rail rejects it the
	// share comes back.
	p, err := sv.limitedPayer(ctx, raceFund)
	if err != nil {
		return nil, "", err
	}
	if err := sv.rule(rail.Rule{Mode: rail.ModeFail, Code: "AC04"}); err != nil {
		return nil, "", err
	}
	// The rail's RJCT waits on its way to payments until it is let through.
	_, deliver := sv.railGate.close()
	defer deliver()
	key := sv.prefix + "-limit-back"
	out, err := sv.payVia(ctx, client, p, key+"-out", "", 800_00)
	if err != nil {
		return nil, "", fmt.Errorf("outbound: %w", err)
	}
	_, err = sv.payVia(ctx, client, p, key+"-1", creditor, 300_00)
	s.check("while 800 of 1,000 is in flight, 300 more is refused", "", isDailyRefusal(err), "%v", err)
	deliver()
	_, err = sv.waitState(ctx, out.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_VOIDED, false)
	s.check("the rail rejects the payment in flight: voided", "", err == nil, "%v", err)
	again, err := sv.payVia(ctx, client, p, key+"-2", creditor, 300_00)
	s.check("its share is back: the same 300 is accepted", "", err == nil && again.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, "%v", err)
	_, err = sv.payVia(ctx, client, p, key+"-1", creditor, 300_00)
	s.check("the refused request keeps its answer", "I4", isDailyRefusal(err), "%v", err)

	// So does a payment refused for lack of funds after it was approved.
	poor, err := sv.limitedPayer(ctx, 500_00)
	if err != nil {
		return nil, "", err
	}
	_, err = sv.payVia(ctx, client, poor, key+"-funds", creditor, 800_00)
	s.check("800 from a balance of 500 is refused INSUFFICIENT_FUNDS", "", paymentserr.Reason(err) == "INSUFFICIENT_FUNDS", "%v", err)
	_, err = sv.payVia(ctx, client, poor, key+"-funds2", creditor, 400_00)
	s.check("and does not count: 400 more is accepted", "", err == nil, "%v", err)

	_, broken, err := sv.paymentsVariant(ctx, func(d *paymentssvc.Deps) {
		d.Fraud = rules
		d.Store = racyLimits{Store: d.Store, db: sv.PaymentsAuditor}
	})
	if err != nil {
		return nil, "", err
	}
	co, err := sv.limitRace(ctx, broken, creditor, "limit-racy")
	if err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	return control("the same race against a payments service that reads the day's total and then approves, without the lock", func(c *sc) {
		checkLimitRace(c, co)
	}), "", nil
}

// ---------------------------------------------------------------------------
// KYC expiring while a payment waits
// ---------------------------------------------------------------------------

// lapseKyc lets the customer's KYC run out: the record's expiry time is set
// to a moment ago as the superuser (nothing else can move it), standing in
// for the years passing.
func (sv *Services) lapseKyc(ctx context.Context, super *pgxpool.Pool, cid uuid.UUID) error {
	tag, err := super.Exec(ctx, `UPDATE customers.kyc_records SET expires_at = now() - interval '1 second'
		WHERE customer_id = $1 AND state = 'verified'`, cid)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("%d verified records", tag.RowsAffected())
	}
	if err != nil {
		return fmt.Errorf("lapse kyc: %w", err)
	}
	return nil
}

// expireKyc lapses it and runs the customers service's expiry job, which
// suspends the customer.
func (sv *Services) expireKyc(ctx context.Context, super *pgxpool.Pool, cid uuid.UUID) error {
	if err := sv.lapseKyc(ctx, super, cid); err != nil {
		return err
	}
	if n, err := sv.CustomersSvc.ExpireKyc(ctx); err != nil || n != 1 {
		return fmt.Errorf("the expiry job expired %d: %w", n, err)
	}
	return nil
}

func (sv *Services) onlyPayment(ctx context.Context, cid uuid.UUID) (*paymentsv1.Payment, error) {
	var id string
	if err := sv.PaymentsAuditor.QueryRow(ctx, `SELECT id::text FROM payments.payments WHERE customer_id = $1`, cid).Scan(&id); err != nil {
		return nil, fmt.Errorf("the payer's payment: %w", err)
	}
	return sv.getPayment(ctx, id)
}

// waitingPayment is an outbound payment accepted and held whose process
// died before the send: the ledger has the hold, the rail has nothing.
func (sv *Services) waitingPayment(ctx context.Context, fund, amount int64, key string) (payer, error) {
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return p, err
	}
	sv.holdCrash.armed.Store(true)
	if _, err := sv.outbound(ctx, p, key, amount); status.Code(err) != codes.Unavailable {
		return p, fmt.Errorf("the hold's answer was not lost: %w", err)
	}
	_, pending, err := sv.balances(ctx, p.acct)
	if err == nil && pending != amount {
		err = fmt.Errorf("the hold is %d, want %d", pending, amount)
	}
	return p, err
}

// checkNotSent is what an unsent payment of a customer who may no longer
// pay must leave: voided, never at the rail, the hold released.
func checkNotSent(s *sc, what string, p *paymentsv1.Payment, reason string, o settledObs, fund int64) {
	s.check(what+": voided, reason "+reason, "", p.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_VOIDED && p.GetRejectReason() == reason,
		"%s, reason %q", p.GetState(), p.GetRejectReason())
	s.check(what+": nothing reached the rail", "", o.railRecords == 0 && o.positionMoved == 0, "%d records, position moved %d", o.railRecords, o.positionMoved)
	s.check(what+": one hold, released, the money is back", "I5", o.holds == 1 && o.voids == 1 && o.settles == 0 && o.posted == fund && o.pending == 0,
		"%d holds, %d voids, %d settlements, posted %d pending %d", o.holds, o.voids, o.settles, o.posted, o.pending)
}

// rememberedOriginator is the negative control: a customers client that
// answers for the originator from memory instead of asking again.
type rememberedOriginator struct {
	paymentssvc.Customers
	was customersclient.Originator
}

func (r rememberedOriginator) PaymentOriginator(context.Context, string, uuid.UUID, uuid.UUID, uuid.UUID) (customersclient.Originator, error) {
	return r.was, nil
}

// blindLedger is a ledger that cannot be read, so a payment stays undecided.
type blindLedger struct{ paymentssvc.Ledger }

func (blindLedger) GetAccount(context.Context, string, uuid.UUID) (payledger.Account, error) {
	return payledger.Account{}, status.Error(codes.Unavailable, "prove: the ledger does not answer")
}

func scenarioKycExpiry(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	const fund, amount = 1_000_00, 200_00
	// This scenario runs recovery and reads the rail's position: a payment an
	// earlier control abandoned must not finish in the middle of it.
	if err := sv.finishLeftovers(ctx); err != nil {
		return nil, "", err
	}
	super, err := sv.emb.superPool(ctx, "customers")
	if err != nil {
		return nil, "", err
	}
	key := sv.prefix + "-kyc"
	pastLease := func() { sleepCtx(ctx, gateLease+200*time.Millisecond) }

	// Accepted and held, not sent: it is not sent any more. First with the
	// record lapsed and the expiry job not run yet, then after the job.
	for _, c := range []struct {
		name, reason string
		expire       func(context.Context, *pgxpool.Pool, uuid.UUID) error
	}{
		{"held, KYC lapsed before the expiry job ran", "originator_kyc_not_verified", sv.lapseKyc},
		{"held, KYC expired and the customer suspended", "originator_customer_suspended", sv.expireKyc},
	} {
		pos := sv.position()
		k := key + "-" + c.reason
		p, err := sv.waitingPayment(ctx, fund, amount, k)
		if err != nil {
			return nil, "", err
		}
		if err := c.expire(ctx, super, p.cid); err != nil {
			return nil, "", err
		}
		pastLease()
		w, err := sv.onlyPayment(ctx, p.cid)
		if err != nil {
			return nil, "", err
		}
		done, _ := sv.waitState(ctx, w.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_VOIDED, true)
		o, err := sv.observeSettled(ctx, p.acct, w.GetUetr(), pos)
		if err != nil {
			return nil, "", err
		}
		checkNotSent(s, c.name, done, c.reason, o, fund)
		r, err := sv.outbound(ctx, p, k, amount)
		s.check(c.name+": the client's retry gets the voided payment", "I4", err == nil && r.GetReplayed() &&
			r.GetPayment().GetState() == paymentsv1.PaymentState_PAYMENT_STATE_VOIDED, "%v %v", r, err)
		if c.reason == "originator_customer_suspended" {
			_, err = sv.outbound(ctx, p, k+"-new", amount)
			s.check("a new payment is refused KYC_NOT_VERIFIED", "", paymentserr.Reason(err) == "KYC_NOT_VERIFIED", "%v", err)
			// The job had one customer to expire each time.
		} else if _, err := sv.CustomersSvc.ExpireKyc(ctx); err != nil {
			return nil, "", err
		}
	}

	// Sent: the rail has it, so it finishes.
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return nil, "", err
	}
	pos := sv.position()
	if err := sv.rule(rail.Rule{Mode: rail.ModeLateACSC, Delay: rail.Duration(3 * time.Second)}); err != nil {
		return nil, "", err
	}
	r, err := sv.outbound(ctx, p, key+"-sent", amount)
	if err != nil {
		return nil, "", fmt.Errorf("outbound: %w", err)
	}
	if err := sv.expireKyc(ctx, super, p.cid); err != nil {
		return nil, "", err
	}
	cur, err := sv.getPayment(ctx, r.GetPayment().GetId())
	if err != nil {
		return nil, "", err
	}
	s.check("sent, then KYC expired: still SENT, waiting for the rail", "", cur.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_SENT, "%s", cur.GetState())
	_, err = sv.waitState(ctx, cur.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false)
	s.check("the rail's late ACSC settles it", "", err == nil, "%v", err)
	o, err := sv.observeSettled(ctx, p.acct, cur.GetUetr(), pos)
	if err != nil {
		return nil, "", err
	}
	checkSettledOnce(s, o, fund, amount)

	if err := sv.kycExpiryWhileUnknown(ctx, s, super, key+"-unknown", fund, amount); err != nil {
		return nil, "", err
	}
	if err := sv.kycExpiryInternal(ctx, s, super, key+"-int", fund, amount); err != nil {
		return nil, "", err
	}

	// Control: a payments service that does not ask for the originator again
	// before a send sends the waiting payment.
	pos = sv.position()
	cp, err := sv.waitingPayment(ctx, fund, amount, key+"-control")
	if err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	was, err := sv.payDeps.Customers.PaymentOriginator(ctx, paymentssvc.RecoveryActor, cp.cid, uuid.MustParse(cp.acct), uuid.New())
	if err != nil {
		return nil, "", fmt.Errorf("control: originator: %w", err)
	}
	if err := sv.expireKyc(ctx, super, cp.cid); err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	broken, _, err := sv.paymentsVariant(ctx, func(d *paymentssvc.Deps) {
		d.Customers = rememberedOriginator{Customers: d.Customers, was: was}
	})
	if err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	pastLease()
	if _, err := broken.RecoverStale(ctx); err != nil {
		return nil, "", fmt.Errorf("control: %w", err)
	}
	cw, err := sv.onlyPayment(ctx, cp.cid)
	if err != nil {
		return nil, "", err
	}
	// Whatever it did, let it end before the ledger-wide checks.
	if cw.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_VOIDED {
		if cw, err = sv.waitState(ctx, cw.GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, false); err != nil {
			return nil, "", fmt.Errorf("control: %w", err)
		}
	}
	co, err := sv.observeSettled(ctx, cp.acct, cw.GetUetr(), pos)
	if err != nil {
		return nil, "", err
	}
	return control("the not-sent check over a payments service that remembers the originator instead of asking again", func(c *sc) {
		checkNotSent(c, "held, KYC expired", cw, "originator_customer_suspended", co, fund)
	}), "", nil
}

// kycExpiryWhileUnknown asserts what happens today (payments.md, decision
// 54): the rail may have the payment, so it is neither voided nor sent
// again; it keeps its hold and waits. Here the rail did settle it and its
// answer was lost, and only the renewed KYC lets recovery ask again.
func (sv *Services) kycExpiryWhileUnknown(ctx context.Context, s *sc, super *pgxpool.Pool, key string, fund, amount int64) error {
	p, err := sv.newPayer(ctx, fund)
	if err != nil {
		return err
	}
	pos := sv.position()
	if err := sv.rule(rail.Rule{Mode: rail.ModeTimeout}); err != nil {
		return err
	}
	r, err := sv.outbound(ctx, p, key, amount)
	if err != nil {
		return fmt.Errorf("outbound: %w", err)
	}
	pid, uetr := r.GetPayment().GetId(), r.GetPayment().GetUetr()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, st := sv.railRecords(uetr); st == rail.StateSettled {
			break
		}
		if time.Now().After(deadline) || !sleepCtx(ctx, 50*time.Millisecond) {
			return errors.New("the rail did not settle the timed-out payment")
		}
	}
	if err := sv.expireKyc(ctx, super, p.cid); err != nil {
		return err
	}
	sleepCtx(ctx, gateLease+200*time.Millisecond)
	const passes = 3
	for range passes {
		if _, err := sv.PaymentsSvc.RecoverStale(ctx); err != nil {
			return fmt.Errorf("recovery: %w", err)
		}
	}
	var refused int
	if err := sv.CustomersAuditor.QueryRow(ctx, `SELECT count(*) FROM customers.audit_log WHERE action = 'pii.payment_originator'
		AND details->>'payment_id' = $1 AND details->>'outcome' = 'customer_suspended'`, pid).Scan(&refused); err != nil {
		return err
	}
	cur, err := sv.getPayment(ctx, pid)
	if err != nil {
		return err
	}
	o, err := sv.observeSettled(ctx, p.acct, uetr, pos)
	if err != nil {
		return err
	}
	s.check("unknown, then KYC expired: every recovery pass is refused the originator, so nothing is sent again", "", refused == passes,
		"%d refusals audited in %d passes", refused, passes)
	s.check("it stays UNKNOWN with its hold: neither voided nor settled, though the rail has settled it", "I5",
		cur.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_UNKNOWN && o.holds == 1 && o.voids == 0 && o.settles == 0 &&
			o.posted == fund && o.pending == amount && o.positionMoved == -amount,
		"%s, %d voids, %d settlements, posted %d pending %d, rail position moved %d", cur.GetState(), o.voids, o.settles, o.posted, o.pending, o.positionMoved)
	if _, err := sv.submitKyc(ctx, "kyc-renew-"+p.cid.String(), p.cid); err != nil {
		return fmt.Errorf("renew kyc: %w", err)
	}
	_, err = sv.waitState(ctx, pid, paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, true)
	s.check("once KYC is renewed, recovery asks the rail again and it settles", "", err == nil, "%v", err)
	if o, err = sv.observeSettled(ctx, p.acct, uetr, pos); err != nil {
		return err
	}
	checkSettledOnce(s, o, fund, amount)
	return nil
}

// kycExpiryInternal is the same for internal transfers: one already in the
// ledger is finished, one not decided yet is refused.
func (sv *Services) kycExpiryInternal(ctx context.Context, s *sc, super *pgxpool.Pool, key string, fund, amount int64) error {
	_, to, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return err
	}
	_, blind, err := sv.paymentsVariant(ctx, func(d *paymentssvc.Deps) { d.Ledger = blindLedger{d.Ledger} })
	if err != nil {
		return err
	}
	for _, c := range []struct {
		name     string
		client   paymentsv1.PaymentServiceClient
		lose     bool
		state    paymentsv1.PaymentState
		reason   string
		postings int
	}{
		{"internal, posted and not recorded when KYC expired: finished with its one posting", sv.pay["api"], true,
			paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, "", 1},
		{"internal, not decided when KYC expired: refused, nothing posted", blind, false,
			paymentsv1.PaymentState_PAYMENT_STATE_REJECTED, "kyc_not_verified", 0},
	} {
		cid, from, err := sv.verifiedCustomer(ctx, "", fund)
		if err != nil {
			return err
		}
		sv.holdCrash.postArmed.Store(c.lose)
		if _, err := c.client.CreateInternalTransfer(sv.asCustomerAPI(ctx, cid), transferReq(key+"-"+cid.String(), cid, from, to, amount)); status.Code(err) != codes.Unavailable {
			return fmt.Errorf("the transfer was not interrupted: %w", err)
		}
		if err := sv.expireKyc(ctx, super, cid); err != nil {
			return err
		}
		sleepCtx(ctx, gateLease+200*time.Millisecond)
		w, err := sv.onlyPayment(ctx, cid)
		if err != nil {
			return err
		}
		done, _ := sv.waitState(ctx, w.GetId(), c.state, true)
		postings, err := sv.ledgerCount(ctx, "posted", from, "debit")
		if err != nil {
			return err
		}
		posted, pending, err := sv.balances(ctx, from)
		if err != nil {
			return err
		}
		s.check(c.name, "I3", done.GetState() == c.state && done.GetRejectReason() == c.reason && postings == c.postings &&
			posted == fund-int64(c.postings)*amount && pending == 0, "%s %q, %d postings, posted %d pending %d", done.GetState(), done.GetRejectReason(),
			postings, posted, pending)
	}
	return nil
}
