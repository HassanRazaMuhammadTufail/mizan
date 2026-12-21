// Command smoke drives the running local stack end to end (`make smoke`
// after `make up`). It runs on the compose network in the pinned Go
// container and presents certificates from .certs/, as the services that
// would make each call in production:
//
//  1. onboarding -> customers: create two customers and submit their KYC;
//     customers opens each one's ledger account (as "customers").
//  2. payments -> ledger: fund the first account with a payment_in from the
//     rail settlement account (standing in for an inbound payment, as the
//     ledger demo does).
//  3. api -> payments: an internal transfer from the first customer to the
//     second.
//  4. A saved, screened payee for the first customer, written through the
//     payments store as the api service would (there is no AddPayee RPC
//     yet), then api -> payments: an outbound payment over the rail
//     simulator, polled until the rail's pacs.002 settles it. Its pacs.008
//     names the customer (KYC-verified in step 2) as debtor, from
//     customers GetPaymentOriginator, not the bank (issue #128).
//  5. payments -> ledger: the balances of both accounts and of the
//     settlement account.
//
// Every run uses new customers and keys, so it can be repeated. Synthetic
// data only.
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
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

const otherBankBIC = "FKRLAEA0XXX" // the payee's bank on the rail

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "smoke: FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("\nsmoke: OK")
}

// dial opens a mutual-TLS connection to addr presenting the certificate of
// service as, verifying the server's certificate names server.
func dial(as, addr, server string) (*grpc.ClientConn, error) {
	cfg, err := mtls.ClientConfig(mtls.Files{Cert: "/certs/" + as + ".crt", Key: "/certs/" + as + ".key", CA: "/certs/ca.crt"}, server)
	if err != nil {
		return nil, err
	}
	return grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
}

func actor(ctx context.Context, kv ...string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, kv...)
}

func step(f string, a ...any) { fmt.Printf("\n== "+f+"\n", a...) }

