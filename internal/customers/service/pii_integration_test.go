package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/piiguard"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
)

// testPerson is a synthetic customer whose every personal detail is unique,
// so a leak can be traced to them.
type testPerson struct {
	name, mobile, email, eid string
	dob                      *date.Date
}

func makePerson(n int, first, last string) testPerson {
	return testPerson{
		name:   first + " " + last,
		mobile: fmt.Sprintf("+9715%08d", 61000000+n),
		email:  fmt.Sprintf("%s.%s@example.ae", strings.ToLower(first), strings.ToLower(last)),
		eid:    fmt.Sprintf("784-1985-%07d-%d", 4400000+n, n%10),
		dob:    &date.Date{Year: 1985, Month: int32(1 + n%12), Day: int32(1 + n%28)}, //nolint:gosec // small test numbers
	}
}

func (p testPerson) request(key string) *customersv1.CreateCustomerRequest {
	return &customersv1.CreateCustomerRequest{IdempotencyKey: key, FullName: p.name, DateOfBirth: p.dob, Nationality: "AE",
		Mobile: p.mobile, Email: p.email, EmiratesId: p.eid}
}

// secrets is every form of the person's data a leak could take.
func (p testPerson) secrets() []string {
	out := append(strings.Fields(p.name), p.name, p.mobile, strings.TrimPrefix(p.mobile, "+971"), p.email,
		strings.SplitN(p.email, "@", 2)[0], p.eid, strings.ReplaceAll(p.eid, "-", ""),
		fmt.Sprintf("%04d-%02d-%02d", p.dob.GetYear(), p.dob.GetMonth(), p.dob.GetDay()))
	return out
}

// ibanForms are the electronic and printed forms of an IBAN.
func ibanForms(ib string) []string {
	var groups []string
	for i := 0; i < len(ib); i += 4 {
		groups = append(groups, ib[i:min(i+4, len(ib))])
	}
	return []string{ib, strings.Join(groups, " ")}
}

func (e *kycEnv) customerAs(sub string) context.Context { return e.as(Onboarding, "customer:"+sub) }

func (e *kycEnv) ibanOf(t *testing.T, cid uuid.UUID) string {
	t.Helper()
	var ib string
	if err := e.d.Super.QueryRow(context.Background(), `SELECT iban FROM customers.customer_accounts WHERE customer_id = $1`, cid).Scan(&ib); err != nil {
		t.Fatal(err)
	}
	return ib
}

