package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
)

// The narrated demo (make demo-full, docs/runbooks/services.md "The demo").
// It walks the same journeys as the smoke, with the same code, and adds what
// a reviewer wants to see: screening, a maker-checker change and the AML
// alert as staff see them (Keycloak sign-in, Kong, the staff API), and a
// customer token refused another customer's data through Kong. Each step is
// one line of narration, then the calls it makes and the system's answers.
// Where the demo does something the platform cannot do itself yet, it says
// so in a "stand-in:" line.

const demoSteps = 6

func section(n int, title string) { fmt.Printf("\n[%d/%d] %s\n", n, demoSteps, title) }

// say is one line of narration.
func say(f string, a ...any) { fmt.Printf("  "+f+"\n", a...) }

// standIn says what the demo does in place of something not built yet.
func standIn(f string, a ...any) { fmt.Printf("  stand-in: "+f+"\n", a...) }

// trim drops an enum value's type prefix: CUSTOMER_STATUS_ACTIVE -> ACTIVE.
func trim(v fmt.Stringer, prefix string) string { return strings.TrimPrefix(v.String(), prefix) }

// refusal is a gRPC error as code and, if it has one, its ErrorInfo reason.
func refusal(err error) string {
	st := status.Convert(err)
	out := st.Code().String()
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			out += " " + info.GetReason()
		}
	}
	return out
}

// staffPlane is the staff API through Kong, with each person's token.
type staffPlane struct {
	api    staffv1.StaffServiceClient
	tokens map[string]string
}

// as is ctx for a call by user (signing them in at Keycloak the first time).
func (s *staffPlane) as(ctx context.Context, user string) (context.Context, error) {
	tok, ok := s.tokens[user]
	if !ok {
		var err error
		if tok, err = staffLogin(ctx, user); err != nil {
			return nil, err
		}
		s.tokens[user] = tok
		step("keycloak: %s signed in (password + TOTP), access token for the staff API", user)
	}
	return withToken(ctx, tok), nil
}

