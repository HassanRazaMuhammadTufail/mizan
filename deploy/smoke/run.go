package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

const (
	otherBankBIC = "FKRLAEA0XXX" // the payee's bank on the rail
	// windowNeeded is how long the funding and the outbound payment need,
	// with margin, to land in one business day.
	windowNeeded = 15 * time.Second
	structMinor  = 900_000 // 9,000.00 AED: just under the 10,000.00 reporting threshold
)

// customer is one smoke customer: its login subject (the customer token's
// sub, which Kong forwards as customer:<sub>; not the customer id), its id
// and its ledger account.
type customer struct {
	name, sub, id, account string
}

// clients are the connections, each as the service that makes those calls.
type clients struct {
	customers customersv1.CustomerServiceClient // as onboarding
	payments  paymentsv1.PaymentServiceClient   // as api
	ledger    ledgerv1.LedgerServiceClient      // as payments
	ledgerEOD ledgerv1.LedgerServiceClient      // as eod: the business day
}

// newClients dials every service the journeys call, each as the service
// that makes those calls in production.
func newClients() (clients, func(), error) {
	var c clients
	var conns []*grpc.ClientConn
	done := func() {
		for _, cc := range conns {
			_ = cc.Close()
		}
	}
	for _, d := range []struct{ as, addr, server string }{
		{"onboarding", "customers:9090", "customers"},
		{"api", "payments:9090", "payments"},
		{"payments", "ledger:9090", "ledger"},
		{"eod", "ledger:9090", "ledger"},
	} {
		cc, err := dial(d.as, d.addr, d.server)
		if err != nil {
			done()
			return c, nil, err
		}
		conns = append(conns, cc)
	}
	c.customers = customersv1.NewCustomerServiceClient(conns[0])
	c.payments = paymentsv1.NewPaymentServiceClient(conns[1])
	c.ledger = ledgerv1.NewLedgerServiceClient(conns[2])
	c.ledgerEOD = ledgerv1.NewLedgerServiceClient(conns[3])
	return c, done, nil
}

// env is what a run needs from the environment (make smoke, make
// demo-full): the rail settlement account and the ledger's demo day length.
func env() (settlement string, every time.Duration, err error) {
	settlement = os.Getenv("RAIL_SETTLEMENT_ACCOUNT_ID")
	if settlement == "" {
		return "", 0, errors.New("RAIL_SETTLEMENT_ACCOUNT_ID is not set (make service-env)")
	}
	every, err = time.ParseDuration(os.Getenv("LEDGER_DAY_CLOSE_EVERY"))
	if err != nil || every <= 0 {
		return "", 0, errors.New("this needs the ledger's demo business day: LEDGER_DAY_CLOSE_EVERY (default 30s) " +
			"is empty, so the ledger closes at the real 24:00 Asia/Dubai cut-off and end of day cannot run in a test")
	}
	return settlement, every, nil
}

