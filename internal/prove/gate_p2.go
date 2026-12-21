package prove

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
)

// Synthetic people, none real. The listed ones match entries of the
// published synthetic fixture (internal/screening/testdata).
const (
	namePotential = "Mohammed Tarvekh"        // two of three tokens of UN 1001, date of birth matches
	namePEP       = "Salim Ardovane Quiretti" // PEP 3001 in full
	nameListed    = "Rashid Omran Altamimi"   // clean at onboarding, listed later by the scenario
)

var (
	dobUN1001 = &date.Date{Year: 1971, Month: 3, Day: 14}
	dobPEP    = &date.Date{Year: 1962, Month: 4, Day: 18}
	dobOrd    = &date.Date{Year: 1992, Month: 5, Day: 5}
	// Clean synthetic names, none on the lists.
	cleanNames = []string{"Noura Haddad Alsuwaidi", "Yousef Darwish Alnuaimi", "Amal Fikri Alshamsi",
		"Bilal Qasim Almazrouei", "Sara Mahfouz Aldhaheri", "Hamdan Jaber Alfalasi", "Latifa Nasser Alketbi"}
)

const (
	staffMaker   = "user:prove-maker"
	staffChecker = "user:prove-checker"
)

func (sv *Services) cctx(ctx context.Context, caller, actor string) (customersv1.CustomerServiceClient, context.Context) {
	return sv.cust[caller], withActor(ctx, actor)
}

// newCustomer creates a customer through onboarding as the signed-in
// person, customer:<login subject>, as Kong relays it, so the subject is
// bound to the new customer (issue #123).
func (sv *Services) newCustomer(ctx context.Context, name string, dob *date.Date) (uuid.UUID, *customersv1.Customer, error) {
	n := sv.seq.Add(1)
	sub := fmt.Sprintf("%s-login-%d", sv.prefix, n)
	c, cx := sv.cctx(ctx, "onboarding", "customer:"+sub)
	r, err := c.CreateCustomer(cx, &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("%s-create-%d", sv.prefix, n), FullName: name, DateOfBirth: dob, Nationality: "AE",
		Mobile: fmt.Sprintf("+9715%08d", n), Email: fmt.Sprintf("prove%d@example.ae", n),
		EmiratesId: fmt.Sprintf("784-1990-%07d-1", n),
	})
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("create customer: %w", err)
	}
	id, err := uuid.Parse(r.GetCustomer().GetId())
	if err == nil {
		sv.subjects.Store(id, sub)
	}
	return id, r.GetCustomer(), err
}

// customerActor is the actor Kong forwards for a customer the gate created:
// their login subject. Any other id gets a subject bound to nobody.
func (sv *Services) customerActor(cid uuid.UUID) string {
	if sub, ok := sv.subjects.Load(cid); ok {
		return "customer:" + sub.(string)
	}
	return "customer:" + sv.prefix + "-unbound"
}

func (sv *Services) cleanName() string {
	return cleanNames[int(sv.seq.Load())%len(cleanNames)]
}

func kycReq(key string, cid uuid.UUID) *customersv1.SubmitKycRequest {
	exp := time.Now().AddDate(3, 0, 0)
	return &customersv1.SubmitKycRequest{IdempotencyKey: key, CustomerId: cid.String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK,
		DocumentExpiresOn: &date.Date{Year: int32(exp.Year()), Month: int32(exp.Month()), Day: int32(exp.Day())}} //nolint:gosec // calendar fields
}

func (sv *Services) submitKyc(ctx context.Context, key string, cid uuid.UUID) (*customersv1.SubmitKycResponse, error) {
	// As the customer, as Kong relays it: onboarding acts only for a
	// customer actor (#169 item 3).
	c, cx := sv.cctx(ctx, "onboarding", sv.customerActor(cid))
	return c.SubmitKyc(cx, kycReq(key, cid))
}