func demo(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	settlement, err := env()
	if err != nil {
		return err
	}
	c, done, err := newClients()
	if err != nil {
		return err
	}
	defer done()
	kong, err := dialKong(staffHost)
	if err != nil {
		return err
	}
	defer func() { _ = kong.Close() }()
	staff := &staffPlane{api: staffv1.NewStaffServiceClient(kong), tokens: map[string]string{}}

	runID := uuid.NewString()[:8]
	st := &State{RunID: runID, Accounts: map[string]string{}, Subjects: map[string]string{}, CustomerIDs: map[string]string{}}
	fmt.Printf("Mizan demo, run %s. Synthetic data only. Every value printed is the running system's answer.\n", runID)
	fmt.Println("Lines starting with > are the calls made, each as the service or person that makes it in production.")

	// 1. Onboarding with screening, and a maker-checker change.
	section(1, "Onboarding with sanctions screening, and a maker-checker approval")
	say("Four people sign up. customers screens each against the sanctions and PEP lists (the repository's synthetic lists),")
	say("runs the ID check (a MOCK) and, once KYC is verified, opens a ledger account and IBAN.")
	names := []string{"Alpha", "Beta", "Gamma", "Delta"}
	cs := make([]*customer, len(names))
	for i, name := range names {
		if cs[i], err = onboard(ctx, c, "demo", runID, i, "Demo Customer "+name, name); err != nil {
			return err
		}
		st.Accounts[name], st.Subjects[name], st.CustomerIDs[name] = cs[i].account, cs[i].sub, cs[i].id
	}
	alpha, beta, gamma, delta := cs[0], cs[1], cs[2], cs[3]
	say("customers shows the screening result to staff only (a customer-facing caller is not told). compliance1 looks:")
	if err := staffCustomer(ctx, staff, "compliance1", alpha); err != nil {
		return err
	}
	say("A fifth applicant's name and date of birth are close to an entry on the synthetic UN list:")
	if err := screeningHit(ctx, c, staff, runID); err != nil {
		return err
	}
	say("Maker-checker: ops1 (operations) asks for a lower single-payment limit for Alpha. Nothing changes until a")
	say("supervisor approves; ops1 cannot approve it.")
	if err := makerChecker(ctx, staff, alpha, runID); err != nil {
		return err
	}

	// 2. Payments.
	section(2, "Payments in from another bank, an internal transfer, and an outbound payment over the rail")
	say("Everything that touches the rail settlement account happens in one business day D, so recon can match it later.")
	day, err := pickDay(ctx, c, 1)
	if err != nil {
		return err
	}
	st.BusinessDate = day
	if err := setRailDate(ctx, day); err != nil {
		return err
	}
	say("Another bank pays Alpha, Delta and Gamma over the rail. For each, the rail calls payments back with the pacs.008;")
	say("payments screens the payer, asks customers whose the IBAN is, credits the account and publishes payment.settled:")
	standIn("the demo plays the other bank, with that participant's certificate at the rail simulator. It reads the full")
	standIn("IBANs from the customers database: no API shows a customer their own IBAN unmasked yet.")
	if err := fund(ctx, c, st, map[*customer]int64{alpha: 100_000, gamma: 4_000_000, delta: 3_000_000}); err != nil {
		return err
	}
	say("The other bank also pays an IBAN no account has. Payments sends the money back and posts nothing:")
	if err := unknownIBAN(ctx, c, st, settlement); err != nil {
		return err
	}
	say("Balances before the transfer:")
	if err := balances(ctx, c, alpha, beta); err != nil {
		return err
	}
	say("Alpha pays Beta 250.00 AED (payments checks limits and fraud rules, then posts through the ledger):")
	t0, err := transfer(ctx, c, st, "demo", alpha, beta, 25_000, 0)
	if err != nil {
		return err
	}
	say("Balances after it:")
	if err := balances(ctx, c, alpha, beta); err != nil {
		return err
	}
	say("Alpha saves a payee at another bank; payments screens the name against the sanctions list:")
	payee, err := addPayee(ctx, c, alpha, "Demo", runID)
	if err != nil {
		return err
	}
	say("Alpha pays 100.00 AED to that payee at another bank: a ledger hold, a pacs.008 to the rail simulator, the")
	say("rail's pacs.002 back to payments, then the hold settles.")
	outbound, err := sendOutbound(ctx, c, st, alpha, payee, "demo")
	if err != nil {
		return err
	}
	if err := stillOpen(ctx, c, day); err != nil {
		return err
	}
	say("Balances after it (the rail settlement account is the bank's asset at the rail):")
	if err := balances(ctx, c, alpha); err != nil {
		return err
	}
	if err := balance(ctx, c, "rail settlement", settlement, -1); err != nil {
		return err
	}

	// 3. Cards.
	section(3, "A card authorised and captured through the card network")
	standIn("card issuance has no API yet: the demo issues the card the way the cards service does (the card vault")
	standIn("through OpenBao, then the card row) and loads it into the card network simulator.")
	say("cardnet sends ISO 8583 to the cards service, which holds and then settles through the ledger:")
	if err := cardJourney(ctx, c, alpha, runID); err != nil {
		return err
	}

	// 4. AML.
	section(4, "A structuring pattern raises an AML alert that staff can see")
	say("Gamma and Delta send Beta five transfers of 9,000.00 AED, each just under 10,000.00, within minutes:")
	transfers := []*paymentsv1.Payment{t0}
	for i, from := range []*customer{gamma, gamma, gamma, delta, delta} {
		pm, err := transfer(ctx, c, st, "demo", from, beta, structMinor, i+1)
		if err != nil {
			return err
		}
		transfers = append(transfers, pm)
	}
	say("Payments writes each settlement's payment.settled event to its outbox in the same transaction, and its")
	say("outbox publisher sends them to Kafka (payments.events.v1); nothing in the demo publishes for it.")
	pays := append(transfers, outbound)
	say("The AML service consumes the events, its rules raise the alert; analyst1 reads it in the staff API:")
	if _, err := staff.as(ctx, "analyst1"); err != nil {
		return err
	}
	if _, err := amlAlert(ctx, staff.alerts("analyst1"), "staff API through Kong, as analyst1", pays, beta); err != nil {
		return err
	}
	say("Balances now:")
	want := map[*customer]int64{alpha: 57_500, beta: 4_525_000, gamma: 1_300_000, delta: 1_200_000}
	for _, cu := range cs {
		if err := balance(ctx, c, cu.name, cu.account, want[cu]); err != nil {
			return err
		}
	}

	// 5, first half: D is still open; the eod job closes it.
	section(5, "End of day closes the business day; reconciliation matches the rail's statement")
	say("The ledger does not close D on its own: the end-of-day job runs the product engine for D, then closes D")
	say("and the ledger signs the day's seal.")
	if err := stillOpen(ctx, c, day); err != nil {
		return err
	}
	return writeState(st)
}

