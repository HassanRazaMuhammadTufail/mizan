package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Synthetic people, none real. The first group are on (or near) the
// engine's synthetic lists; the rest are invented clean names that the test
// adds to a copy of the UN list.
const (
	nameClear     = "Noura Haddad Alsuwaidi"
	namePotential = "Mohammed Tarvekh"                                                    // two of three tokens of UN 1001, DOB matches
	nameStrong    = "Mohammed Tarvekh Belqadir"                                           // UN 1001 in full
	namePEP       = "Salim Ardovane Quiretti"                                             // PEP 3001 in full
	nameListedA   = "Rashid Omran Altamimi"                                               // listed later: confirmed
	nameListedB   = "Hind Saleh Almansoori"                                               // listed later: dismissed with approval
	nameListedC   = "Khaled Fahad Alketbi"                                                // listed later: ledger down at block time
	nameArabic    = "\u0645\u0631\u064a\u0645 \u0627\u0644\u0647\u0627\u0634\u0645\u064a" // Arabic script
)

var (
	dobUN1001 = &date.Date{Year: 1971, Month: 3, Day: 14}
	dobPEP    = &date.Date{Year: 1962, Month: 4, Day: 18}
	dobOrd    = &date.Date{Year: 1992, Month: 5, Day: 5}
)

// person creates a customer as onboarding with the given name and date of birth.
func (e *kycEnv) person(t *testing.T, name string, dob *date.Date) (uuid.UUID, *customersv1.Customer) {
	t.Helper()
	n := e.n.Add(1)
	r, err := e.client.CreateCustomer(e.as(Onboarding, "system:onboarding"), &customersv1.CreateCustomerRequest{
		IdempotencyKey: fmt.Sprintf("scr-%d", n), FullName: name, DateOfBirth: dob, Nationality: "AE",
		Mobile: testMobile, Email: testEmail, EmiratesId: fmt.Sprintf("784-1990-%07d-1", n)})
	if err != nil {
		t.Fatal(err)
	}
	return uuid.MustParse(r.GetCustomer().GetId()), r.GetCustomer()
}

// staffView is what the console sees of a customer.
func (e *kycEnv) staffView(t *testing.T, cid uuid.UUID) *customersv1.Customer {
	t.Helper()
	r, err := e.client.GetCustomer(e.as(Console, "user:alice"), &customersv1.GetCustomerRequest{CustomerId: cid.String()})
	if err != nil {
		t.Fatal(err)
	}
	return r.GetCustomer()
}

func (e *kycEnv) cases(t *testing.T, req *customersv1.ListScreeningCasesRequest) []*customersv1.ScreeningCase {
	t.Helper()
	r, err := e.client.ListScreeningCases(e.as(Console, "user:alice"), req)
	if err != nil {
		t.Fatal(err)
	}
	return r.GetCases()
}

func (e *kycEnv) caseOf(t *testing.T, cid uuid.UUID) *customersv1.ScreeningCase {
	t.Helper()
	cs := e.cases(t, &customersv1.ListScreeningCasesRequest{CustomerId: cid.String()})
	if len(cs) != 1 {
		t.Fatalf("customer has %d cases, want 1", len(cs))
	}
	return cs[0]
}

func (e *kycEnv) resolve(actor string, c *customersv1.ScreeningCase, d customersv1.ScreeningDecision) (*customersv1.ScreeningCase, error) {
	r, err := e.client.ResolveScreeningMatch(e.as(Console, actor), &customersv1.ResolveScreeningMatchRequest{CaseId: c.GetId(), Decision: d})
	return r.GetScreeningCase(), err
}

func (e *kycEnv) approve(actor string, c *customersv1.ScreeningCase) (*customersv1.ScreeningCase, error) {
	r, err := e.client.ApproveScreeningDismissal(e.as(Console, actor), &customersv1.ApproveScreeningDismissalRequest{CaseId: c.GetId()})
	return r.GetScreeningCase(), err
}

// ledgerStatus is the status of the customer's ledger account, read from the
// ledger's own table.
func (e *kycEnv) ledgerStatus(t *testing.T, cid uuid.UUID) string {
	t.Helper()
	var s string
	if err := e.ldb.Owner.QueryRow(context.Background(), `SELECT status::text FROM ledger.accounts WHERE customer_id = $1`, cid).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *kycEnv) ledgerAccountID(t *testing.T, cid uuid.UUID) string {
	t.Helper()
	r, err := e.client.GetKycStatus(e.as(Console, "user:alice"), &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
	if err != nil || len(r.GetAccounts()) != 1 {
		t.Fatalf("accounts: %v %v", r, err)
	}
	return r.GetAccounts()[0].GetLedgerAccountId()
}

func ledgerCtx(svc, actor string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "x-mizan-service", svc, "x-mizan-actor", actor)
}