func run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	settlement, every, err := env()
	if err != nil {
		return err
	}
	c, done, err := newClients()
	if err != nil {
		return err
	}
	defer done()

	runID := uuid.NewString()[:8]
	st := &State{RunID: runID, Accounts: map[string]string{}}
	outf("smoke run %s\n", runID)

	// 1. Four customers, KYC verified, one ledger account each.
	names := []string{"Alpha", "Beta", "Gamma", "Delta"}
	cs := make([]*customer, len(names))
	for i, name := range names {
		if cs[i], err = onboard(ctx, c, "smoke", runID, i, "Smoke Tester "+name, name); err != nil {
			return err
		}
		st.Accounts[name] = cs[i].account
	}
	alpha, beta, gamma, delta := cs[0], cs[1], cs[2], cs[3]

	// 2. A screened payee at the other bank for Alpha, and the cooling-off.
	payee, err := addPayee(ctx, uuid.MustParse(alpha.id), "Smoke", runID)
	if err != nil {
		return err
	}
	asAlpha := asCustomer(ctx, alpha)
	if err := coolingOffCheck(asAlpha, c, alpha, payee, runID); err != nil {
		return err
	}

	// 3. One business day for everything that touches the rail settlement
	// account, so recon sees it all on D.
	day, err := pickDay(ctx, c, every)
	if err != nil {
		return err
	}
	st.BusinessDate = day
	if err := setRailDate(ctx, day); err != nil {
		return err
	}
	if err := fund(ctx, c, st, settlement, "smoke", map[*customer]int64{alpha: 100_000, gamma: 4_000_000, delta: 3_000_000}); err != nil {
		return err
	}
	outbound, err := sendOutbound(ctx, c, st, alpha, payee, "smoke")
	if err != nil {
		return err
	}
	if err := stillOpen(ctx, c, day); err != nil {
		return err
	}

	// 4. Internal transfers: one ordinary, five structuring into Beta.
	var transfers []*paymentsv1.Payment
	xfer := func(from, to *customer, minor int64, n int) error {
		pm, err := transfer(ctx, c, st, "smoke", from, to, minor, n)
		transfers = append(transfers, pm)
		return err
	}
	if err := xfer(alpha, beta, 25_000, 0); err != nil {
		return err
	}
	for i, from := range []*customer{gamma, gamma, gamma, delta, delta} {
		if err := xfer(from, beta, structMinor, i+1); err != nil {
			return err
		}
	}

	// The customer id is not a login subject: as an actor it is nobody.
	step("payments.GetPayment (as api, customer:<customer id>): refused, the actor is not a login subject")
	_, err = c.payments.GetPayment(actor(ctx, "x-mizan-actor", "customer:"+alpha.id, "x-mizan-client-id", "smoke"),
		&paymentsv1.GetPaymentRequest{PaymentId: transfers[0].GetId()})
	if status.Code(err) != codes.NotFound {
		return fmt.Errorf("GetPayment with the customer id as actor: want NOT_FOUND, got %s", status.Code(err))
	}
	outf("refused: %s\n", status.Code(err))

	// 5. A card journey through the card network.
	if err := cardJourney(ctx, c, alpha, runID); err != nil {
		return err
	}

	// 6. AML over Kafka: payments' outbox publisher sends each
	// payment.settled to Kafka and AML consumes them; nothing here publishes
	// on its behalf.
	pays := append(transfers, outbound)
	alert, err := amlAlert(ctx, staffAPIAlerts, "as staffapi, user:smoke-analyst", pays, beta)
	if err != nil {
		return err
	}
	if err := triageDraft(ctx, alert); err != nil {
		return err
	}

	// 7. Balances.
	step("ledger.GetAccount (as payments): balances")
	want := map[*customer]int64{alpha: 57_500, beta: 4_525_000, gamma: 1_300_000, delta: 1_200_000}
	for _, cu := range cs {
		if err := balance(ctx, c, cu.name, cu.account, want[cu]); err != nil {
			return err
		}
	}
	if err := balance(ctx, c, "rail settlement", settlement, -1); err != nil {
		return err
	}

	// 8. The ledger closes D and signs its seal.
	if err := waitClosed(ctx, c, day, every); err != nil {
		return err
	}
	st.StatementAccount = alpha.account
	st.StatementMonth = lastMonthOver()
	return writeState(st)
}

// fund posts one payment_in from the rail settlement account to each
// customer, as payments (a stand-in for inbound payments, which payments
// cannot credit yet), and checks it is dated the run's business day.
func fund(ctx context.Context, c clients, st *State, settlement, tag string, funding map[*customer]int64) error {
	var total int64
	var parts []string
	entries := []*ledgerv1.Entry{{AccountId: settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, Currency: "AED"}}
	for _, cu := range sortedByName(funding) {
		total += funding[cu]
		parts = append(parts, cu.name+" "+aed(funding[cu]))
		entries = append(entries, &ledgerv1.Entry{AccountId: cu.account, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT,
			AmountMinor: funding[cu], Currency: "AED"})
	}
	entries[0].AmountMinor = total
	step("ledger.Post (as payments): payment_in %s AED from the rail settlement account: %s", aed(total), strings.Join(parts, ", "))
	p, err := c.ledger.Post(actor(ctx, "x-mizan-actor", "system:"+tag), &ledgerv1.PostRequest{
		IdempotencyKey: tag + "-" + st.RunID + "-fund", Code: "payment_in", Description: "Funding (" + tag + ")",
		ExternalRef: tag + "-" + st.RunID, CounterpartyRef: "AE07****0001", Entries: entries})
	if err != nil {
		return fmt.Errorf("ledger post: %w", err)
	}
	st.FundingTxn, st.FundingMinor = p.GetId(), total
	st.LedgerTxns = append(st.LedgerTxns, p.GetId())
	outf("ledger transaction %s effective date %s\n", p.GetId(), fmtDate(p.GetEffectiveDate()))
	if got := fmtDate(p.GetEffectiveDate()); got != st.BusinessDate {
		return fmt.Errorf("funding is dated %s, not %s: the ledger closed the day under the run; run it again", got, st.BusinessDate)
	}
	return nil
}