// balances prints the customers' balances as they are now.
func balances(ctx context.Context, c clients, cs ...*customer) error {
	for _, cu := range cs {
		if err := balance(ctx, c, cu.name, cu.account, -1); err != nil {
			return err
		}
	}
	return nil
}

// staffCustomer prints a customer as staff see it.
func staffCustomer(ctx context.Context, staff *staffPlane, user string, cu *customer) error {
	as, err := staff.as(ctx, user)
	if err != nil {
		return err
	}
	step("staff.GetCustomer (staff API through Kong, as %s): %s", user, cu.name)
	r, err := staff.api.GetCustomer(as, &staffv1.GetCustomerRequest{CustomerId: cu.id})
	if err != nil {
		return fmt.Errorf("staff GetCustomer: %w", err)
	}
	k := r.GetCustomer()
	outf("customer %s %s status=%s tier=%s kyc=%s screening=%s\n", k.GetId(), k.GetFullNameMasked(),
		trim(k.GetStatus(), "CUSTOMER_STATUS_"), k.GetTier(), trim(k.GetKycState(), "KYC_STATE_"),
		trim(k.GetScreeningStatus(), "SCREENING_STATUS_"))
	if k.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
		return fmt.Errorf("%s: screening %s, want CLEAR", cu.name, k.GetScreeningStatus())
	}
	return nil
}

// screeningHit onboards an applicant whose name and date of birth are near
// an entry of the synthetic UN list, then shows the case compliance gets.
// The case is left open for compliance to decide (in the console).
func screeningHit(ctx context.Context, c clients, staff *staffPlane, runID string) error {
	n, err := rand.Int(rand.Reader, big.NewInt(9_000_000))
	if err != nil {
		return err
	}
	sub := fmt.Sprintf("demo-%s-login-4", runID)
	const name = "Mohammed Tarvekh" // synthetic UN list entry: Mohammed Tarvekh, born 1971-03-14
	step("customers.CreateCustomer (as onboarding, customer:%s): %s, born 1971-03-14", sub, name)
	r, err := c.customers.CreateCustomer(actor(ctx, "x-mizan-actor", "customer:"+sub), &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("demo-%s-c4", runID), FullName: name,
		DateOfBirth: &date.Date{Year: 1971, Month: 3, Day: 14}, Nationality: "AE",
		Mobile:     fmt.Sprintf("+97150%07d", n.Int64()+1_000_000),
		Email:      fmt.Sprintf("demo.%s.4@example.ae", runID),
		EmiratesId: fmt.Sprintf("784-1971-%07d-1", n.Int64()+1_000_000),
	})
	if err != nil {
		return fmt.Errorf("CreateCustomer: %w", err)
	}
	id := r.GetCustomer().GetId()
	outf("customer %s status=%s (what the applicant's app is told)\n", id, trim(r.GetCustomer().GetStatus(), "CUSTOMER_STATUS_"))
	as, err := staff.as(ctx, "compliance1")
	if err != nil {
		return err
	}
	step("staff.ListScreeningCases (staff API through Kong, as compliance1): that customer")
	var cases []*customersv1.ScreeningCase
	err = poll(ctx, 15*time.Second, 500*time.Millisecond, func() (bool, string, error) {
		l, err := staff.api.ListScreeningCases(as, &staffv1.ListScreeningCasesRequest{CustomerId: id, PageSize: 10})
		if err != nil {
			return false, "", fmt.Errorf("staff ListScreeningCases: %w", err)
		}
		cases = l.GetCases()
		return len(cases) > 0, "no screening case for " + id, nil
	})
	if err != nil {
		return err
	}
	k := cases[0]
	outf("case %s state=%s band=%s score=%.2f list entry %s (%s)\n", k.GetId(), trim(k.GetState(), "SCREENING_CASE_STATE_"),
		trim(k.GetBand(), "SCREENING_BAND_"), k.GetScore(), k.GetListEntryId(), k.GetListVersion())
	say("The customer stays suspended until compliance confirms or dismisses the case; the demo leaves it open.")
	return nil
}