func (sv *Services) staffView(ctx context.Context, cid uuid.UUID) (*customersv1.Customer, error) {
	c, cx := sv.cctx(ctx, "console", staffMaker)
	r, err := c.GetCustomer(cx, &customersv1.GetCustomerRequest{CustomerId: cid.String()})
	return r.GetCustomer(), err
}

// ledgerAccounts is what the ledger holds for a customer, read as its
// auditor: ids, codes and statuses.
type ledgerAcct struct{ ID, Code, Status, Reason, Class string }

func (sv *Services) ledgerAccountsOf(ctx context.Context, cid uuid.UUID) ([]ledgerAcct, error) {
	rows, err := sv.LedgerAuditor.Query(ctx, `SELECT id::text, code, status::text, status_reason::text, account_class::text
		FROM ledger.accounts WHERE customer_id = $1 ORDER BY code`, cid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ledgerAcct
	for rows.Next() {
		var a ledgerAcct
		if err := rows.Scan(&a.ID, &a.Code, &a.Status, &a.Reason, &a.Class); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// fund credits a customer account from the funding settlement account.
func (sv *Services) fund(ctx context.Context, acct string, amount int64) error {
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	_, err := sv.ledgerMoney.Post(c, &ledgerv1.PostRequest{
		IdempotencyKey: fmt.Sprintf("%s-fund-%d", sv.prefix, sv.seq.Add(1)), Code: "payment_in", Description: "prove gate funding",
		Entries: []*ledgerv1.Entry{
			{AccountId: sv.funding.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: amount, Currency: currency},
			{AccountId: acct, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: amount, Currency: currency},
		},
	})
	return err
}

// ledgerTransfer tries to move money out of acct in the ledger directly, as
// payments would, to see what the ledger itself allows.
func (sv *Services) ledgerTransfer(ctx context.Context, from, to string, amount int64) error {
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	_, err := sv.ledgerMoney.Post(c, &ledgerv1.PostRequest{
		IdempotencyKey: fmt.Sprintf("%s-try-%d", sv.prefix, sv.seq.Add(1)), Code: "transfer", Description: "prove gate transfer",
		Entries: []*ledgerv1.Entry{
			{AccountId: from, Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: amount, Currency: currency},
			{AccountId: to, Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: amount, Currency: currency},
		},
	})
	return err
}

// verifiedCustomer creates a clean (or named) customer, verifies KYC and
// funds the opened account; it returns the customer and account ids.
func (sv *Services) verifiedCustomer(ctx context.Context, name string, fund int64) (uuid.UUID, string, error) {
	if name == "" {
		name = sv.cleanName()
	}
	cid, _, err := sv.newCustomer(ctx, name, dobOrd)
	if err != nil {
		return uuid.Nil, "", err
	}
	r, err := sv.submitKyc(ctx, "kyc-"+cid.String(), cid)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("kyc: %w", err)
	}
	if len(r.GetAccounts()) != 1 {
		return uuid.Nil, "", fmt.Errorf("kyc opened %d accounts", len(r.GetAccounts()))
	}
	acct := r.GetAccounts()[0].GetLedgerAccountId()
	if fund > 0 {
		if err := sv.fund(ctx, acct, fund); err != nil {
			return uuid.Nil, "", fmt.Errorf("fund: %w", err)
		}
	}
	return cid, acct, nil
}

// onboardingObs is what onboarding left for one customer.
type onboardingObs struct {
	kycState       customersv1.KycState
	kycAccounts    []*customersv1.CustomerAccount
	customerStatus customersv1.CustomerStatus
	ledger         []ledgerAcct
}

func (sv *Services) observeOnboarding(ctx context.Context, cid uuid.UUID) (onboardingObs, error) {
	var o onboardingObs
	c, cx := sv.cctx(ctx, "console", staffMaker)
	k, err := c.GetKycStatus(cx, &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
	if err != nil {
		return o, fmt.Errorf("kyc status: %w", err)
	}
	o.kycState, o.kycAccounts = k.GetState(), k.GetAccounts()
	v, err := sv.staffView(ctx, cid)
	if err != nil {
		return o, err
	}
	o.customerStatus = v.GetStatus()
	o.ledger, err = sv.ledgerAccountsOf(ctx, cid)
	return o, err
}

// checkOnboarded is the onboarding scenario's check: verified, active, one
// account in the customers service which is the one active customer
// account the ledger holds for them.
func checkOnboarded(s *sc, cid uuid.UUID, o onboardingObs) {
	s.check("KYC verified", "", o.kycState == customersv1.KycState_KYC_STATE_VERIFIED, "KYC state %s", o.kycState)
	s.check("customer active", "", o.customerStatus == customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE, "status %s", o.customerStatus)
	s.check("one account recorded by customers", "I3", len(o.kycAccounts) == 1, "%d accounts", len(o.kycAccounts))
	ok := len(o.ledger) == 1
	s.check("one ledger account for the customer", "I3", ok, "ledger has %d accounts for the customer", len(o.ledger))
	if !ok || len(o.kycAccounts) != 1 {
		return
	}
	l := o.ledger[0]
	s.check("the recorded account is the ledger's", "", l.ID == o.kycAccounts[0].GetLedgerAccountId(),
		"customers says %s, ledger has %s", o.kycAccounts[0].GetLedgerAccountId(), l.ID)
	s.check("ledger account active, customer class, coded for the customer", "",
		l.Status == "active" && l.Class == "customer" && l.Code == "cust:"+cid.String()+":AED", "%+v", l)
}

func scenarioOnboarding(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	cid, shown, err := sv.newCustomer(ctx, sv.cleanName(), dobOrd)
	if err != nil {
		return nil, "", err
	}
	s.check("created pending", "", shown.GetStatus() == customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING, "status %s", shown.GetStatus())
	before, err := sv.ledgerAccountsOf(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	s.check("no ledger account before KYC", "", len(before) == 0, "%d accounts", len(before))
	key := "kyc-" + cid.String()
	r, err := sv.submitKyc(ctx, key, cid)
	if err != nil {
		return nil, "", fmt.Errorf("kyc: %w", err)
	}
	s.check("SubmitKyc answers verified with one account", "", r.GetRecord().GetState() == customersv1.KycState_KYC_STATE_VERIFIED &&
		len(r.GetAccounts()) == 1, "%s, %d accounts", r.GetRecord().GetState(), len(r.GetAccounts()))
	// A retry of the same request is answered from the record, opening nothing.
	again, err := sv.submitKyc(ctx, key, cid)
	s.check("SubmitKyc retried with the same key: same answer, nothing new", "I4", err == nil &&
		len(again.GetAccounts()) == 1 && len(r.GetAccounts()) == 1 &&
		again.GetAccounts()[0].GetLedgerAccountId() == r.GetAccounts()[0].GetLedgerAccountId(), "%v %v", again.GetAccounts(), err)
	o, err := sv.observeOnboarding(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	checkOnboarded(s, cid, o)
	// Money can reach the account and the customer can pay from it.
	if len(o.ledger) == 1 {
		err := sv.fund(ctx, o.ledger[0].ID, 10_000)
		s.check("the opened account takes money", "", err == nil, "%v", err)
	}

	// Control: the same check over a customer whose ID check is rejected.
	rcid, _, err := sv.newCustomer(ctx, sv.cleanName(), dobOrd)
	if err != nil {
		return nil, "", err
	}
	sv.rejectID[rcid] = "id_mismatch"
	if _, err := sv.submitKyc(ctx, "kyc-"+rcid.String(), rcid); err != nil {
		return nil, "", fmt.Errorf("kyc (rejected): %w", err)
	}
	ro, err := sv.observeOnboarding(ctx, rcid)
	if err != nil {
		return nil, "", err
	}
	s.check("a rejected ID check opens no ledger account", "", len(ro.ledger) == 0 && ro.kycState == customersv1.KycState_KYC_STATE_REJECTED,
		"%s, %d ledger accounts", ro.kycState, len(ro.ledger))
	return control("the onboarded check over a customer whose ID check was rejected", func(c *sc) { checkOnboarded(c, rcid, ro) }), "", nil
}

// screeningCase returns a customer's only screening case, as the console
// sees it.
func (sv *Services) screeningCases(ctx context.Context, cid uuid.UUID) ([]*customersv1.ScreeningCase, error) {
	c, cx := sv.cctx(ctx, "console", staffMaker)
	r, err := c.ListScreeningCases(cx, &customersv1.ListScreeningCasesRequest{CustomerId: cid.String()})
	return r.GetCases(), err
}

// checkProceeds is the clear outcome: screened clear, verified, active,
// one active ledger account.
func checkProceeds(s *sc, staff *customersv1.Customer, kyc *customersv1.SubmitKycResponse, ledger []ledgerAcct) {
	s.check("screened clear", "", staff.GetScreeningStatus() == customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR, "%s", staff.GetScreeningStatus())
	s.check("active after KYC", "", staff.GetStatus() == customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE, "%s", staff.GetStatus())
	s.check("KYC opened one account", "", len(kyc.GetAccounts()) == 1, "%d", len(kyc.GetAccounts()))
	s.check("one active ledger account", "", len(ledger) == 1 && ledger[0].Status == "active", "%+v", ledger)
}

func scenarioScreening(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	type person struct {
		cid   uuid.UUID
		kyc   *customersv1.SubmitKycResponse
		staff *customersv1.Customer
		led   []ledgerAcct
		cases []*customersv1.ScreeningCase
	}
	onboard := func(name string, dob *date.Date) (person, error) {
		var p person
		var err error
		if p.cid, _, err = sv.newCustomer(ctx, name, dob); err != nil {
			return p, err
		}
		if p.kyc, err = sv.submitKyc(ctx, "kyc-"+p.cid.String(), p.cid); err != nil {
			return p, fmt.Errorf("kyc: %w", err)
		}
		if p.staff, err = sv.staffView(ctx, p.cid); err != nil {
			return p, err
		}
		if p.led, err = sv.ledgerAccountsOf(ctx, p.cid); err != nil {
			return p, err
		}
		p.cases, err = sv.screeningCases(ctx, p.cid)
		return p, err
	}
	clean, err := onboard(sv.cleanName(), dobOrd)
	if err != nil {
		return nil, "", err
	}
	checkProceeds(s, clean.staff, clean.kyc, clean.led)
	s.check("clear: no case", "", len(clean.cases) == 0, "%d cases", len(clean.cases))

	pot, err := onboard(namePotential, dobUN1001)
	if err != nil {
		return nil, "", err
	}
	s.check("potential match: suspended", "", pot.staff.GetStatus() == customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED &&
		pot.staff.GetScreeningStatus() == customersv1.ScreeningStatus_SCREENING_STATUS_POTENTIAL_MATCH, "%s %s", pot.staff.GetStatus(), pot.staff.GetScreeningStatus())
	s.check("potential match: one open case against UN 1001", "", len(pot.cases) == 1 &&
		pot.cases[0].GetState() == customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN && pot.cases[0].GetListEntryId() == "1001", "%v", pot.cases)
	s.check("potential match: KYC opens no account, in customers or the ledger", "", len(pot.kyc.GetAccounts()) == 0 && len(pot.led) == 0,
		"%d / %d", len(pot.kyc.GetAccounts()), len(pot.led))

	pep, err := onboard(namePEP, dobPEP)
	if err != nil {
		return nil, "", err
	}
	s.check("PEP: flagged for enhanced due diligence, no sanctions case", "", pep.staff.GetEnhancedDueDiligence() && len(pep.cases) == 0,
		"edd=%v cases=%d", pep.staff.GetEnhancedDueDiligence(), len(pep.cases))
	checkProceeds(s, pep.staff, pep.kyc, pep.led)

	// Listed later: clean and funded at onboarding, then the list changes.
	lcid, lacct, err := sv.verifiedCustomer(ctx, nameListed, 50_000)
	if err != nil {
		return nil, "", err
	}
	_, other, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return nil, "", err
	}
	s.check("listed-later: pays while clean", "", sv.ledgerTransfer(ctx, lacct, other, 100) == nil, "")
	if err := listIndividual(sv.listFiles.UN, 9301, "Rashid", "Omran", "Altamimi", "1992-05-05"); err != nil {
		return nil, "", err
	}
	changed, err := sv.lists.Reload()
	if err != nil || !changed {
		return nil, "", fmt.Errorf("list reload: changed=%v %w", changed, err)
	}
	st, err := sv.CustomersSvc.RescreenAll(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("rescreen: %w", err)
	}
	s.check("rescreen finds the newly listed customer", "", st.NewCases >= 1, "%+v", st)
	led, err := sv.ledgerAccountsOf(ctx, lcid)
	if err != nil {
		return nil, "", err
	}
	s.check("potential match after rescreen: ledger account debit-blocked", "", len(led) == 1 && led[0].Status == "debit_blocked", "%+v", led)
	err = sv.ledgerTransfer(ctx, lacct, other, 100)
	s.check("the ledger refuses a debit from it", "", ledgererr.Reason(err) == "ACCOUNT_NOT_ACTIVE", "%v", err)
	cases, err := sv.screeningCases(ctx, lcid)
	if err != nil || len(cases) != 1 {
		return nil, "", fmt.Errorf("listed customer cases: %d %w", len(cases), err)
	}
	// A system actor may not decide; a person confirms.
	c, cx := sv.cctx(ctx, "console", "system:prove-job")
	_, err = c.ResolveScreeningMatch(cx, &customersv1.ResolveScreeningMatchRequest{CaseId: cases[0].GetId(), Decision: customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM})
	s.check("a system actor cannot confirm a match", "", status.Code(err) == codes.PermissionDenied, "%v", err)
	c, cx = sv.cctx(ctx, "console", staffMaker)
	done, err := c.ResolveScreeningMatch(cx, &customersv1.ResolveScreeningMatchRequest{CaseId: cases[0].GetId(), Decision: customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM})
	s.check("a person confirms the match", "", err == nil && done.GetScreeningCase().GetState() == customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED,
		"%v %v", done, err)
	led, err = sv.ledgerAccountsOf(ctx, lcid)
	if err != nil {
		return nil, "", err
	}
	s.check("confirmed match: ledger account frozen for sanctions", "", len(led) == 1 && led[0].Status == "frozen" && led[0].Reason == "sanctions", "%+v", led)
	err = sv.ledgerTransfer(ctx, lacct, other, 100)
	s.check("the ledger refuses a debit from the frozen account", "", ledgererr.Reason(err) == "ACCOUNT_NOT_ACTIVE", "%v", err)
	if v, err := sv.staffView(ctx, lcid); err == nil {
		s.check("confirmed match: customer suspended, screening confirmed", "", v.GetStatus() == customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED &&
			v.GetScreeningStatus() == customersv1.ScreeningStatus_SCREENING_STATUS_CONFIRMED_MATCH, "%s %s", v.GetStatus(), v.GetScreeningStatus())
	}

	return control("the clear-outcome check over the potential-match customer", func(c *sc) { checkProceeds(c, pot.staff, pot.kyc, pot.led) }), "", nil
}

// listIndividual appends an individual to a UN-format list file.
func listIndividual(path string, id int, first, second, third, dob string) error {
	b, err := os.ReadFile(path) //nolint:gosec // the harness's own copy of the fixture
	if err != nil {
		return err
	}
	add := fmt.Sprintf(`<INDIVIDUAL><DATAID>%d</DATAID><FIRST_NAME>%s</FIRST_NAME><SECOND_NAME>%s</SECOND_NAME>`+
		`<THIRD_NAME>%s</THIRD_NAME><INDIVIDUAL_DATE_OF_BIRTH><TYPE_OF_DATE>EXACT</TYPE_OF_DATE><DATE>%s</DATE>`+
		`</INDIVIDUAL_DATE_OF_BIRTH></INDIVIDUAL>`, id, first, second, third, dob)
	out := strings.Replace(string(b), "</INDIVIDUALS>", add+"</INDIVIDUALS>", 1)
	if out == string(b) {
		return errors.New("prove: no INDIVIDUALS element in the UN list")
	}
	return os.WriteFile(path, []byte(out), 0o600) //nolint:gosec // the harness's own copy of the fixture
}

func (sv *Services) singleLimit(ctx context.Context, cid uuid.UUID) (*customersv1.Limit, error) {
	c, cx := sv.cctx(ctx, "payments", "system:payments")
	r, err := c.GetCustomerLimits(cx, &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
	if err != nil {
		return nil, err
	}
	for _, l := range r.GetLimits() {
		if l.GetKind() == customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT {
			return l, nil
		}
	}
	return nil, errors.New("no single-payment limit")
}

// checkSelfApprovalRefused is the maker-checker check over one approval
// attempt by the maker.
func checkSelfApprovalRefused(s *sc, err error, after *customersv1.Limit, before int64) {
	s.check("the maker's approval is refused SAME_MAKER_AND_CHECKER", "", status.Code(err) == codes.PermissionDenied &&
		customerserr.Reason(err) == "SAME_MAKER_AND_CHECKER", "%v", err)
	s.check("nothing applied", "", after.GetAmountMinor() == before && !after.GetOverridden(), "limit %d overridden=%v", after.GetAmountMinor(), after.GetOverridden())
}

func scenarioMakerChecker(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	cid, _, err := sv.verifiedCustomer(ctx, "", 0)
	if err != nil {
		return nil, "", err
	}
	before, err := sv.singleLimit(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	want := before.GetAmountMinor() + 1_000_000
	req := &customersv1.RequestCustomerChangeRequest{IdempotencyKey: sv.prefix + "-chg-" + cid.String(), CustomerId: cid.String(), ReasonCode: "salary_customer",
		Change: &customersv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{
			Kind: customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, Currency: currency, AmountMinor: want}}}
	c, cx := sv.cctx(ctx, "console", staffMaker)
	r, err := c.RequestCustomerChange(cx, req)
	if err != nil {
		return nil, "", fmt.Errorf("request change: %w", err)
	}
	chg := r.GetChange()
	s.check("requested: pending, maker recorded", "", chg.GetState() == customersv1.ChangeState_CHANGE_STATE_PENDING && chg.GetRequestedBy() == staffMaker, "%v", chg)
	// Only the console, and only people, may decide.
	oc, ocx := sv.cctx(ctx, "onboarding", staffChecker)
	_, err = oc.ApproveCustomerChange(ocx, &customersv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	s.check("another service cannot approve (RPC_NOT_ALLOWED)", "", status.Code(err) == codes.PermissionDenied && customerserr.Reason(err) == "RPC_NOT_ALLOWED", "%v", err)
	jc, jcx := sv.cctx(ctx, "console", "system:prove-job")
	_, err = jc.ApproveCustomerChange(jcx, &customersv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	s.check("a system actor cannot approve", "", status.Code(err) == codes.PermissionDenied, "%v", err)

	_, selfErr := c.ApproveCustomerChange(cx, &customersv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	after, err := sv.singleLimit(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	checkSelfApprovalRefused(s, selfErr, after, before.GetAmountMinor())

	cc, ccx := sv.cctx(ctx, "console", staffChecker)
	done, checkErr := cc.ApproveCustomerChange(ccx, &customersv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	s.check("a second person approves", "", checkErr == nil && done.GetChange().GetState() == customersv1.ChangeState_CHANGE_STATE_APPROVED &&
		done.GetChange().GetDecidedBy() == staffChecker, "%v %v", done, checkErr)
	applied, err := sv.singleLimit(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	s.check("applied only after the second person", "", applied.GetAmountMinor() == want && applied.GetOverridden(), "limit %d overridden=%v", applied.GetAmountMinor(), applied.GetOverridden())
	var audits int
	if err := sv.CustomersAuditor.QueryRow(ctx, `SELECT count(*) FROM customers.audit_log WHERE details->>'change_id' = $1`, chg.GetId()).Scan(&audits); err != nil {
		s.check("change audited", "", false, "query: %v", err)
	} else {
		s.check("change audited (request and approval)", "", audits >= 2, "%d audit rows", audits)
	}
	return control("the self-approval check over the second person's approval", func(c *sc) {
		checkSelfApprovalRefused(c, checkErr, applied, before.GetAmountMinor())
	}), "", nil
}

// scenarioIsolation is issue #123: the login subject in a customer actor
// is not a customer id, customers alone maps one to the other, and every
// service scopes a customer actor to the customer bound to their subject.
// Customer A (customer:<subA>) cannot read customer B's record through
// customers, nor pay for or list B through payments, and B's customer id
// used as an actor is bound to nobody. The control runs the same checks
// against a resolver that trusts the actor as a customer id, which lets an
// actor naming B's id act as B, and must be caught.
func scenarioIsolation(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	a, _, err := sv.newCustomer(ctx, sv.cleanName(), dobOrd)
	if err != nil {
		return nil, "", err
	}
	b, _, err := sv.newCustomer(ctx, sv.cleanName(), dobOrd)
	if err != nil {
		return nil, "", err
	}
	actorA := sv.customerActor(a)

	// customers: A reads A, and B's record is NOT_FOUND on every read RPC.
	c, cx := sv.cctx(ctx, "onboarding", actorA)
	_, own := c.GetCustomer(cx, &customersv1.GetCustomerRequest{CustomerId: a.String()})
	s.check("a customer reads their own record (actor = their login subject)", "", own == nil, "%v", own)
	var leaks []string
	if _, err := c.GetCustomer(cx, &customersv1.GetCustomerRequest{CustomerId: b.String()}); status.Code(err) != codes.NotFound {
		leaks = append(leaks, fmt.Sprintf("GetCustomer answered %s", status.Code(err)))
	}
	if _, err := c.GetKycStatus(cx, &customersv1.GetKycStatusRequest{CustomerId: b.String()}); status.Code(err) != codes.NotFound {
		leaks = append(leaks, fmt.Sprintf("GetKycStatus answered %s", status.Code(err)))
	}
	if _, err := c.GetCustomerLimits(cx, &customersv1.GetCustomerLimitsRequest{CustomerId: b.String()}); status.Code(err) != codes.NotFound {
		leaks = append(leaks, fmt.Sprintf("GetCustomerLimits answered %s", status.Code(err)))
	}
	s.check("customer A reading customer B: NOT_FOUND on GetCustomer, GetKycStatus, GetCustomerLimits", "", len(leaks) == 0,
		"%s", strings.Join(leaks, "; "))

	// Defence in depth behind Kong: customers and payments check the
	// customer's token themselves. A's actor with B's token, or with no
	// valid token, is refused before anything is read.
	tokB, err := sv.idp.Mint(strings.TrimPrefix(sv.customerActor(b), "customer:"), customerIssuer, 5*time.Minute)
	if err != nil {
		return nil, "", err
	}
	withB := metadata.AppendToOutgoingContext(ctx, actorHeader, actorA, "authorization", "Bearer "+tokB)
	_, errC := c.GetCustomer(withB, &customersv1.GetCustomerRequest{CustomerId: a.String()})
	forged := metadata.AppendToOutgoingContext(ctx, actorHeader, actorA, "authorization", "Bearer not-a-token", "x-mizan-client-id", "prove-app")
	_, errP := sv.pay["api"].ListPayments(forged, &paymentsv1.ListPaymentsRequest{CustomerId: a.String()})
	s.check("customer plane: an actor the customer's token does not name is refused by customers and payments (UNAUTHENTICATED)", "",
		status.Code(errC) == codes.Unauthenticated && status.Code(errP) == codes.Unauthenticated, "%v; %v", errC, errP)
	// No certificate asserts a customer actor on its word: the harness's own
	// and payments' certificates without a valid token are refused too.
	var asserted []string
	for _, caller := range []string{"prove", "payments"} {
		rc, _ := sv.cctx(ctx, caller, actorA)
		if _, err := rc.ResolveCustomerActor(forged, &customersv1.ResolveCustomerActorRequest{}); status.Code(err) != codes.Unauthenticated {
			asserted = append(asserted, fmt.Sprintf("customers took it from %s: %v", caller, err))
		}
	}
	if _, err := sv.pay["prove"].ListPayments(forged, &paymentsv1.ListPaymentsRequest{CustomerId: a.String()}); status.Code(err) != codes.Unauthenticated {
		asserted = append(asserted, fmt.Sprintf("payments took it from prove: %v", err))
	}
	s.check("no certificate (prove, payments) asserts a customer actor without its token (UNAUTHENTICATED)", "", len(asserted) == 0,
		"%s", strings.Join(asserted, "; "))

	// The resolution payments relies on.
	resolveViaCustomers := func(actor string) (uuid.UUID, error) {
		rc, rx := sv.cctx(ctx, "payments", actor)
		r, err := rc.ResolveCustomerActor(rx, &customersv1.ResolveCustomerActorRequest{})
		if err != nil {
			return uuid.Nil, err
		}
		return uuid.Parse(r.GetCustomerId())
	}
	checkResolver(s, resolveViaCustomers, actorA, a, b)

	// payments: A cannot pay as B or list B's payments; B's id as an actor
	// is nobody. Each refusal is decided before anything is recorded.
	ax := sv.asCustomerAPI(ctx, a)
	_, err = sv.pay["api"].CreateInternalTransfer(ax, transferReq(sv.prefix+"-iso-1", b, uuid.NewString(), uuid.NewString(), 1_00))
	s.check("payments: A paying as B is CUSTOMER_MISMATCH", "", paymentserr.Reason(err) == "CUSTOMER_MISMATCH", "%v", err)
	_, err = sv.pay["api"].ListPayments(ax, &paymentsv1.ListPaymentsRequest{CustomerId: b.String()})
	s.check("payments: A listing B's payments is CUSTOMER_MISMATCH", "", paymentserr.Reason(err) == "CUSTOMER_MISMATCH", "%v", err)
	byID := metadata.AppendToOutgoingContext(ctx, actorHeader, "customer:"+b.String(), "x-mizan-client-id", "prove-app")
	_, err = sv.pay["api"].ListPayments(byID, &paymentsv1.ListPaymentsRequest{CustomerId: b.String()})
	s.check("payments: B's customer id as the actor is bound to nobody (CUSTOMER_NOT_FOUND)", "",
		status.Code(err) == codes.NotFound && paymentserr.Reason(err) == "CUSTOMER_NOT_FOUND", "%v", err)
	var keys int
	if err := sv.PaymentsAuditor.QueryRow(ctx, `SELECT count(*) FROM payments.payments WHERE customer_id = $1`, b).Scan(&keys); err != nil {
		s.check("nothing recorded for B", "", false, "query: %v", err)
	} else {
		s.check("nothing recorded for B by the refused calls", "", keys == 0, "%d payments", keys)
	}

	return control("a resolver that trusts the actor string as a customer id", func(c *sc) {
		naive := func(actor string) (uuid.UUID, error) { return uuid.Parse(strings.TrimPrefix(actor, "customer:")) }
		checkResolver(c, naive, actorA, a, b)
	}), "", nil
}

// checkResolver checks a customer-actor resolver: A's subject is A, and an
// actor carrying B's customer id does not become B.
func checkResolver(s *sc, resolve func(actor string) (uuid.UUID, error), actorA string, a, b uuid.UUID) {
	got, err := resolve(actorA)
	s.check("A's login subject resolves to A", "", err == nil && got == a, "%v %v", got, err)
	got, err = resolve("customer:" + b.String())
	s.check("an actor carrying B's customer id is not B", "", got != b, "%v %v", got, err)
}