// sortedByName orders the funded customers by name, so the posting's
// entries (and the line printed) are the same every run.
func sortedByName(m map[*customer]int64) []*customer {
	out := make([]*customer, 0, len(m))
	for cu := range m {
		out = append(out, cu)
	}
	slices.SortFunc(out, func(a, b *customer) int { return strings.Compare(a.name, b.name) })
	return out
}

// sendOutbound pays 100.00 AED from the customer to the payee over the
// rail (api -> payments -> ledger hold, pacs.008 to the rail, pacs.002
// back) and waits for it to settle.
func sendOutbound(ctx context.Context, c clients, st *State, cu *customer, payee uuid.UUID, tag string) (*paymentsv1.Payment, error) {
	as := asCustomer(ctx, cu)
	step("payments.CreateOutboundPayment (as api, customer:%s): 100.00 AED -> payee %s over the rail", cu.sub, payee)
	out, err := c.payments.CreateOutboundPayment(as, &paymentsv1.CreateOutboundPaymentRequest{
		IdempotencyKey: tag + "-" + st.RunID + "-out", CustomerId: cu.id, DebtorAccountId: cu.account,
		PayeeId: payee.String(), AmountMinor: 10_000, Currency: "AED", Reference: tag + " outbound"})
	if err != nil {
		return nil, fmt.Errorf("CreateOutboundPayment: %w", err)
	}
	pay, err := settled(as, c, out.GetPayment())
	if err != nil {
		return nil, err
	}
	outf("payment %s state=%s uetr=%s counterparty=%s %s at %s hold=%s settle txn=%s\n", pay.GetId(), pay.GetState(),
		pay.GetUetr(), pay.GetCounterpartyNameMasked(), pay.GetCounterpartyIbanMasked(), pay.GetCounterpartyAgentBic(),
		pay.GetLedgerHoldId(), pay.GetLedgerTransactionId())
	st.OutboundPaymentID, st.OutboundUETR, st.OutboundMinor = pay.GetId(), pay.GetUetr(), pay.GetAmountMinor()
	st.PaymentIDs = append(st.PaymentIDs, pay.GetId())
	st.LedgerTxns = append(st.LedgerTxns, pay.GetLedgerTransactionId())
	return pay, nil
}

// transfer makes one internal transfer (api -> payments -> ledger) as the
// payer and waits for it to settle; n makes its idempotency key.
func transfer(ctx context.Context, c clients, st *State, tag string, from, to *customer, minor int64, n int) (*paymentsv1.Payment, error) {
	step("payments.CreateInternalTransfer (as api, customer:%s): %s AED %s -> %s", from.sub, aed(minor), from.name, to.name)
	as := asCustomer(ctx, from)
	r, err := c.payments.CreateInternalTransfer(as, &paymentsv1.CreateInternalTransferRequest{
		IdempotencyKey: fmt.Sprintf("%s-%s-xfer-%d", tag, st.RunID, n), CustomerId: from.id, DebtorAccountId: from.account,
		Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: to.account},
		AmountMinor: minor, Currency: "AED", Reference: tag + " transfer"})
	if err != nil {
		return nil, fmt.Errorf("CreateInternalTransfer: %w", err)
	}
	pm, err := settled(as, c, r.GetPayment())
	if err != nil {
		return nil, err
	}
	outf("payment %s state=%s ledger txn=%s\n", pm.GetId(), pm.GetState(), pm.GetLedgerTransactionId())
	st.PaymentIDs = append(st.PaymentIDs, pm.GetId())
	st.LedgerTxns = append(st.LedgerTxns, pm.GetLedgerTransactionId())
	return pm, nil
}

func asCustomer(ctx context.Context, cu *customer) context.Context {
	return actor(ctx, "x-mizan-actor", "customer:"+cu.sub, "x-mizan-client-id", "smoke")
}