// makerChecker: ops1 requests a limit override for cu, ops1's own approval
// is refused, supervisor1 approves, and the limit applies.
func makerChecker(ctx context.Context, staff *staffPlane, cu *customer, runID string) error {
	const newLimit = 500_000 // 5,000.00 AED
	ops, err := staff.as(ctx, "ops1")
	if err != nil {
		return err
	}
	single := func(as context.Context) (*customersv1.Limit, error) {
		r, err := staff.api.GetCustomerLimits(as, &staffv1.GetCustomerLimitsRequest{CustomerId: cu.id})
		if err != nil {
			return nil, fmt.Errorf("staff GetCustomerLimits: %w", err)
		}
		for _, l := range r.GetLimits() {
			if l.GetKind() == customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT && l.GetCurrency() == "AED" {
				return l, nil
			}
		}
		return nil, errors.New("no AED single-payment limit")
	}
	step("staff.GetCustomerLimits (as ops1): %s's single-payment limit", cu.name)
	l, err := single(ops)
	if err != nil {
		return err
	}
	outf("single payment %s AED (tier %s, overridden=%t)\n", aed(l.GetAmountMinor()), aed(l.GetTierAmountMinor()), l.GetOverridden())

	step("staff.RequestCustomerChange (as ops1, the maker): single-payment limit -> %s AED", aed(newLimit))
	req, err := staff.api.RequestCustomerChange(ops, &staffv1.RequestCustomerChangeRequest{
		IdempotencyKey: "demo-" + runID + "-limit", CustomerId: cu.id, ReasonCode: "customer_request",
		Change: &staffv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{
			Kind: customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, Currency: "AED", AmountMinor: newLimit}}})
	if err != nil {
		return fmt.Errorf("staff RequestCustomerChange: %w", err)
	}
	ch := req.GetChange()
	outf("change %s kind=%s state=%s requested by %s, expires %s\n", ch.GetId(), trim(ch.GetKind(), "CHANGE_KIND_"),
		trim(ch.GetState(), "CHANGE_STATE_"), ch.GetRequestedBy(), ch.GetExpiresAt().AsTime().UTC().Format(time.RFC3339))

	step("staff.ApproveCustomerChange (as ops1, the maker): refused")
	_, err = staff.api.ApproveCustomerChange(ops, &staffv1.ApproveCustomerChangeRequest{ChangeId: ch.GetId()})
	if err == nil {
		return errors.New("ops1 approved their own change request")
	}
	outf("refused: %s (the staff API's role table: only a supervisor approves)\n", refusal(err))
	if status.Code(err) != codes.PermissionDenied {
		return fmt.Errorf("maker's approval: want PERMISSION_DENIED, got %s", refusal(err))
	}

	sup, err := staff.as(ctx, "supervisor1")
	if err != nil {
		return err
	}
	step("staff.ApproveCustomerChange (as supervisor1, the checker)")
	ap, err := staff.api.ApproveCustomerChange(sup, &staffv1.ApproveCustomerChangeRequest{ChangeId: ch.GetId()})
	if err != nil {
		return fmt.Errorf("staff ApproveCustomerChange: %w", err)
	}
	ch = ap.GetChange()
	outf("change %s state=%s decided by %s\n", ch.GetId(), trim(ch.GetState(), "CHANGE_STATE_"), ch.GetDecidedBy())

	step("staff.GetCustomerLimits (as ops1): %s's single-payment limit now", cu.name)
	if l, err = single(ops); err != nil {
		return err
	}
	outf("single payment %s AED (tier %s, overridden=%t)\n", aed(l.GetAmountMinor()), aed(l.GetTierAmountMinor()), l.GetOverridden())
	if l.GetAmountMinor() != newLimit || !l.GetOverridden() {
		return fmt.Errorf("limit after approval: %s overridden=%t, want %s overridden", aed(l.GetAmountMinor()), l.GetOverridden(), aed(newLimit))
	}
	return nil
}