// ledgerFixture is a settlement account (money source) and a counterparty
// customer account, opened once.
type ledgerFixture struct{ source, other string }

func (e *kycEnv) fixture(t *testing.T) ledgerFixture {
	t.Helper()
	prove := ledgerCtx("prove", "system:test")
	src, err := e.lraw.OpenAccount(prove, &ledgerv1.OpenAccountRequest{Code: "settlement:test-aani:AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: "AED"})
	if err != nil {
		t.Fatal(err)
	}
	cust := uuid.NewString()
	other, err := e.lraw.OpenAccount(prove, &ledgerv1.OpenAccountRequest{Code: "cust:" + cust + ":AED",
		Type: ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY, AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
		Currency: "AED", CustomerId: cust, ProductCode: "current"})
	if err != nil {
		t.Fatal(err)
	}
	return ledgerFixture{source: src.GetId(), other: other.GetId()}
}

func leg(acct string, side ledgerv1.EntrySide, amt int64) *ledgerv1.Entry {
	return &ledgerv1.Entry{AccountId: acct, Side: side, AmountMinor: amt, Currency: "AED"}
}

func (e *kycEnv) fund(t *testing.T, f ledgerFixture, acct string, amt int64) {
	t.Helper()
	_, err := e.lraw.Post(ledgerCtx("payments", "system:test"), &ledgerv1.PostRequest{IdempotencyKey: "fund-" + uuid.NewString(),
		Code: "payment_in", Entries: []*ledgerv1.Entry{
			leg(f.source, ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, amt), leg(acct, ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, amt)}})
	if err != nil {
		t.Fatal(err)
	}
}

// pay tries an outflow from the customer's account, as payments would.
func (e *kycEnv) pay(f ledgerFixture, acct string, amt int64) error {
	_, err := e.lraw.Post(ledgerCtx("payments", "system:test"), &ledgerv1.PostRequest{IdempotencyKey: "pay-" + uuid.NewString(),
		Code: "transfer", Entries: []*ledgerv1.Entry{
			leg(acct, ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, amt), leg(f.other, ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, amt)}})
	return err
}

// verifiedFunded creates a clean customer, verifies KYC (so an account is
// opened) and funds the account.
func (e *kycEnv) verifiedFunded(t *testing.T, f ledgerFixture, name string, dob *date.Date) (uuid.UUID, string) {
	t.Helper()
	cid, _ := e.person(t, name, dob)
	if r, err := e.submit("kyc-"+cid.String(), cid, inYears(3)); err != nil || len(r.GetAccounts()) != 1 {
		t.Fatalf("kyc: %v %v", r, err)
	}
	acct := e.ledgerAccountID(t, cid)
	e.fund(t, f, acct, 100000)
	return cid, acct
}

// copyLists copies the engine's synthetic lists into a temp dir the test may
// change, and returns their paths.
func copyLists(t *testing.T) ListFiles {
	t.Helper()
	src := filepath.Join(customerstest.RepoRoot(t), "internal", "screening", "testdata")
	dir := t.TempDir()
	for _, f := range []string{"un_list.xml", "pep.csv"} {
		b, err := os.ReadFile(filepath.Join(src, f)) //nolint:gosec // test fixture path
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil { //nolint:gosec // test fixture path
			t.Fatal(err)
		}
	}
	return ListFiles{UN: filepath.Join(dir, "un_list.xml"), PEP: filepath.Join(dir, "pep.csv")}
}

// listIndividuals adds individuals to the UN list file: name parts, date of birth.
func listIndividuals(t *testing.T, path string, people ...[4]string) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	var add strings.Builder
	for i, p := range people {
		fmt.Fprintf(&add, `<INDIVIDUAL><DATAID>%d</DATAID><FIRST_NAME>%s</FIRST_NAME><SECOND_NAME>%s</SECOND_NAME>`+
			`<THIRD_NAME>%s</THIRD_NAME><INDIVIDUAL_DATE_OF_BIRTH><TYPE_OF_DATE>EXACT</TYPE_OF_DATE><DATE>%s</DATE>`+
			`</INDIVIDUAL_DATE_OF_BIRTH></INDIVIDUAL>`, 9100+i, p[0], p[1], p[2], p[3])
	}
	out := strings.Replace(string(b), "</INDIVIDUALS>", add.String()+"</INDIVIDUALS>", 1)
	if out == string(b) {
		t.Fatal("no INDIVIDUALS element to extend")
	}
	if err := os.WriteFile(path, []byte(out), 0o600); err != nil { //nolint:gosec // test fixture path
		t.Fatal(err)
	}
}

func wantRefused(t *testing.T, err error, code codes.Code, reason string) {
	t.Helper()
	wantStatus(t, err, code, reason)
}

func TestScreening(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	f := e.fixture(t)
	files := copyLists(t)
	lists, err := LoadLists(files, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	e.svc.lists = lists
	v0 := lists.Version()

	var potentialCust, strongCust uuid.UUID

	t.Run("a clear customer proceeds, and the result is recorded without a name", func(t *testing.T) {
		cid, shown := e.person(t, nameClear, dobOrd)
		if shown.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING {
			t.Fatalf("status %v", shown.GetStatus())
		}
		// A customer-facing caller learns nothing about screening.
		if shown.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_UNSPECIFIED || shown.GetEnhancedDueDiligence() {
			t.Fatalf("onboarding sees screening: %v", shown)
		}
		if got := e.staffView(t, cid); got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
			t.Fatalf("console sees %v", got.GetScreeningStatus())
		}
		var band, ver string
		var unHash, pepHash []byte
		var entry *string
		var n int
		if err := e.d.Super.QueryRow(ctx, `SELECT count(*) OVER (), sanctions_band::text, sanctions_entry_id, list_version, un_list_sha256, pep_list_sha256
			FROM customers.screening_results WHERE customer_id = $1`, cid).Scan(&n, &band, &entry, &ver, &unHash, &pepHash); err != nil {
			t.Fatal(err)
		}
		if n != 1 || band != "clear" || entry != nil || ver != v0 || len(unHash) != 32 || len(pepHash) != 32 {
			t.Fatalf("result row: n=%d band=%s entry=%v ver=%s", n, band, entry, ver)
		}
		var onCustomer string
		if err := e.d.Super.QueryRow(ctx, `SELECT screening_list_version FROM customers.customers WHERE id = $1`, cid).Scan(&onCustomer); err != nil || onCustomer != v0 {
			t.Fatalf("customer list version %q, %v", onCustomer, err)
		}
		r, err := e.submit("kyc-clear", cid, inYears(3))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED || len(r.GetAccounts()) != 1 {
			t.Fatalf("%v %v", r, err)
		}
		if got := e.staffView(t, cid); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE {
			t.Fatalf("status %v", got.GetStatus())
		}
	})

	t.Run("a potential match suspends; KYC does not reactivate; no account opens", func(t *testing.T) {
		cid, shown := e.person(t, namePotential, dobUN1001)
		potentialCust = cid
		if shown.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED || shown.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_UNSPECIFIED {
			t.Fatalf("onboarding sees %v / %v", shown.GetStatus(), shown.GetScreeningStatus())
		}
		if got := e.staffView(t, cid); got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_POTENTIAL_MATCH {
			t.Fatalf("console sees %v", got.GetScreeningStatus())
		}
		c := e.caseOf(t, cid)
		if c.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN || c.GetBand() != customersv1.ScreeningBand_SCREENING_BAND_POTENTIAL ||
			c.GetListEntryId() != "1001" || c.GetListVersion() != v0 || c.GetScore() < 0.8 || c.GetScore() >= 0.95 || !c.GetLedgerSynced() {
			t.Fatalf("case %v", c)
		}
		r, err := e.submit("kyc-potential", cid, inYears(3))
		if err != nil || r.GetRecord().GetState() != customersv1.KycState_KYC_STATE_VERIFIED || len(r.GetAccounts()) != 0 {
			t.Fatalf("%v %v", r, err)
		}
		if got := e.staffView(t, cid); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED {
			t.Fatalf("KYC reactivated a screening-suspended customer: %v", got.GetStatus())
		}
		if e.ledgerAccounts(t, cid) != 0 {
			t.Fatal("an account was opened for a suspended customer")
		}
	})

	t.Run("a strong match is still only a case for a person to confirm", func(t *testing.T) {
		cid, _ := e.person(t, nameStrong, dobUN1001)
		strongCust = cid
		c := e.caseOf(t, cid)
		if c.GetBand() != customersv1.ScreeningBand_SCREENING_BAND_STRONG || c.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN {
			t.Fatalf("case %v", c)
		}
		got := e.staffView(t, cid)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_POTENTIAL_MATCH {
			t.Fatalf("a score alone must not confirm: %v %v", got.GetStatus(), got.GetScreeningStatus())
		}
	})

	t.Run("a PEP is flagged for enhanced due diligence and nothing is blocked", func(t *testing.T) {
		cid, shown := e.person(t, namePEP, dobPEP)
		if shown.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING || shown.GetEnhancedDueDiligence() {
			t.Fatalf("onboarding sees %v edd=%v", shown.GetStatus(), shown.GetEnhancedDueDiligence())
		}
		got := e.staffView(t, cid)
		if !got.GetEnhancedDueDiligence() || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
			t.Fatalf("console sees edd=%v screening=%v", got.GetEnhancedDueDiligence(), got.GetScreeningStatus())
		}
		if cs := e.cases(t, &customersv1.ListScreeningCasesRequest{CustomerId: cid.String()}); len(cs) != 0 {
			t.Fatalf("a PEP opened %d sanctions cases", len(cs))
		}
		var band, entry string
		if err := e.d.Super.QueryRow(ctx, `SELECT pep_band::text, pep_entry_id FROM customers.screening_results WHERE customer_id = $1`, cid).Scan(&band, &entry); err != nil || band != "strong" || entry != "3001" {
			t.Fatalf("pep result %s %s %v", band, entry, err)
		}
		if r, err := e.submit("kyc-pep", cid, inYears(3)); err != nil || len(r.GetAccounts()) != 1 {
			t.Fatalf("a PEP could not onboard: %v %v", r, err)
		}
		if e.staffView(t, cid).GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE {
			t.Fatal("a PEP was not activated")
		}
	})

	t.Run("a name in Arabic script is refused, not left unscreened", func(t *testing.T) {
		_, err := e.client.CreateCustomer(e.as(Onboarding, "system:onboarding"), &customersv1.CreateCustomerRequest{
			IdempotencyKey: "arabic", FullName: nameArabic, DateOfBirth: dobOrd, Nationality: "AE",
			Mobile: testMobile, Email: testEmail, EmiratesId: "784-1990-7654321-1"})
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})

	t.Run("a failed reload keeps the lists in use; an unchanged one changes nothing", func(t *testing.T) {
		if changed, err := lists.Reload(); err != nil || changed {
			t.Fatalf("unchanged reload: %v %v", changed, err)
		}
		good, err := os.ReadFile(files.UN)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(files.UN, []byte("<CONSOLIDATED_LIST><INDIVIDUALS><INDIVIDUAL>"), 0o600); err != nil { //nolint:gosec // test fixture path
			t.Fatal(err)
		}
		if _, err := lists.Reload(); err == nil {
			t.Fatal("a half-written list loaded")
		}
		if lists.Version() != v0 {
			t.Fatal("a failed reload changed the lists in use")
		}
		if err := os.WriteFile(files.UN, good, 0o600); err != nil { //nolint:gosec // test fixture path
			t.Fatal(err)
		}
	})

	var listedA, listedB, listedC uuid.UUID
	var acctA, acctB, acctC string
	t.Run("a list change finds a customer who was clean: rescreen blocks their account", func(t *testing.T) {
		listedA, acctA = e.verifiedFunded(t, f, nameListedA, dobOrd)
		listedB, acctB = e.verifiedFunded(t, f, nameListedB, dobOrd)
		listedC, acctC = e.verifiedFunded(t, f, nameListedC, dobOrd)
		if err := e.pay(f, acctA, 100); err != nil {
			t.Fatalf("a clean customer cannot pay: %v", err)
		}

		listIndividuals(t, files.UN,
			[4]string{"Rashid", "Omran", "Altamimi", "1992-05-05"},
			[4]string{"Hind", "Saleh", "Almansoori", "1992-05-05"},
			[4]string{"Khaled", "Fahad", "Alketbi", "1992-05-05"})
		if changed, err := lists.Reload(); err != nil || !changed || lists.Version() == v0 {
			t.Fatalf("reload: %v %v", changed, err)
		}
		// The ledger is "down" for C's account only.
		failC := &failFor{Ledger: e.ledger, account: acctC}
		failC.down.Store(true)
		e.svc.ledger = failC
		defer func() { e.svc.ledger = e.ledger }()

		st, err := e.svc.RescreenAll(ctx)
		if err != nil {
			t.Fatalf("rescreen: %v", err)
		}
		if st.NewCases != 3 || st.Failed != 0 || st.Screened != 7 {
			t.Fatalf("stats %+v", st)
		}
		for _, cid := range []uuid.UUID{listedA, listedB} {
			if got := e.staffView(t, cid); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED ||
				got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_POTENTIAL_MATCH {
				t.Fatalf("%v: %v %v", cid, got.GetStatus(), got.GetScreeningStatus())
			}
			if s := e.ledgerStatus(t, cid); s != "debit_blocked" {
				t.Fatalf("ledger account is %s, want debit_blocked", s)
			}
			if c := e.caseOf(t, cid); !c.GetLedgerSynced() || c.GetListVersion() != lists.Version() {
				t.Fatalf("case %v", c)
			}
		}
		if err := e.pay(f, acctA, 100); err == nil || ledgererr.Reason(err) != "ACCOUNT_NOT_ACTIVE" {
			t.Fatalf("a debit-blocked account paid: %v", err)
		}

		// The ledger was down for C: suspended, case open, account not yet blocked.
		if c := e.caseOf(t, listedC); c.GetLedgerSynced() || e.ledgerStatus(t, listedC) != "active" {
			t.Fatalf("C: synced=%v ledger=%s", c.GetLedgerSynced(), e.ledgerStatus(t, listedC))
		}
		if got := e.staffView(t, listedC); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED {
			t.Fatalf("C is %v", got.GetStatus())
		}
		// A second rescreen opens nothing new: they are under review already.
		failC.down.Store(false)
		st, err = e.svc.RescreenAll(ctx)
		if err != nil || st.NewCases != 0 {
			t.Fatalf("second rescreen: %+v %v", st, err)
		}
		// The sweep finishes the block.
		if n, err := e.svc.SyncScreeningLedger(ctx); err != nil || n < 1 {
			t.Fatalf("sync: %d %v", n, err)
		}
		if c := e.caseOf(t, listedC); !c.GetLedgerSynced() || e.ledgerStatus(t, listedC) != "debit_blocked" {
			t.Fatalf("after the sweep C: synced=%v ledger=%s", c.GetLedgerSynced(), e.ledgerStatus(t, listedC))
		}
	})

	t.Run("a confirmed match freezes the customer and the ledger account", func(t *testing.T) {
		c := e.caseOf(t, listedA)
		// Only the console, and only a person.
		for _, svc := range []string{Onboarding, Payments, AML, Prove} {
			_, err := e.client.ResolveScreeningMatch(e.as(svc, "user:alice"), &customersv1.ResolveScreeningMatchRequest{
				CaseId: c.GetId(), Decision: customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		}
		_, err := e.resolve("system:job", c, customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM)
		wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		if got := e.caseOf(t, listedA); got.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN {
			t.Fatal("a refused call changed the case")
		}

		done, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM)
		if err != nil || done.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED ||
			done.GetDecidedBy() != "user:alice" || !done.GetLedgerSynced() {
			t.Fatalf("%v %v", done, err)
		}
		got := e.staffView(t, listedA)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CONFIRMED_MATCH {
			t.Fatalf("%v %v", got.GetStatus(), got.GetScreeningStatus())
		}
		// The freeze is in the ledger, seen through the ledger's own API.
		lacc, err := e.lraw.GetAccount(ledgerCtx("customers", "system:test"), &ledgerv1.GetAccountRequest{AccountId: acctA})
		if err != nil || lacc.GetStatus() != ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN || lacc.GetStatusReason() != ledgerv1.StatusReason_STATUS_REASON_SANCTIONS {
			t.Fatalf("ledger account %v %v", lacc, err)
		}
		if err := e.pay(f, acctA, 100); err == nil || ledgererr.Reason(err) != "ACCOUNT_NOT_ACTIVE" {
			t.Fatalf("a frozen account paid: %v", err)
		}
		// Repeating is a no-op, and a confirmed case cannot be dismissed here.
		again, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM)
		if err != nil || again.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED {
			t.Fatalf("repeat: %v %v", again, err)
		}
		_, err = e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS)
		wantRefused(t, err, codes.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED")
		// KYC cannot undo it.
		_, _ = e.submit("kyc-after-freeze", listedA, inYears(4))
		if got := e.staffView(t, listedA); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED ||
			got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CONFIRMED_MATCH {
			t.Fatalf("KYC changed a frozen customer: %v %v", got.GetStatus(), got.GetScreeningStatus())
		}
	})

	t.Run("a dismissal with an account needs a second person, in the ledger too", func(t *testing.T) {
		c := e.caseOf(t, listedB)
		waiting, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS)
		if err != nil || waiting.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSAL_REQUESTED {
			t.Fatalf("%v %v", waiting, err)
		}
		// Nothing is lifted yet.
		if got := e.staffView(t, listedB); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED {
			t.Fatalf("restored before approval: %v", got.GetStatus())
		}
		if s := e.ledgerStatus(t, listedB); s != "debit_blocked" {
			t.Fatalf("ledger %s before approval", s)
		}
		if err := e.pay(f, acctB, 100); err == nil {
			t.Fatal("paid before the unblock was approved")
		}
		// Repeating the request makes no second ledger request.
		before := e.ledgerChangeRequests(t, acctB)
		if _, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS); err != nil {
			t.Fatal(err)
		}
		if after := e.ledgerChangeRequests(t, acctB); after != before {
			t.Fatalf("ledger change requests %d -> %d", before, after)
		}
		// The same person cannot approve; neither can a job; nor anyone but the console.
		_, err = e.approve("user:alice", c)
		wantRefused(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
		_, err = e.approve("system:job", c)
		wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = e.client.ApproveScreeningDismissal(e.as(Prove, "user:bob"), &customersv1.ApproveScreeningDismissalRequest{CaseId: c.GetId()})
		wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		// The ledger refuses the same person on its own, whatever customers checks.
		var change uuid.UUID
		if err := e.d.Super.QueryRow(ctx, `SELECT ledger_change_id FROM customers.screening_cases WHERE id = $1`, c.GetId()).Scan(&change); err != nil {
			t.Fatal(err)
		}
		_, lerr := e.lraw.ApproveAccountChange(ledgerCtx("customers", "user:alice"), &ledgerv1.ApproveAccountChangeRequest{ChangeId: change.String()})
		if lerr == nil || ledgererr.Reason(lerr) != "SAME_MAKER_AND_CHECKER" {
			t.Fatalf("the ledger let the maker approve: %v", lerr)
		}

		done, err := e.approve("user:bob", c)
		if err != nil || done.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSED || done.GetApprovedBy() != "user:bob" {
			t.Fatalf("%v %v", done, err)
		}
		got := e.staffView(t, listedB)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
			t.Fatalf("not restored: %v %v", got.GetStatus(), got.GetScreeningStatus())
		}
		if s := e.ledgerStatus(t, listedB); s != "active" {
			t.Fatalf("ledger %s after approval", s)
		}
		if err := e.pay(f, acctB, 100); err != nil {
			t.Fatalf("restored customer cannot pay: %v", err)
		}
		if again, err := e.approve("user:bob", c); err != nil || again.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSED {
			t.Fatalf("repeat approval: %v %v", again, err)
		}
	})

	t.Run("dismissing a customer with no account restores them at once", func(t *testing.T) {
		c := e.caseOf(t, strongCust)
		done, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS)
		if err != nil || done.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSED {
			t.Fatalf("%v %v", done, err)
		}
		got := e.staffView(t, strongCust)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
			t.Fatalf("back to %v %v", got.GetStatus(), got.GetScreeningStatus())
		}
		if r, err := e.submit("kyc-after-dismiss", strongCust, inYears(3)); err != nil || len(r.GetAccounts()) != 1 {
			t.Fatalf("a dismissed customer cannot onboard: %v %v", r, err)
		}
	})

	t.Run("a customer who passed KYC while suspended is activated by the dismissal", func(t *testing.T) {
		// potentialCust submitted KYC while suspended (earlier): verified, not active.
		c := e.caseOf(t, potentialCust)
		if _, err := e.resolve("user:alice", c, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS); err != nil {
			t.Fatal(err)
		}
		if got := e.staffView(t, potentialCust); got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE {
			t.Fatalf("status %v", got.GetStatus())
		}
		// Their account opens through the reconciler, as for any verified customer.
		if n, err := e.svc.CompleteAccountOpenings(ctx); err != nil || n < 1 {
			t.Fatalf("accounts: %d %v", n, err)
		}
		if e.ledgerAccounts(t, potentialCust) != 1 {
			t.Fatal("no account after the dismissal")
		}
	})

	t.Run("who may list cases", func(t *testing.T) {
		for _, svc := range []string{Onboarding, Payments, AML, Prove} {
			_, err := e.client.ListScreeningCases(e.as(svc, "user:alice"), &customersv1.ListScreeningCasesRequest{})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		}
		open := e.cases(t, &customersv1.ListScreeningCasesRequest{State: customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN})
		for _, c := range open {
			if c.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN {
				t.Fatalf("filtered list has %v", c.GetState())
			}
		}
	})

	t.Run("the result table is append-only and holds no name", func(t *testing.T) {
		if _, err := e.d.App.Exec(ctx, `UPDATE customers.screening_results SET sanctions_band = 'clear'`); err == nil {
			t.Fatal("the app role updated a result")
		}
		if _, err := e.d.App.Exec(ctx, `DELETE FROM customers.screening_results`); err == nil {
			t.Fatal("the app role deleted a result")
		}
	})

	t.Run("the audit log has every decision, with ids and scores and no name", func(t *testing.T) {
		rows, err := e.d.Super.Query(ctx, `SELECT action, details::text FROM customers.audit_log WHERE action LIKE 'screening.%' ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seen := map[string]int{}
		var all strings.Builder
		for rows.Next() {
			var a, d string
			if err := rows.Scan(&a, &d); err != nil {
				t.Fatal(err)
			}
			seen[a]++
			all.WriteString(d)
		}
		for _, a := range []string{"screening.completed", "screening.case_opened", "screening.pep_flagged", "screening.confirmed",
			"screening.dismissal_requested", "screening.dismissed", "screening.ledger_synced"} {
			if seen[a] == 0 {
				t.Errorf("no %s audit row (have %v)", a, seen)
			}
		}
		for _, d := range []string{"band", "score_bp", "list_version", "list_entry_id"} {
			if !strings.Contains(all.String(), d) {
				t.Errorf("audit details lack %q", d)
			}
		}
		assertNoNames(t, "audit log", all.String())
	})

	t.Run("no customer or list name is in the logs, the results or the cases", func(t *testing.T) {
		assertNoNames(t, "service logs", e.logs.String())
		var dump string
		if err := e.d.Super.QueryRow(ctx, `SELECT coalesce(string_agg(r::text, ' '), '') FROM customers.screening_results r`).Scan(&dump); err != nil {
			t.Fatal(err)
		}
		assertNoNames(t, "screening_results", dump)
		if err := e.d.Super.QueryRow(ctx, `SELECT coalesce(string_agg(c::text, ' '), '') FROM customers.screening_cases c`).Scan(&dump); err != nil {
			t.Fatal(err)
		}
		assertNoNames(t, "screening_cases", dump)
	})
}

// failFor is a Ledger whose Restrict fails for one account while down.
type failFor struct {
	Ledger
	account string
	down    atomic.Bool
}

func (f *failFor) Restrict(ctx context.Context, id uuid.UUID, to ledgerclient.AccountStatus, actor string) error {
	if id.String() == f.account && f.down.Load() {
		return unavailable()
	}
	return f.Ledger.Restrict(ctx, id, to, actor)
}

// names that must appear nowhere but the customers table and the lists.
var forbiddenNames = []string{
	"Tarvekh", "Belqadir", "Quiretti", "Ardovane", "Noura", "Haddad", "Alsuwaidi", "Altamimi",
	"Almansoori", "Alketbi", "Qarnaby", "Danerrak", "Rashid Omran", "Hind Saleh", "Khaled Fahad",
}

func assertNoNames(t *testing.T, where, text string) {
	t.Helper()
	low := strings.ToLower(text)
	for _, n := range forbiddenNames {
		if strings.Contains(low, strings.ToLower(n)) {
			t.Errorf("%s contains the name %q", where, n)
		}
	}
}

func (e *kycEnv) ledgerChangeRequests(t *testing.T, acct string) int {
	t.Helper()
	var n int
	if err := e.ldb.Owner.QueryRow(context.Background(), `SELECT count(*) FROM ledger.account_change_requests WHERE account_id = $1`, acct).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