func run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	settlement := os.Getenv("RAIL_SETTLEMENT_ACCOUNT_ID")
	if settlement == "" {
		return errors.New("RAIL_SETTLEMENT_ACCOUNT_ID is not set (make payments-env)")
	}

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
	customers := customersv1.NewCustomerServiceClient(onb)
	payments := paymentsv1.NewPaymentServiceClient(api)
	ledger := ledgerv1.NewLedgerServiceClient(led)

	runID := uuid.NewString()[:8]
	sys := actor(ctx, "x-mizan-actor", "system:smoke")

	// 1. Two customers, KYC verified, one ledger account each.
	names := []string{"Smoke Tester Alpha", "Smoke Tester Beta"}
	cust := make([]string, 2)
	acct := make([]string, 2)
	// Each customer's login subject, as the customer token's sub. Kong
	// forwards customer:<sub>; it is not the customer id. CreateCustomer as
	// that actor binds it to the new customer, and every later customer
	// call carries the same subject (issue #123).
	subs := make([]string, 2)
	for i, name := range names {
		n, err := rand.Int(rand.Reader, big.NewInt(9_000_000))
		if err != nil {
			return err
		}
		subs[i] = fmt.Sprintf("smoke-%s-login-%d", runID, i)
		step("customers.CreateCustomer (as onboarding, customer:%s): %s", subs[i], name)
		c, err := customers.CreateCustomer(actor(ctx, "x-mizan-actor", "customer:"+subs[i]), &customersv1.CreateCustomerRequest{
			IdempotencyKey: fmt.Sprintf("smoke-%s-c%d", runID, i), FullName: name,
			DateOfBirth: &date.Date{Year: 1991, Month: 3, Day: int32(10 + i)}, Nationality: "AE",
			Mobile:     fmt.Sprintf("+97150%07d", n.Int64()+1_000_000),
			Email:      fmt.Sprintf("smoke.%s.%d@example.ae", runID, i),
			EmiratesId: fmt.Sprintf("784-1991-%07d-1", n.Int64()+1_000_000),
		})
		if err != nil {
			return fmt.Errorf("CreateCustomer: %w", err)
		}
		cust[i] = c.GetCustomer().GetId()
		fmt.Printf("customer %s status=%s screening=%s name=%s\n", cust[i], c.GetCustomer().GetStatus(),
			c.GetCustomer().GetScreeningStatus(), c.GetCustomer().GetFullNameMasked())

		step("customers.SubmitKyc (as onboarding): %s", cust[i])
		k, err := customers.SubmitKyc(sys, &customersv1.SubmitKycRequest{
			IdempotencyKey: fmt.Sprintf("smoke-%s-k%d", runID, i), CustomerId: cust[i],
			Method:            customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK,
			DocumentExpiresOn: &date.Date{Year: 2030, Month: 6, Day: 30},
		})
		if err != nil {
			return fmt.Errorf("SubmitKyc: %w", err)
		}
		accounts := k.GetAccounts()
		for try := 0; len(accounts) == 0 && try < 30; try++ {
			time.Sleep(time.Second)
			s, err := customers.GetKycStatus(sys, &customersv1.GetKycStatusRequest{CustomerId: cust[i]})
			if err != nil {
				return fmt.Errorf("GetKycStatus: %w", err)
			}
			accounts = s.GetAccounts()
		}
		if len(accounts) == 0 {
			return fmt.Errorf("customer %s has no ledger account after KYC", cust[i])
		}
		acct[i] = accounts[0].GetLedgerAccountId()
		fmt.Printf("kyc=%s ledger account %s iban=%s product=%s\n", k.GetRecord().GetState(), acct[i],
			accounts[0].GetIbanMasked(), accounts[0].GetProductCode())
	}

	// 2. Fund the first account: 1,000.00 AED in from the rail.
	step("ledger.Post (as payments): payment_in 1000.00 AED -> %s", acct[0])
	p, err := ledger.Post(sys, &ledgerv1.PostRequest{IdempotencyKey: "smoke-" + runID + "-fund", Code: "payment_in",
		Description: "Smoke funding", ExternalRef: "smoke-" + runID, CounterpartyRef: "AE07****0001",
		Entries: []*ledgerv1.Entry{
			{AccountId: settlement, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: 100_000, Currency: "AED"},
			{AccountId: acct[0], Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: 100_000, Currency: "AED"},
		}})
	if err != nil {
		return fmt.Errorf("ledger post: %w", err)
	}
	fmt.Printf("ledger transaction %s\n", p.GetId())

	// 3. Internal transfer, on the first customer's behalf.
	asCustomer := actor(ctx, "x-mizan-actor", "customer:"+subs[0], "x-mizan-client-id", "smoke")
	step("payments.CreateInternalTransfer (as api, customer:%s for %s): 250.00 AED -> %s", subs[0], cust[0], acct[1])
	tr, err := payments.CreateInternalTransfer(asCustomer, &paymentsv1.CreateInternalTransferRequest{
		IdempotencyKey: "smoke-" + runID + "-xfer", CustomerId: cust[0], DebtorAccountId: acct[0],
		Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: acct[1]},
		AmountMinor: 25_000, Currency: "AED", Reference: "smoke transfer"})
	if err != nil {
		return fmt.Errorf("CreateInternalTransfer: %w", err)
	}
	fmt.Printf("payment %s state=%s ledger txn=%s\n", tr.GetPayment().GetId(), tr.GetPayment().GetState(), tr.GetPayment().GetLedgerTransactionId())

	// The customer id is not a login subject: as an actor it is nobody.
	step("payments.GetPayment (as api, customer:<customer id>): refused, the actor is not a login subject")
	_, err = payments.GetPayment(actor(ctx, "x-mizan-actor", "customer:"+cust[0], "x-mizan-client-id", "smoke"),
		&paymentsv1.GetPaymentRequest{PaymentId: tr.GetPayment().GetId()})
	if status.Code(err) != codes.NotFound {
		return fmt.Errorf("GetPayment with the customer id as actor: want NOT_FOUND, got %s", status.Code(err))
	}
	fmt.Printf("refused: %s\n", status.Code(err))

	// 4. A screened payee at the other bank, then an outbound payment.
	payee, err := addPayee(ctx, uuid.MustParse(cust[0]), runID)
	if err != nil {
		return err
	}
	// With a cooling-off set (PAYEE_COOLING_OFF, the same variable the
	// payments service reads), the new payee must be refused first, then
	// paid once the wait is over.
	if coolOff, err := coolingOff(); err != nil {
		return err
	} else if coolOff > 0 {
		step("payments.CreateOutboundPayment straight away: refused, payee cooling-off %s", coolOff)
		_, err := payments.CreateOutboundPayment(asCustomer, &paymentsv1.CreateOutboundPaymentRequest{
			IdempotencyKey: "smoke-" + runID + "-out-early", CustomerId: cust[0], DebtorAccountId: acct[0],
			PayeeId: payee.String(), AmountMinor: 10_000, Currency: "AED", Reference: "smoke outbound early"})
		info := paymentserr.Info(err)
		want := strings.TrimPrefix(paymentsv1.ErrorReason_ERROR_REASON_PAYEE_COOLING_OFF.String(), "ERROR_REASON_")
		if status.Code(err) != codes.FailedPrecondition || info.GetReason() != want {
			return fmt.Errorf("payment to a new payee: want FAILED_PRECONDITION %s, got %s %s", want, status.Code(err), info.GetReason())
		}
		fmt.Printf("refused: %s %s, available_at=%s\n", status.Code(err), info.GetReason(), info.GetMetadata()["available_at"])
		fmt.Printf("waiting %s for the cooling-off to end\n", coolOff+time.Second)
		time.Sleep(coolOff + time.Second)
	}

	step("payments.CreateOutboundPayment (as api, customer:%s): 100.00 AED -> payee %s over the rail", subs[0], payee)
	out, err := payments.CreateOutboundPayment(asCustomer, &paymentsv1.CreateOutboundPaymentRequest{
		IdempotencyKey: "smoke-" + runID + "-out", CustomerId: cust[0], DebtorAccountId: acct[0],
		PayeeId: payee.String(), AmountMinor: 10_000, Currency: "AED", Reference: "smoke outbound"})
	if err != nil {
		return fmt.Errorf("CreateOutboundPayment: %w", err)
	}
	pay := out.GetPayment()
	fmt.Printf("payment %s state=%s uetr=%s\n", pay.GetId(), pay.GetState(), pay.GetUetr())
	for try := 0; pay.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED && try < 60; try++ {
		switch pay.GetState() {
		case paymentsv1.PaymentState_PAYMENT_STATE_REJECTED, paymentsv1.PaymentState_PAYMENT_STATE_VOIDED:
			return fmt.Errorf("outbound payment ended %s (%s %s)", pay.GetState(), pay.GetRejectReason(), pay.GetRailReasonCode())
		}
		time.Sleep(500 * time.Millisecond)
		g, err := payments.GetPayment(asCustomer, &paymentsv1.GetPaymentRequest{PaymentId: pay.GetId()})
		if err != nil {
			return fmt.Errorf("GetPayment: %w", err)
		}
		pay = g.GetPayment()
	}
	fmt.Printf("payment %s state=%s counterparty=%s %s at %s hold=%s settle txn=%s\n", pay.GetId(), pay.GetState(),
		pay.GetCounterpartyNameMasked(), pay.GetCounterpartyIbanMasked(), pay.GetCounterpartyAgentBic(),
		pay.GetLedgerHoldId(), pay.GetLedgerTransactionId())
	if pay.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_SETTLED {
		return fmt.Errorf("outbound payment is %s, not SETTLED, after 30s", pay.GetState())
	}

	// 5. Balances. Expected: A 1000 - 250 - 100 = 650.00, B 250.00.
	step("ledger.GetAccount (as payments): balances")
	want := map[string]int64{acct[0]: 65_000, acct[1]: 25_000}
	for _, id := range []string{acct[0], acct[1], settlement} {
		var a *ledgerv1.Account
		for try := 0; try < 20; try++ { // balances lag the worker by up to one cycle
			if a, err = ledger.GetAccount(sys, &ledgerv1.GetAccountRequest{AccountId: id}); err != nil {
				return fmt.Errorf("GetAccount: %w", err)
			}
			if w, ok := want[id]; !ok || a.GetPostedBalanceMinor() == w {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		fmt.Printf("%-40s posted=%10s pending=%8s available=%10s\n", a.GetCode(), aed(a.GetPostedBalanceMinor()),
			aed(a.GetPendingBalanceMinor()), aed(a.GetAvailableBalanceMinor()))
		if w, ok := want[id]; ok && a.GetPostedBalanceMinor() != w {
			return fmt.Errorf("%s posted balance %s, want %s", a.GetCode(), aed(a.GetPostedBalanceMinor()), aed(w))
		}
	}
	return nil
}

// addPayee saves a payee for the customer at the other bank and records a
// clear screening result, through the payments store with the payments app
// login, as the api service (AddPayee) and payments' screening would.
func addPayee(ctx context.Context, cid uuid.UUID, runID string) (uuid.UUID, error) {
	dsn, err := os.ReadFile("/run/secrets/payments_database_url")
	if err != nil {
		return uuid.Nil, err
	}
	pool, err := db.Open(ctx, db.Config{DSN: string(dsn[:len(dsn)-1]), MaxConns: 2})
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

func aed(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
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