// onboard creates a customer as its own login subject (which binds the
// subject to the new customer, issue #123), submits KYC and waits for its
// ledger account. tag ("smoke", "demo") goes into the subject, keys and
// email; short is the name the output uses.
func onboard(ctx context.Context, c clients, tag, runID string, i int, fullName, short string) (*customer, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(9_000_000))
	if err != nil {
		return nil, err
	}
	cu := &customer{name: short, sub: fmt.Sprintf("%s-%s-login-%d", tag, runID, i)}
	step("customers.CreateCustomer (as onboarding, customer:%s): %s", cu.sub, fullName)
	r, err := c.customers.CreateCustomer(actor(ctx, "x-mizan-actor", "customer:"+cu.sub), &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("%s-%s-c%d", tag, runID, i), FullName: fullName,
		DateOfBirth: &date.Date{Year: 1991, Month: 3, Day: int32(10 + i)}, Nationality: "AE", // #nosec G115 -- i < 4
		Mobile:     fmt.Sprintf("+97150%07d", n.Int64()+1_000_000),
		Email:      fmt.Sprintf("%s.%s.%d@example.ae", tag, runID, i),
		EmiratesId: fmt.Sprintf("784-1991-%07d-1", n.Int64()+1_000_000),
	})
	if err != nil {
		return nil, fmt.Errorf("CreateCustomer: %w", err)
	}
	cu.id = r.GetCustomer().GetId()
	// customers tells a customer-facing caller nothing about screening.
	screened := r.GetCustomer().GetScreeningStatus().String()
	if r.GetCustomer().GetScreeningStatus() == customersv1.ScreeningStatus_SCREENING_STATUS_UNSPECIFIED {
		screened = "(not shown to onboarding)"
	}
	outf("customer %s status=%s screening=%s name=%s\n", cu.id, r.GetCustomer().GetStatus(), screened,
		r.GetCustomer().GetFullNameMasked())

	// The customer submits their own KYC through onboarding, which may only
	// act for a customer actor (#171).
	me := actor(ctx, "x-mizan-actor", "customer:"+cu.sub)
	step("customers.SubmitKyc (as onboarding, customer:%s): %s", cu.sub, cu.id)
	k, err := c.customers.SubmitKyc(me, &customersv1.SubmitKycRequest{
		IdempotencyKey: fmt.Sprintf("%s-%s-k%d", tag, runID, i), CustomerId: cu.id,
		Method:            customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK,
		DocumentExpiresOn: &date.Date{Year: 2030, Month: 6, Day: 30},
	})
	if err != nil {
		return nil, fmt.Errorf("SubmitKyc: %w", err)
	}
	accounts := k.GetAccounts()
	err = poll(ctx, 30*time.Second, time.Second, func() (bool, string, error) {
		if len(accounts) > 0 {
			return true, "", nil
		}
		s, err := c.customers.GetKycStatus(me, &customersv1.GetKycStatusRequest{CustomerId: cu.id})
		if err != nil {
			return false, "", fmt.Errorf("GetKycStatus: %w", err)
		}
		accounts = s.GetAccounts()
		return len(accounts) > 0, "customer " + cu.id + " has no ledger account after KYC", nil
	})
	if err != nil {
		return nil, err
	}
	cu.account = accounts[0].GetLedgerAccountId()
	outf("kyc=%s ledger account %s iban=%s product=%s\n", k.GetRecord().GetState(), cu.account,
		accounts[0].GetIbanMasked(), accounts[0].GetProductCode())
	return cu, nil
}

// addPayee saves a payee for the customer at the other bank and records a
// clear screening result, through the payments store with the payments app
// login, as the api service (AddPayee) and payments' screening would.
func addPayee(ctx context.Context, cid uuid.UUID, label, runID string) (uuid.UUID, error) {
	dsn, err := os.ReadFile("/run/secrets/payments_database_url")
	if err != nil {
		return uuid.Nil, err
	}
	pool, err := db.Open(ctx, db.Config{DSN: strings.TrimSpace(string(dsn)), MaxConns: 2})
	if err != nil {
		return uuid.Nil, err
	}
	defer pool.Close()
	st, err := store.New(pool)
	if err != nil {
		return uuid.Nil, err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		return uuid.Nil, err
	}
	ib, err := iban.New("AE", "033", fmt.Sprintf("%016d", n.Int64()))
	if err != nil {
		return uuid.Nil, err
	}
	step("payee (payments store, as api): %s at %s", ib.Electronic()[:4]+"****", otherBankBIC)
	p, err := st.AddPayee(ctx, db.Identity{Service: "api", Actor: "customer:" + cid.String()}, store.NewPayee{
		ID: uuid.New(), CustomerID: cid, Iban: ib.Electronic(), Name: label + " Payee " + runID, AgentBic: otherBankBIC})
	if err != nil {
		return uuid.Nil, fmt.Errorf("AddPayee: %w", err)
	}
	if _, err := st.RecordPayeeScreening(ctx, db.Identity{Service: "payments", Actor: "system:screening"}, p.ID,
		sqlcgen.PaymentsScreeningStatusClear, "smoke"); err != nil {
		return uuid.Nil, fmt.Errorf("RecordPayeeScreening: %w", err)
	}
	outf("payee %s screening=clear\n", p.ID)
	return p.ID, nil
}