// TestCustomerActorsActOnlyOnTheirOwnRecord is issue #123: through Kong a
// customer's calls arrive as onboarding with actor customer:<sub>. Each RPC
// that names a customer, for the actor's own record, another customer's and
// an id nobody has.
func TestCustomerActorsActOnlyOnTheirOwnRecord(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	alicePerson, bobPerson := makePerson(1, "Yasmin", "Qurtubi"), makePerson(2, "Faisal", "Zahrani")

	create := func(sub, key string, p testPerson) (*customersv1.CreateCustomerResponse, error) {
		return e.client.CreateCustomer(e.customerAs(sub), p.request(key))
	}
	ra, err := create("sub-alice", "alice-1", alicePerson)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := create("sub-bob", "bob-1", bobPerson)
	if err != nil {
		t.Fatal(err)
	}
	alice, bob := uuid.MustParse(ra.GetCustomer().GetId()), uuid.MustParse(rb.GetCustomer().GetId())
	unknown := uuid.Must(uuid.NewV7())

	t.Run("CreateCustomer binds the actor's subject, once", func(t *testing.T) {
		var sub *string
		if err := e.d.Super.QueryRow(ctx, `SELECT identity_subject FROM customers.customers WHERE id = $1`, alice).Scan(&sub); err != nil || sub == nil || *sub != "sub-alice" {
			t.Fatalf("subject %v, %v", sub, err)
		}
		// The same request replays; a second customer for the subject does not.
		again, err := create("sub-alice", "alice-1", alicePerson)
		if err != nil || !again.GetReplayed() || again.GetCustomer().GetId() != alice.String() {
			t.Fatalf("replay %v %v", again, err)
		}
		_, err = create("sub-alice", "alice-2", makePerson(3, "Yasmin", "Other"))
		wantStatus(t, err, codes.AlreadyExists, "CUSTOMER_ALREADY_ONBOARDED")
		// Bob cannot replay Alice's key, even with her exact request.
		_, err = create("sub-bob", "alice-1", alicePerson)
		wantStatus(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
		if strings.Contains(err.Error(), alice.String()) {
			t.Fatal("the refusal names Alice's customer")
		}
	})

	t.Run("one customer per subject under a race", func(t *testing.T) {
		var wg sync.WaitGroup
		var ok, onboarded atomic.Int32
		for i := range 4 {
			wg.Go(func() {
				_, err := create("sub-racer", fmt.Sprintf("race-%d", i), makePerson(10+i, "Racer", fmt.Sprintf("Number%c", 'A'+i)))
				switch customerserr.Reason(err) {
				case "":
					ok.Add(1)
				case "CUSTOMER_ALREADY_ONBOARDED":
					onboarded.Add(1)
				default:
					t.Errorf("race: %v", err)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 1 || onboarded.Load() != 3 {
			t.Fatalf("created %d, refused %d; want 1 and 3", ok.Load(), onboarded.Load())
		}
	})

	if _, err := e.client.SubmitKyc(e.customerAs("sub-bob"), &customersv1.SubmitKycRequest{IdempotencyKey: "kyc-bob",
		CustomerId: bob.String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK, DocumentExpiresOn: inYears(3)}); err != nil {
		t.Fatal(err)
	}

	type call func(ctx context.Context, cid uuid.UUID) (fmt.Stringer, error)
	rpcs := map[string]call{
		"GetCustomer": func(ctx context.Context, cid uuid.UUID) (fmt.Stringer, error) {
			return e.client.GetCustomer(ctx, &customersv1.GetCustomerRequest{CustomerId: cid.String()})
		},
		"SubmitKyc": func(ctx context.Context, cid uuid.UUID) (fmt.Stringer, error) {
			return e.client.SubmitKyc(ctx, &customersv1.SubmitKycRequest{IdempotencyKey: "kyc-" + cid.String(), CustomerId: cid.String(),
				Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK, DocumentExpiresOn: inYears(3)})
		},
		"GetKycStatus": func(ctx context.Context, cid uuid.UUID) (fmt.Stringer, error) {
			return e.client.GetKycStatus(ctx, &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
		},
		"GetCustomerLimits": func(ctx context.Context, cid uuid.UUID) (fmt.Stringer, error) {
			return e.client.GetCustomerLimits(ctx, &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
		},
	}
	bobSecrets := append(bobPerson.secrets(), bob.String(), "F*** Z***")
	for name, rpc := range rpcs {
		t.Run(name, func(t *testing.T) {
			kycBefore := countWhere(ctx, t, e, `SELECT count(*) FROM customers.kyc_records WHERE customer_id = $1`, bob)
			_, errOther := rpc(e.customerAs("sub-alice"), bob)
			wantStatus(t, errOther, codes.NotFound, "CUSTOMER_NOT_FOUND")
			_, errUnknown := rpc(e.customerAs("sub-alice"), unknown)
			wantStatus(t, errUnknown, codes.NotFound, "CUSTOMER_NOT_FOUND")
			// Another customer's record and no record are told apart by nothing.
			so, su := status.Convert(errOther), status.Convert(errUnknown)
			if so.Message() != su.Message() || fmt.Sprint(so.Details()) != fmt.Sprint(su.Details()) {
				t.Fatalf("other %v / unknown %v differ", so, su)
			}
			if leaks := piiguard.Leaks(errOther.Error()+fmt.Sprint(so.Details()), bobSecrets...); leaks != nil {
				t.Fatalf("the refusal carries %v", leaks)
			}
			if after := countWhere(ctx, t, e, `SELECT count(*) FROM customers.kyc_records WHERE customer_id = $1`, bob); after != kycBefore {
				t.Fatal("a refused call wrote a KYC record for the other customer")
			}
			// An actor whose subject has no customer is refused the same way.
			_, err := rpc(e.customerAs("sub-nobody"), alice)
			wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
			// Their own record works.
			if _, err := rpc(e.customerAs("sub-alice"), alice); err != nil {
				t.Fatalf("own record: %v", err)
			}
			// Staff and jobs are not scoped by customer.
			if name != "SubmitKyc" {
				if _, err := rpc(e.as(Console, "user:staff-1"), bob); err != nil {
					t.Fatalf("console: %v", err)
				}
			}
			// (Bob's KYC is already open, so a job's SubmitKyc for him reaches
			// his record and is refused on its merits, not as not found.)
			if _, err := rpc(e.as(Prove, "system:prove"), bob); err != nil && customerserr.Reason(err) != "KYC_ALREADY_OPEN" {
				t.Fatalf("system actor: %v", err)
			}
		})
	}

	t.Run("a KYC replay with another customer's key returns nothing of theirs", func(t *testing.T) {
		_, err := e.client.SubmitKyc(e.customerAs("sub-alice"), &customersv1.SubmitKycRequest{IdempotencyKey: "kyc-bob",
			CustomerId: alice.String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK, DocumentExpiresOn: inYears(3)})
		wantStatus(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
		if leaks := piiguard.Leaks(err.Error(), bobSecrets...); leaks != nil {
			t.Fatalf("refusal carries %v", leaks)
		}
	})

	t.Run("staff-only RPCs refuse a customer actor whoever relays it", func(t *testing.T) {
		cctx := e.as(Console, "customer:sub-alice")
		id := alice.String()
		for name, err := range map[string]error{
			"RevealCustomerPii": second(e.client.RevealCustomerPii(cctx, &customersv1.RevealCustomerPiiRequest{CustomerId: id,
				Purpose: customersv1.RevealPurpose_REVEAL_PURPOSE_CUSTOMER_SUPPORT, CaseRef: "T-1"})),
			"ListScreeningCases":        second(e.client.ListScreeningCases(cctx, &customersv1.ListScreeningCasesRequest{})),
			"ResolveScreeningMatch":     second(e.client.ResolveScreeningMatch(cctx, &customersv1.ResolveScreeningMatchRequest{CaseId: id})),
			"ApproveScreeningDismissal": second(e.client.ApproveScreeningDismissal(cctx, &customersv1.ApproveScreeningDismissalRequest{CaseId: id})),
			"RequestCustomerChange": second(e.client.RequestCustomerChange(cctx, &customersv1.RequestCustomerChangeRequest{IdempotencyKey: "k",
				CustomerId: id, ReasonCode: "x"})),
			"ApproveCustomerChange": second(e.client.ApproveCustomerChange(cctx, &customersv1.ApproveCustomerChangeRequest{ChangeId: id})),
			"RejectCustomerChange":  second(e.client.RejectCustomerChange(cctx, &customersv1.RejectCustomerChangeRequest{ChangeId: id, ReasonCode: "x"})),
			"ListCustomerChanges":   second(e.client.ListCustomerChanges(cctx, &customersv1.ListCustomerChangesRequest{CustomerId: id})),
		} {
			if status.Code(err) != codes.PermissionDenied || customerserr.Reason(err) != "RPC_NOT_ALLOWED" {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("ResolveCustomerActor turns the caller's own subject into their customer id", func(t *testing.T) {
		resolve := func(ctx context.Context) (*customersv1.ResolveCustomerActorResponse, error) {
			return e.client.ResolveCustomerActor(ctx, &customersv1.ResolveCustomerActorRequest{})
		}
		for _, svc := range []string{Payments, Onboarding, Prove} {
			r, err := resolve(e.as(svc, "customer:sub-alice"))
			if err != nil || r.GetCustomerId() != alice.String() {
				t.Fatalf("%s resolving sub-alice: %v %v", svc, r, err)
			}
		}
		if r, err := resolve(e.as(Payments, "customer:sub-bob")); err != nil || r.GetCustomerId() != bob.String() {
			t.Fatalf("sub-bob: %v %v", r, err)
		}
		// A subject bound to nothing, and an actor that is not a customer.
		_, err := resolve(e.as(Payments, "customer:sub-nobody"))
		wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
		_, err = resolve(e.as(Payments, "user:staff-1"))
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = resolve(e.as(Payments, "system:payments-recovery"))
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		// Only the services that act for a customer may ask.
		for _, svc := range []string{Console, AML} {
			_, err = resolve(e.as(svc, "customer:sub-alice"))
			wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		}
	})

	t.Run("customers created by staff or jobs have no subject; the subject never changes", func(t *testing.T) {
		cid := e.newCustomer(t)
		var sub *string
		if err := e.d.Super.QueryRow(ctx, `SELECT identity_subject FROM customers.customers WHERE id = $1`, cid).Scan(&sub); err != nil || sub != nil {
			t.Fatalf("subject %v, %v", sub, err)
		}
		_, err := e.d.Super.Exec(ctx, `UPDATE customers.customers SET identity_subject = 'sub-mallory' WHERE id = $1`, alice)
		wantPg(t, err, "MC007", "")
		_, err = e.client.GetCustomer(e.customerAs("sub-alice"), &customersv1.GetCustomerRequest{CustomerId: cid.String()})
		wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
	})
}

func second[T any](_ T, err error) error { return err }

func countWhere(ctx context.Context, t *testing.T, e *kycEnv, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.d.Super.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func reveal(e *kycEnv, actor string, cid uuid.UUID, ref string) (*customersv1.RevealCustomerPiiResponse, error) {
	return e.client.RevealCustomerPii(e.as(Console, actor), &customersv1.RevealCustomerPiiRequest{CustomerId: cid.String(),
		Purpose: customersv1.RevealPurpose_REVEAL_PURPOSE_SANCTIONS_REVIEW, CaseRef: ref})
}

// TestRevealCustomerPii is P2.8's audited, capped full read, and the
// anonymisation of a closed customer's contact details.
func TestRevealCustomerPii(t *testing.T) {
	e := newKycEnv(t)
	e.svc.revealCap = 3
	ctx := context.Background()
	p := makePerson(20, "Huda", "Marzouqi")
	r, err := e.client.CreateCustomer(e.as(Prove, "system:prove"), p.request("rev-1"))
	if err != nil {
		t.Fatal(err)
	}
	cid := uuid.MustParse(r.GetCustomer().GetId())
	reveals := func(actor string) int {
		return countWhere(ctx, t, e, `SELECT count(*) FROM customers.audit_log WHERE action = 'pii.revealed' AND actor = $1`, actor)
	}

	t.Run("a person gets the full record, and the read is audited with its reason", func(t *testing.T) {
		got, err := reveal(e, "user:staff-1", cid, "CASE-2026-0001")
		if err != nil {
			t.Fatal(err)
		}
		pii := got.GetPii()
		if pii.GetCustomerId() != cid.String() || pii.GetFullName() != p.name || pii.GetMobile() != p.mobile || pii.GetEmail() != p.email ||
			pii.GetEmiratesId() != p.eid || pii.GetNationality() != "AE" || pii.GetDateOfBirth().GetYear() != 1985 ||
			pii.GetDateOfBirth().GetDay() != p.dob.GetDay() || pii.GetContactAnonymised() || got.GetRevealsRemainingToday() != 2 {
			t.Fatalf("revealed %v", got)
		}
		var service, details string
		if err := e.d.Super.QueryRow(ctx, `SELECT service, details::text FROM customers.audit_log
			WHERE action = 'pii.revealed' AND subject = $1 AND actor = 'user:staff-1'`, cid.String()).Scan(&service, &details); err != nil {
			t.Fatal(err)
		}
		if service != Console || !strings.Contains(details, `"purpose": "sanctions_review"`) || !strings.Contains(details, `"case_ref": "CASE-2026-0001"`) {
			t.Fatalf("audit %s %s", service, details)
		}
		if leaks := piiguard.Leaks(details, p.secrets()...); leaks != nil {
			t.Fatalf("audit row carries %v", leaks)
		}
	})

	t.Run("refused without a reason, by a job, by another service, for nobody", func(t *testing.T) {
		before := reveals("user:staff-1")
		_, err := e.client.RevealCustomerPii(e.as(Console, "user:staff-1"), &customersv1.RevealCustomerPiiRequest{CustomerId: cid.String(), CaseRef: "C-1"})
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.RevealCustomerPii(e.as(Console, "user:staff-1"), &customersv1.RevealCustomerPiiRequest{CustomerId: cid.String(),
			Purpose: customersv1.RevealPurpose_REVEAL_PURPOSE_KYC_REVIEW, CaseRef: "free text with spaces"})
		wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = reveal(e, "system:batch", cid, "C-1")
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = e.client.RevealCustomerPii(e.as(Prove, "user:staff-1"), &customersv1.RevealCustomerPiiRequest{CustomerId: cid.String(),
			Purpose: customersv1.RevealPurpose_REVEAL_PURPOSE_KYC_REVIEW, CaseRef: "C-1"})
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = reveal(e, "user:staff-1", uuid.Must(uuid.NewV7()), "C-1")
		wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
		if after := reveals("user:staff-1"); after != before {
			t.Fatalf("refusals were recorded as reveals: %d -> %d", before, after)
		}
	})

	t.Run("capped per person per day", func(t *testing.T) {
		for i := range 2 {
			if _, err := reveal(e, "user:staff-1", cid, fmt.Sprintf("CASE-%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		_, err := reveal(e, "user:staff-1", cid, "CASE-9")
		wantStatus(t, err, codes.ResourceExhausted, "PII_REVEAL_LIMIT_REACHED")
		if n := reveals("user:staff-1"); n != 3 {
			t.Fatalf("%d reveals recorded, want 3", n)
		}
		if _, err := reveal(e, "user:staff-2", cid, "CASE-1"); err != nil {
			t.Fatalf("another person: %v", err)
		}
		tomorrow := time.Now().Add(24 * time.Hour)
		e.clock.Store(&tomorrow)
		defer e.clock.Store(nil)
		if _, err := reveal(e, "user:staff-1", cid, "CASE-10"); err != nil {
			t.Fatalf("next day: %v", err)
		}
	})

	t.Run("the cap holds under concurrency", func(t *testing.T) {
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := range 8 {
			wg.Go(func() {
				_, err := reveal(e, "user:staff-3", cid, fmt.Sprintf("RACE-%d", i))
				if err == nil {
					ok.Add(1)
				} else if customerserr.Reason(err) != "PII_REVEAL_LIMIT_REACHED" {
					t.Errorf("race: %v", err)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 3 || reveals("user:staff-3") != 3 {
			t.Fatalf("%d reveals succeeded, %d recorded; want 3", ok.Load(), reveals("user:staff-3"))
		}
	})

	t.Run("a closed customer's contact details are anonymised; the KYC record stays", func(t *testing.T) {
		err := e.svc.AnonymiseClosedCustomer(ctx, cid)
		wantStatus(t, err, codes.FailedPrecondition, "CHANGE_NOT_ALLOWED")
		wantStatus(t, e.svc.AnonymiseClosedCustomer(ctx, uuid.Must(uuid.NewV7())), codes.NotFound, "CUSTOMER_NOT_FOUND")
		if _, err := e.d.Super.Exec(ctx, `UPDATE customers.customers SET status = 'closed' WHERE id = $1`, cid); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := e.svc.AnonymiseClosedCustomer(ctx, cid); err != nil {
				t.Fatal(err)
			}
		}
		if n := countWhere(ctx, t, e, `SELECT count(*) FROM customers.audit_log WHERE action = 'customer.contact_anonymised'
			AND subject = $1 AND actor = 'system:retention'`, cid.String()); n != 1 {
			t.Fatalf("%d anonymisation audit rows, want 1", n)
		}
		var row string
		if err := e.d.Super.QueryRow(ctx, `SELECT c::text FROM customers.customers c WHERE id = $1`, cid).Scan(&row); err != nil {
			t.Fatal(err)
		}
		if leaks := piiguard.Leaks(row, p.mobile, p.email); leaks != nil {
			t.Fatalf("row still holds %v", leaks)
		}
		got, err := reveal(e, "user:staff-4", cid, "RET-1")
		if err != nil {
			t.Fatal(err)
		}
		if !got.GetPii().GetContactAnonymised() || got.GetPii().GetFullName() != p.name || got.GetPii().GetEmiratesId() != p.eid ||
			got.GetPii().GetMobile() == p.mobile || got.GetPii().GetEmail() == p.email {
			t.Fatalf("after anonymisation %v", got.GetPii())
		}
	})
}

// TestNoPersonalDataInLogs is P2.8's redaction guarantee: every RPC in the
// contract runs, on success and refusal paths, as customer, staff and job
// actors, through the production logger, and not one name, Emirates ID,
// email, mobile, date of birth or IBAN of the test customers appears in a
// log line or an audit row.
func TestNoPersonalDataInLogs(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	staffA, staffB := e.as(Console, "user:staff-a"), e.as(Console, "user:staff-b")
	var secrets []string
	people := []testPerson{makePerson(31, "Latifa", "Bastaki"), makePerson(32, "Omran", "Sharqawi")}
	ids := make([]uuid.UUID, len(people))
	for i, p := range people {
		secrets = append(secrets, p.secrets()...)
		r, err := e.client.CreateCustomer(e.customerAs(fmt.Sprintf("sub-log-%d", i)), p.request(fmt.Sprintf("log-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = uuid.MustParse(r.GetCustomer().GetId())
		// A replay, and a duplicate number under another subject.
		_, _ = e.client.CreateCustomer(e.customerAs(fmt.Sprintf("sub-log-%d", i)), p.request(fmt.Sprintf("log-%d", i)))
		_, _ = e.client.CreateCustomer(e.customerAs("sub-dup"), p.request("dup"))
		if _, err := e.client.SubmitKyc(e.customerAs(fmt.Sprintf("sub-log-%d", i)), &customersv1.SubmitKycRequest{IdempotencyKey: fmt.Sprintf("log-kyc-%d", i),
			CustomerId: ids[i].String(), Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK, DocumentExpiresOn: inYears(3)}); err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, ibanForms(e.ibanOf(t, ids[i]))...)
	}
	a, b := ids[0], ids[1]
	// A screening match, so the case RPCs have a case.
	listed := testPerson{name: nameStrong, mobile: "+971509990001", email: "listed.person@example.ae", eid: "784-1971-7777777-1", dob: dobUN1001}
	secrets = append(secrets, listed.secrets()...)
	lr, err := e.client.CreateCustomer(e.as(Prove, "system:prove"), listed.request("listed"))
	if err != nil {
		t.Fatal(err)
	}
	listedID := uuid.MustParse(lr.GetCustomer().GetId())
	newMobile, newEmail := "+971508887766", "changed.contact@example.ae"
	secrets = append(secrets, newMobile, "508887766", newEmail, "changed.contact")

	_, _ = e.client.GetCustomer(e.customerAs("sub-log-0"), &customersv1.GetCustomerRequest{CustomerId: a.String()})
	_, _ = e.client.GetCustomer(e.customerAs("sub-log-0"), &customersv1.GetCustomerRequest{CustomerId: b.String()})
	_, _ = e.client.GetCustomer(staffA, &customersv1.GetCustomerRequest{CustomerId: b.String()})
	_, _ = e.client.GetKycStatus(e.customerAs("sub-log-1"), &customersv1.GetKycStatusRequest{CustomerId: b.String()})
	_, _ = e.client.GetKycStatus(e.customerAs("sub-log-1"), &customersv1.GetKycStatusRequest{CustomerId: a.String()})
	_, _ = e.client.GetCustomerLimits(e.as(Payments, "system:payments"), &customersv1.GetCustomerLimitsRequest{CustomerId: a.String()})
	_, _ = e.client.GetCustomerLimits(e.customerAs("sub-log-0"), &customersv1.GetCustomerLimitsRequest{CustomerId: b.String()})
	_, _ = e.client.ResolveCustomerActor(e.as(Payments, "customer:sub-log-1"), &customersv1.ResolveCustomerActorRequest{})
	_, _ = e.client.ResolveCustomerActor(e.as(Payments, "customer:sub-nobody"), &customersv1.ResolveCustomerActorRequest{})
	// The payment originator: disclosed, a foreign account, and a customer
	// who may not originate (listed: suspended by screening, no account).
	for _, q := range [][2]uuid.UUID{{a, e.accountOf(t, a)}, {b, e.accountOf(t, a)}, {listedID, e.accountOf(t, b)}} {
		_, _ = e.client.GetPaymentOriginator(e.as(Payments, "customer:sub-log-0"), &customersv1.GetPaymentOriginatorRequest{
			CustomerId: q[0].String(), LedgerAccountId: q[1].String(), PaymentId: uuid.NewString()})
		_, _ = e.client.GetPaymentOriginator(e.as(Payments, "system:payments-recovery"), &customersv1.GetPaymentOriginatorRequest{
			CustomerId: q[0].String(), LedgerAccountId: q[1].String(), PaymentId: uuid.NewString()})
	}
	// Accounts by IBAN: found, unknown, invalid, and from a customer actor.
	unknown := unknownMizanIBAN(t)
	secrets = append(secrets, ibanForms(unknown)...)
	for _, v := range []string{e.ibanOf(t, a), unknown, "AE00" + e.ibanOf(t, b)[4:]} {
		_, _ = e.client.ResolveAccount(e.as(Payments, "system:rail"), &customersv1.ResolveAccountRequest{Iban: v})
		_, _ = e.client.ResolveAccount(e.as(Payments, "customer:sub-log-0"), &customersv1.ResolveAccountRequest{Iban: v})
	}
	for _, cid := range []uuid.UUID{a, b, listedID} {
		if _, err := reveal(e, "user:staff-a", cid, "LOG-1"); err != nil {
			t.Fatal(err)
		}
	}
	cases, err := e.client.ListScreeningCases(staffA, &customersv1.ListScreeningCasesRequest{})
	if err != nil || len(cases.GetCases()) == 0 {
		t.Fatalf("cases %v %v", cases, err)
	}
	c := cases.GetCases()[0]
	if _, err := e.client.ResolveScreeningMatch(staffA, &customersv1.ResolveScreeningMatchRequest{CaseId: c.GetId(),
		Decision: customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS}); err != nil {
		t.Fatal(err)
	}
	_, _ = e.client.ApproveScreeningDismissal(staffB, &customersv1.ApproveScreeningDismissalRequest{CaseId: c.GetId()})
	contact := func(key string, cid uuid.UUID) *customersv1.CustomerChange {
		r, err := e.client.RequestCustomerChange(staffA, &customersv1.RequestCustomerChangeRequest{IdempotencyKey: key, CustomerId: cid.String(),
			ReasonCode: "customer_request", Change: &customersv1.RequestCustomerChangeRequest_ContactChange{ContactChange: &customersv1.ContactChange{
				Mobile: newMobile, Email: newEmail}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.GetChange()
	}
	if _, err := e.client.ApproveCustomerChange(staffB, &customersv1.ApproveCustomerChangeRequest{ChangeId: contact("chg-a", a).GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.RejectCustomerChange(staffB, &customersv1.RejectCustomerChangeRequest{ChangeId: contact("chg-b", b).GetId(),
		ReasonCode: "not_verified"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.ListCustomerChanges(staffA, &customersv1.ListCustomerChangesRequest{CustomerId: a.String()}); err != nil {
		t.Fatal(err)
	}
	// Bad input that names a field: the value must not be echoed.
	bad := people[0].request("bad")
	bad.Email = "not an email " + people[0].email
	_, _ = e.client.CreateCustomer(e.as(Prove, "system:prove"), bad)
	// Maintenance passes log too.
	if _, err := e.svc.RescreenAll(ctx); err != nil {
		t.Fatal(err)
	}

	out := e.logs.String()
	sd := customersv1.File_mizan_customers_v1_customers_proto.Services().ByName("CustomerService")
	for i := 0; i < sd.Methods().Len(); i++ {
		m := `"method":"/` + string(sd.FullName()) + "/" + string(sd.Methods().Get(i).Name()) + `"`
		if !strings.Contains(out, m) {
			t.Errorf("the test did not run %s", sd.Methods().Get(i).Name())
		}
	}
	if leaks := e.logs.Leaks(secrets...); leaks != nil {
		t.Errorf("logs contain test customers' personal data: %v", leaks)
	}
	var auditText strings.Builder
	rows, err := e.d.Super.Query(ctx, `SELECT subject || ' ' || details::text FROM customers.audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		auditText.WriteString(s + "\n")
	}
	rows.Close()
	if leaks := piiguard.Leaks(auditText.String(), secrets...); leaks != nil {
		t.Errorf("audit log contains test customers' personal data: %v", leaks)
	}
	if problems, err := audit.Verify(ctx, e.d.Auditor, "customers"); err != nil || len(problems) != 0 {
		t.Fatalf("verify_audit: %v %v", problems, err)
	}
}