// alerts lists structuring alerts through the staff API as user.
func (s *staffPlane) alerts(user string) alertLister {
	return func(ctx context.Context, customerID string) ([]*amlv1.Alert, error) {
		as, err := s.as(ctx, user)
		if err != nil {
			return nil, err
		}
		r, err := s.api.ListAlerts(as, &staffv1.ListAlertsRequest{Rule: "structuring", CustomerId: customerID, PageSize: 10})
		if err != nil {
			return nil, fmt.Errorf("staff ListAlerts: %w", err)
		}
		return r.GetAlerts(), nil
	}
}

// demoFinish runs after make demo-full has run the eod and recon jobs for D:
// their reports, then the refusal.
func demoFinish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	st, err := readState()
	if err != nil {
		return err
	}
	say("The end-of-day job's report for %s (the demo's book has no product contracts, so the product step posts nothing;", st.BusinessDate)
	say("make smoke shows a Wakala contract accruing profit):")
	if err := verifyEOD(st); err != nil {
		return err
	}
	say("The reconciliation job reads the rail's camt.053 statement for %s, payments and the ledger, and matches them:", st.BusinessDate)
	if err := verifyRecon(st); err != nil {
		return err
	}

	section(6, "A refusal: a customer's token cannot read another customer's data")
	say("Through Kong with a customer token (minted with the demo identity provider's key: Mizan does not build that")
	say("service) and the mobile app's API client key. Kong sets the actor from the token; customers and payments")
	say("then decide what that customer may see.")
	alpha, beta := st.CustomerIDs["Alpha"], st.Subjects["Beta"]
	if alpha == "" || beta == "" {
		return errors.New("state.json has no demo customers: run make demo-full")
	}
	conn, err := dialKong(apiHost)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	cust, pay := customersv1.NewCustomerServiceClient(conn), paymentsv1.NewPaymentServiceClient(conn)

	asAlpha, err := customerCtx(ctx, st.Subjects["Alpha"])
	if err != nil {
		return err
	}
	step("customers.GetCustomer through Kong, Alpha's token: Alpha's own record")
	g, err := cust.GetCustomer(asAlpha, &customersv1.GetCustomerRequest{CustomerId: alpha})
	if err != nil {
		return fmt.Errorf("own record, Alpha's token: %w", err)
	}
	outf("customer %s %s status=%s\n", g.GetCustomer().GetId(), g.GetCustomer().GetFullNameMasked(),
		trim(g.GetCustomer().GetStatus(), "CUSTOMER_STATUS_"))
	step("payments.ListPayments through Kong, Alpha's token: Alpha's own payments")
	lp, err := pay.ListPayments(asAlpha, &paymentsv1.ListPaymentsRequest{CustomerId: alpha})
	if err != nil {
		return fmt.Errorf("own payments, Alpha's token: %w", err)
	}
	outf("%d payments\n", len(lp.GetPayments()))

	asBeta, err := customerCtx(ctx, beta)
	if err != nil {
		return err
	}
	say("Now Beta's token asks for Alpha's record and Alpha's payments:")
	step("customers.GetCustomer through Kong, Beta's token: Alpha's record")
	_, err = cust.GetCustomer(asBeta, &customersv1.GetCustomerRequest{CustomerId: alpha})
	outf("refused: %s\n", refusal(err))
	if err == nil {
		return errors.New("refusal: Beta's token read Alpha's customer record")
	}
	step("payments.ListPayments through Kong, Beta's token: Alpha's payments")
	_, err = pay.ListPayments(asBeta, &paymentsv1.ListPaymentsRequest{CustomerId: alpha})
	outf("refused: %s\n", refusal(err))
	if err == nil {
		return errors.New("refusal: Beta's token listed Alpha's payments")
	}
	say("Both refused: neither answer carries any of Alpha's data.")
	return nil
}