// coolingOffCheck: with a cooling-off set (PAYEE_COOLING_OFF, the variable
// the payments service reads), the new payee must be refused first, then
// payable once the wait is over.
// as is the customer's context (asCustomer).
func coolingOffCheck(as context.Context, c clients, alpha *customer, payee uuid.UUID, runID string) error {
	ctx := as
	coolOff, err := coolingOff()
	if err != nil || coolOff == 0 {
		return err
	}
	step("payments.CreateOutboundPayment straight away: refused, payee cooling-off %s", coolOff)
	_, err = c.payments.CreateOutboundPayment(as, &paymentsv1.CreateOutboundPaymentRequest{
		IdempotencyKey: "smoke-" + runID + "-out-early", CustomerId: alpha.id, DebtorAccountId: alpha.account,
		PayeeId: payee.String(), AmountMinor: 10_000, Currency: "AED", Reference: "smoke outbound early"})
	info := paymentserr.Info(err)
	want := strings.TrimPrefix(paymentsv1.ErrorReason_ERROR_REASON_PAYEE_COOLING_OFF.String(), "ERROR_REASON_")
	if status.Code(err) != codes.FailedPrecondition || info.GetReason() != want {
		return fmt.Errorf("payment to a new payee: want FAILED_PRECONDITION %s, got %s %s", want, status.Code(err), info.GetReason())
	}
	outf("refused: %s %s, available_at=%s\n", status.Code(err), info.GetReason(), info.GetMetadata()["available_at"])
	outf("waiting %s for the cooling-off to end\n", coolOff+time.Second)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(coolOff + time.Second):
	}
	return nil
}

// coolingOff reads PAYEE_COOLING_OFF as the payments service does; unset
// or 0 means the local stack runs without the wait.
func coolingOff() (time.Duration, error) {
	v := os.Getenv("PAYEE_COOLING_OFF")
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("PAYEE_COOLING_OFF %q: want a duration such as 10s", v)
	}
	return d, nil
}

// settled polls a payment until it is SETTLED, as the customer (as).
func settled(as context.Context, c clients, p *paymentsv1.Payment) (*paymentsv1.Payment, error) {
	err := poll(as, 30*time.Second, 300*time.Millisecond, func() (bool, string, error) {
		switch p.GetState() {
		case paymentsv1.PaymentState_PAYMENT_STATE_SETTLED:
			return true, "", nil
		case paymentsv1.PaymentState_PAYMENT_STATE_REJECTED, paymentsv1.PaymentState_PAYMENT_STATE_VOIDED:
			return false, "", fmt.Errorf("payment %s ended %s (%s %s)", p.GetId(), p.GetState(), p.GetRejectReason(), p.GetRailReasonCode())
		}
		g, err := c.payments.GetPayment(as, &paymentsv1.GetPaymentRequest{PaymentId: p.GetId()})
		if err != nil {
			return false, "", fmt.Errorf("GetPayment: %w", err)
		}
		p = g.GetPayment()
		return p.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_SETTLED, fmt.Sprintf("payment %s is %s, not SETTLED", p.GetId(), p.GetState()), nil
	})
	return p, err
}

// balance checks an account's posted balance (want < 0: just print it).
// Balances lag the ledger's worker by up to a cycle.
func balance(ctx context.Context, c clients, name, id string, want int64) error {
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	var a *ledgerv1.Account
	err := poll(ctx, 15*time.Second, 500*time.Millisecond, func() (bool, string, error) {
		var err error
		if a, err = c.ledger.GetAccount(sys, &ledgerv1.GetAccountRequest{AccountId: id}); err != nil {
			return false, "", fmt.Errorf("GetAccount: %w", err)
		}
		return want < 0 || (a.GetPostedBalanceMinor() == want && a.GetPendingBalanceMinor() == 0),
			fmt.Sprintf("%s posted %s pending %s, want posted %s pending 0", name, aed(a.GetPostedBalanceMinor()),
				aed(a.GetPendingBalanceMinor()), aed(want)), nil
	})
	if a != nil {
		outf("%-16s %-40s posted=%13s pending=%9s available=%13s\n", name, a.GetCode(), aed(a.GetPostedBalanceMinor()),
			aed(a.GetPendingBalanceMinor()), aed(a.GetAvailableBalanceMinor()))
	}
	return err
}

