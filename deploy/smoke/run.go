package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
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

func run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	settlement := os.Getenv("RAIL_SETTLEMENT_ACCOUNT_ID")
	if settlement == "" {
		return errors.New("RAIL_SETTLEMENT_ACCOUNT_ID is not set (make service-env)")
	}
	every, err := time.ParseDuration(os.Getenv("LEDGER_DAY_CLOSE_EVERY"))
	if err != nil || every <= 0 {
		return errors.New("make smoke needs the ledger's demo business day: LEDGER_DAY_CLOSE_EVERY (default 30s) " +
			"is empty, so the ledger closes at the real 24:00 Asia/Dubai cut-off and end of day cannot run in a smoke test")
	}
	var c clients
	onb, err := dial("onboarding", "customers:9090", "customers")
	if err != nil {
		return err
	}
	defer func() { _ = onb.Close() }()
	api, err := dial("api", "payments:9090", "payments")
	if err != nil {
		return err
	}
	defer func() { _ = api.Close() }()
	led, err := dial("payments", "ledger:9090", "ledger")
	if err != nil {
		return err
	}
	defer func() { _ = led.Close() }()
	ledEOD, err := dial("eod", "ledger:9090", "ledger")
	if err != nil {
		return err
	}
	defer func() { _ = ledEOD.Close() }()
	c.customers = customersv1.NewCustomerServiceClient(onb)
	c.payments = paymentsv1.NewPaymentServiceClient(api)
	c.ledger = ledgerv1.NewLedgerServiceClient(led)
	c.ledgerEOD = ledgerv1.NewLedgerServiceClient(ledEOD)

	runID := uuid.NewString()[:8]
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	st := &State{RunID: runID, Accounts: map[string]string{}}
	fmt.Printf("smoke run %s\n", runID)

	// 1. Four customers, KYC verified, one ledger account each.
	names := []string{"Smoke Tester Alpha", "Smoke Tester Beta", "Smoke Tester Gamma", "Smoke Tester Delta"}
	cs := make([]*customer, len(names))
	for i, name := range names {
		if cs[i], err = onboard(ctx, c, runID, i, name); err != nil {
			return err
		}
		st.Accounts[strings.TrimPrefix(name, "Smoke Tester ")] = cs[i].account
	}
	alpha, beta, gamma, delta := cs[0], cs[1], cs[2], cs[3]

	// 2. A screened payee at the other bank for Alpha, and the cooling-off.
	payee, err := addPayee(ctx, uuid.MustParse(alpha.id), runID)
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
	funding := map[*customer]int64{alpha: 100_000, gamma: 4_000_000, delta: 3_000_000}
	step("ledger.Post (as payments): payment_in 71,000.00 AED from the rail settlement account: Alpha 1,000.00, Gamma 40,000.00, Delta 30,000.00")
	entries := []*ledgerv1.Entry{{AccountId: settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 7_100_000, Currency: "AED"}}
	for _, cu := range []*customer{alpha, gamma, delta} {
		entries = append(entries, &ledgerv1.Entry{AccountId: cu.account, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT,
			AmountMinor: funding[cu], Currency: "AED"})
	}
	p, err := c.ledger.Post(sys, &ledgerv1.PostRequest{IdempotencyKey: "smoke-" + runID + "-fund", Code: "payment_in",
		Description: "Smoke funding", ExternalRef: "smoke-" + runID, CounterpartyRef: "AE07****0001", Entries: entries})
	if err != nil {
		return fmt.Errorf("ledger post: %w", err)
	}
	st.FundingTxn, st.FundingMinor = p.GetId(), 7_100_000
	st.LedgerTxns = append(st.LedgerTxns, p.GetId())
	fmt.Printf("ledger transaction %s effective date %s\n", p.GetId(), fmtDate(p.GetEffectiveDate()))
	if got := fmtDate(p.GetEffectiveDate()); got != day {
		return fmt.Errorf("funding is dated %s, not %s: the ledger closed the day under the smoke; run make smoke again", got, day)
	}

	step("payments.CreateOutboundPayment (as api, customer:%s): 100.00 AED -> payee %s over the rail", alpha.sub, payee)
	out, err := c.payments.CreateOutboundPayment(asAlpha, &paymentsv1.CreateOutboundPaymentRequest{
		IdempotencyKey: "smoke-" + runID + "-out", CustomerId: alpha.id, DebtorAccountId: alpha.account,
		PayeeId: payee.String(), AmountMinor: 10_000, Currency: "AED", Reference: "smoke outbound"})
	if err != nil {
		return fmt.Errorf("CreateOutboundPayment: %w", err)
	}
	pay, err := settled(asAlpha, c, out.GetPayment())
	if err != nil {
		return err
	}
	fmt.Printf("payment %s state=%s uetr=%s counterparty=%s %s at %s hold=%s settle txn=%s\n", pay.GetId(), pay.GetState(),
		pay.GetUetr(), pay.GetCounterpartyNameMasked(), pay.GetCounterpartyIbanMasked(), pay.GetCounterpartyAgentBic(),
		pay.GetLedgerHoldId(), pay.GetLedgerTransactionId())
	st.OutboundPaymentID, st.OutboundUETR, st.OutboundMinor = pay.GetId(), pay.GetUetr(), pay.GetAmountMinor()
	st.PaymentIDs = append(st.PaymentIDs, pay.GetId())
	st.LedgerTxns = append(st.LedgerTxns, pay.GetLedgerTransactionId())
	if err := stillOpen(ctx, c, day); err != nil {
		return err
	}
	outbound := pay

	// 4. Internal transfers: one ordinary, five structuring into Beta.
	var transfers []*paymentsv1.Payment
	xfer := func(from, to *customer, minor int64, n int) error {
		step("payments.CreateInternalTransfer (as api, customer:%s): %s AED %s -> %s", from.sub, aed(minor), from.name, to.name)
		as := asCustomer(ctx, from)
		r, err := c.payments.CreateInternalTransfer(as, &paymentsv1.CreateInternalTransferRequest{
			IdempotencyKey: fmt.Sprintf("smoke-%s-xfer-%d", runID, n), CustomerId: from.id, DebtorAccountId: from.account,
			Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: to.account},
			AmountMinor: minor, Currency: "AED", Reference: "smoke transfer"})
		if err != nil {
			return fmt.Errorf("CreateInternalTransfer: %w", err)
		}
		pm, err := settled(as, c, r.GetPayment())
		if err != nil {
			return err
		}
		fmt.Printf("payment %s state=%s ledger txn=%s\n", pm.GetId(), pm.GetState(), pm.GetLedgerTransactionId())
		transfers = append(transfers, pm)
		st.PaymentIDs = append(st.PaymentIDs, pm.GetId())
		st.LedgerTxns = append(st.LedgerTxns, pm.GetLedgerTransactionId())
		return nil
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
	fmt.Printf("refused: %s\n", status.Code(err))

	// 5. A card journey through the card network.
	if err := cardJourney(ctx, c, alpha, runID); err != nil {
		return err
	}

	// 6. AML over Kafka.
	parties := map[string]*customer{}
	for _, cu := range cs {
		parties[cu.account] = cu
	}
	if err := amlJourney(ctx, append(transfers, outbound), parties, beta); err != nil {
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

func asCustomer(ctx context.Context, cu *customer) context.Context {
	return actor(ctx, "x-mizan-actor", "customer:"+cu.sub, "x-mizan-client-id", "smoke")
}

// onboard creates a customer as its own login subject (which binds the
// subject to the new customer, issue #123), submits KYC and waits for its
// ledger account.
func onboard(ctx context.Context, c clients, runID string, i int, name string) (*customer, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(9_000_000))
	if err != nil {
		return nil, err
	}
	cu := &customer{name: strings.TrimPrefix(name, "Smoke Tester "), sub: fmt.Sprintf("smoke-%s-login-%d", runID, i)}
	step("customers.CreateCustomer (as onboarding, customer:%s): %s", cu.sub, name)
	r, err := c.customers.CreateCustomer(actor(ctx, "x-mizan-actor", "customer:"+cu.sub), &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("smoke-%s-c%d", runID, i), FullName: name,
		DateOfBirth: &date.Date{Year: 1991, Month: 3, Day: int32(10 + i)}, Nationality: "AE", // #nosec G115 -- i < 4
		Mobile:     fmt.Sprintf("+97150%07d", n.Int64()+1_000_000),
		Email:      fmt.Sprintf("smoke.%s.%d@example.ae", runID, i),
		EmiratesId: fmt.Sprintf("784-1991-%07d-1", n.Int64()+1_000_000),
	})
	if err != nil {
		return nil, fmt.Errorf("CreateCustomer: %w", err)
	}
	cu.id = r.GetCustomer().GetId()
	fmt.Printf("customer %s status=%s screening=%s name=%s\n", cu.id, r.GetCustomer().GetStatus(),
		r.GetCustomer().GetScreeningStatus(), r.GetCustomer().GetFullNameMasked())

	// The customer submits their own KYC through onboarding, which may only
	// act for a customer actor (#171).
	me := actor(ctx, "x-mizan-actor", "customer:"+cu.sub)
	step("customers.SubmitKyc (as onboarding, customer:%s): %s", cu.sub, cu.id)
	k, err := c.customers.SubmitKyc(me, &customersv1.SubmitKycRequest{
		IdempotencyKey: fmt.Sprintf("smoke-%s-k%d", runID, i), CustomerId: cu.id,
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
	fmt.Printf("kyc=%s ledger account %s iban=%s product=%s\n", k.GetRecord().GetState(), cu.account,
		accounts[0].GetIbanMasked(), accounts[0].GetProductCode())
	return cu, nil
}

// addPayee saves a payee for the customer at the other bank and records a
// clear screening result, through the payments store with the payments app
// login, as the api service (AddPayee) and payments' screening would.
func addPayee(ctx context.Context, cid uuid.UUID, runID string) (uuid.UUID, error) {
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
		ID: uuid.New(), CustomerID: cid, Iban: ib.Electronic(), Name: "Smoke Payee " + runID, AgentBic: otherBankBIC})
	if err != nil {
		return uuid.Nil, fmt.Errorf("AddPayee: %w", err)
	}
	if _, err := st.RecordPayeeScreening(ctx, db.Identity{Service: "payments", Actor: "system:screening"}, p.ID,
		sqlcgen.PaymentsScreeningStatusClear, "smoke"); err != nil {
		return uuid.Nil, fmt.Errorf("RecordPayeeScreening: %w", err)
	}
	fmt.Printf("payee %s screening=clear\n", p.ID)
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
	fmt.Printf("refused: %s %s, available_at=%s\n", status.Code(err), info.GetReason(), info.GetMetadata()["available_at"])
	fmt.Printf("waiting %s for the cooling-off to end\n", coolOff+time.Second)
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
		fmt.Printf("%-16s %-40s posted=%13s pending=%9s available=%13s\n", name, a.GetCode(), aed(a.GetPostedBalanceMinor()),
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
		fmt.Printf("business day %s, opened %s, closes in %s or later\n", day,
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
	fmt.Printf("business day %s is still open: the funding and the outbound payment are both dated %s\n", day, day)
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
	fmt.Printf("%s closed at %s, seal signed, unresolved expired holds %d (waited %s)\n", day,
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