func fmtDate(d *date.Date) string {
	if d == nil {
		return "?"
	}
	return fmt.Sprintf("%04d-%02d-%02d", d.GetYear(), d.GetMonth(), d.GetDay())
}

func toDate(s string) *date.Date {
	t, _ := time.Parse(time.DateOnly, s)
	return &date.Date{Year: int32(t.Year()), Month: int32(t.Month()), Day: int32(t.Day())} // #nosec G115 -- calendar fields
}

// pickDay returns the ledger's open business day once it has windowNeeded
// left before the ledger may close it, and is not the last day of a month.
// A day lasts at least every (the ledger checks every 30s whether it is due).
func pickDay(ctx context.Context, c clients, every time.Duration) (string, error) {
	step("ledger.GetBusinessDay (as eod): a business day with %s left before its close (days last %s)", windowNeeded, every)
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	var day string
	err := poll(ctx, every+windowNeeded+45*time.Second, 500*time.Millisecond, func() (bool, string, error) {
		bd, err := c.ledgerEOD.GetBusinessDay(sys, &ledgerv1.GetBusinessDayRequest{})
		if status.Code(err) == codes.Unavailable { // a close in flight
			return false, "the ledger is closing a day", nil
		} else if err != nil {
			return false, "", fmt.Errorf("GetBusinessDay: %w", err)
		}
		day = fmtDate(bd.GetBusinessDate())
		t, _ := time.Parse(time.DateOnly, day)
		left := time.Until(bd.GetOpenedAt().AsTime().Add(every))
		switch {
		case t.AddDate(0, 0, 1).Day() == 1:
			return false, day + " is the last day of a month", nil
		case left < windowNeeded:
			return false, fmt.Sprintf("%s may close in %s", day, left.Round(time.Second)), nil
		}
		outf("business day %s, opened %s, closes in %s or later\n", day,
			bd.GetOpenedAt().AsTime().UTC().Format(time.RFC3339), left.Round(time.Second))
		return true, "", nil
	})
	return day, err
}

// stillOpen fails if the ledger closed day while the window's postings were
// being made: they may then be split across two days.
func stillOpen(ctx context.Context, c clients, day string) error {
	bd, err := c.ledgerEOD.GetBusinessDay(actor(ctx, "x-mizan-actor", "system:smoke"),
		&ledgerv1.GetBusinessDayRequest{BusinessDate: toDate(day)})
	if err != nil {
		return fmt.Errorf("GetBusinessDay %s: %w", day, err)
	}
	if bd.GetStatus() != ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_OPEN {
		return fmt.Errorf("the ledger closed %s while the smoke was paying in it; run make smoke again", day)
	}
	outf("business day %s is still open: the funding and the outbound payment are both dated %s\n", day, day)
	return nil
}

// waitClosed waits for the ledger's day-close job to close day and sign its
// seal.
func waitClosed(ctx context.Context, c clients, day string, every time.Duration) error {
	step("ledger.GetBusinessDay (as eod): waiting for the ledger to close %s and sign its seal", day)
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	start := time.Now()
	var bd *ledgerv1.BusinessDay
	err := poll(ctx, every+45*time.Second, time.Second, func() (bool, string, error) {
		var err error
		if bd, err = c.ledgerEOD.GetBusinessDay(sys, &ledgerv1.GetBusinessDayRequest{BusinessDate: toDate(day)}); err != nil {
			return false, "", fmt.Errorf("GetBusinessDay %s: %w", day, err)
		}
		return bd.GetStatus() == ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED && bd.GetSealSigned(),
			fmt.Sprintf("%s is %s, seal signed %t", day, bd.GetStatus(), bd.GetSealSigned()), nil
	})
	if err != nil {
		return err
	}
	outf("%s closed at %s, seal signed, unresolved expired holds %d (waited %s)\n", day,
		bd.GetClosedAt().AsTime().UTC().Format(time.RFC3339), bd.GetUnresolvedExpiredHolds(), time.Since(start).Round(time.Second))
	return nil
}

// lastMonthOver is the month before this one in Asia/Dubai.
func lastMonthOver() string {
	loc, err := time.LoadLocation("Asia/Dubai")
	if err != nil {
		loc = time.FixedZone("GST", 4*3600)
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0).Format("2006-01")
}
