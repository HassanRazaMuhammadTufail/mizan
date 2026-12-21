package service

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Synthetic test data: not a real person.
const (
	testName   = "Mariam Al Hashimi"
	testMobile = "+971501234567"
	testEmail  = "mariam.alhashimi@example.ae"
	testEID    = "784-1990-1234567-1"
	testEIDRaw = "784199012345671"
)

func validRequest(key string) *customersv1.CreateCustomerRequest {
	return &customersv1.CreateCustomerRequest{
		IdempotencyKey: key,
		FullName:       testName,
		DateOfBirth:    &date.Date{Year: 1990, Month: 4, Day: 17},
		Nationality:    "AE",
		Mobile:         testMobile,
		Email:          testEmail,
		EmiratesId:     testEID,
	}
}

func ctxAs(svc, actor string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(ServiceHeader, svc, ActorHeader, actor))
}

// fakeStore is an in-memory Store.
type fakeStore struct {
	mu        sync.Mutex
	customers map[uuid.UUID]store.NewCustomer
	creators  map[uuid.UUID]string
	failWith  error
	calls     int // every store method reached
}

func newFakeStore() *fakeStore {
	return &fakeStore{customers: map[uuid.UUID]store.NewCustomer{}, creators: map[uuid.UUID]string{}}
}

func (f *fakeStore) IndexVersionsInUse(context.Context, db.Identity) ([]int32, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[int32]bool{}
	var out []int32
	for _, c := range f.customers {
		if !seen[c.EmiratesIDIndexVersion] {
			seen[c.EmiratesIDIndexVersion] = true
			out = append(out, c.EmiratesIDIndexVersion)
		}
	}
	return out, nil
}

func (f *fakeStore) CustomerIDByIdempotencyKey(_ context.Context, id db.Identity, key string) (uuid.UUID, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	for cid, c := range f.customers {
		if c.CreateIdempotencyKey == key && f.creators[cid] == id.Service {
			return cid, nil
		}
	}
	return uuid.Nil, store.ErrNotFound
}

func (f *fakeStore) CreateCustomer(_ context.Context, id db.Identity, p store.NewCustomer, dup []envelope.Index) (store.Created, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return store.Created{}, f.failWith
	}
	for _, c := range f.customers {
		if p.IdentitySubject.Valid && c.IdentitySubject == p.IdentitySubject {
			return store.Created{}, store.ErrSubjectBound
		}
		for _, ix := range dup {
			if int(c.EmiratesIDIndexVersion) == ix.KeyVersion && bytes.Equal(c.EmiratesIDIndexMac, ix.MAC) {
				return store.Created{}, store.ErrDuplicateEmiratesID
			}
		}
	}
	f.customers[p.ID] = p
	f.creators[p.ID] = id.Service
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	return store.Created{Status: "pending", Tier: "basic", ScreeningStatus: "not_screened", CreatedAt: now, UpdatedAt: now}, nil
}

func (f *fakeStore) GetCustomer(_ context.Context, _ db.Identity, cid uuid.UUID) (store.Customer, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.customers[cid]
	if !ok {
		return store.Customer{}, store.ErrNotFound
	}
	return store.Customer{ID: cid, Status: "pending", Tier: "basic", FullName: c.FullName, DateOfBirth: c.DateOfBirth,
		Nationality: c.Nationality, Mobile: c.Mobile, Email: c.Email, ScreeningStatus: "not_screened",
		EmiratesIDIndexVersion: c.EmiratesIDIndexVersion, CreateRequestHash: c.CreateRequestHash, IdentitySubject: c.IdentitySubject}, nil
}

func (f *fakeStore) CustomerIDBySubject(_ context.Context, _ db.Identity, subject string) (uuid.UUID, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	for cid, c := range f.customers {
		if c.IdentitySubject.Valid && c.IdentitySubject.String == subject {
			return cid, nil
		}
	}
	return uuid.Nil, store.ErrNotFound
}

type unit struct {
	svc   *Service
	store *fakeStore
	keys  *customerstest.FakeKeys
	ciph  *envelope.Cipher
	logs  *bytes.Buffer
}

func newUnit(t *testing.T) unit {
	t.Helper()
	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	st := newFakeStore()
	svc, err := New(Deps{Store: st, Kyc: (*store.Store)(nil), Screening: fakeScreen{}, Changes: (*store.Store)(nil), Pii: (*store.Store)(nil), Lists: testLists(t), Ledger: nopLedger{}, Verifier: MockIDVerifier{}, Sealer: ciph, Hasher: keys, Identity: MetadataIdentity{},
		Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	return unit{svc: svc, store: st, keys: keys, ciph: ciph, logs: logs}
}

func wantStatus(t *testing.T, err error, code codes.Code, reason string) {
	t.Helper()
	if status.Code(err) != code || customerserr.Reason(err) != reason {
		t.Fatalf("got %v (reason %q), want %v %q", err, customerserr.Reason(err), code, reason)
	}
}

func TestCreateCustomerUnit(t *testing.T) {
	u := newUnit(t)
	ctx := ctxAs("prove", "system:prove")

	resp, err := u.svc.CreateCustomer(ctx, validRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	c := resp.GetCustomer()
	if resp.GetReplayed() || c.GetFullNameMasked() != "M*** A*** H***" || c.GetMobileMasked() != "+971*******67" ||
		c.GetEmailMasked() != "m***@example.ae" || c.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING ||
		c.GetKycState() != customersv1.KycState_KYC_STATE_NOT_SUBMITTED {
		t.Fatalf("response %v", resp)
	}

	t.Run("the envelope opens to the normalised number for this customer only", func(t *testing.T) {
		cid := uuid.MustParse(c.GetId())
		stored := u.store.customers[cid]
		if bytes.Contains(stored.EmiratesIDEnvelope, []byte(testEIDRaw)) {
			t.Fatal("envelope contains the number in clear")
		}
		plain, err := u.ciph.Open(context.Background(), emiratesIDContext(cid), stored.EmiratesIDEnvelope)
		if err != nil || string(plain) != testEIDRaw {
			t.Fatalf("open: %q %v", plain, err)
		}
		if _, err := u.ciph.Open(context.Background(), emiratesIDContext(uuid.New()), stored.EmiratesIDEnvelope); err == nil {
			t.Fatal("envelope opened for another customer")
		}
	})

	t.Run("replay, also with the number spelled differently", func(t *testing.T) {
		req := validRequest("k1")
		req.EmiratesId = testEIDRaw
		again, err := u.svc.CreateCustomer(ctx, req)
		if err != nil || !again.GetReplayed() || again.GetCustomer().GetId() != c.GetId() {
			t.Fatalf("replay: %v %v", again, err)
		}
	})

	t.Run("same key, different request", func(t *testing.T) {
		req := validRequest("k1")
		req.Mobile = "+971509999999"
		_, err := u.svc.CreateCustomer(ctx, req)
		wantStatus(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
	})

	t.Run("same key from another service is a new request", func(t *testing.T) {
		_, err := u.svc.CreateCustomer(ctxAs("payments", "system:payments"), validRequest("k1"))
		wantStatus(t, err, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID")
	})

	t.Run("duplicate number under a new key", func(t *testing.T) {
		_, err := u.svc.CreateCustomer(ctx, validRequest("k2"))
		wantStatus(t, err, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID")
	})

	t.Run("duplicate number after the index key is rotated", func(t *testing.T) {
		u.keys.RotateIndexKey()
		_, err := u.svc.CreateCustomer(ctx, validRequest("k3"))
		wantStatus(t, err, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID")
		// The original replay still recognises its request.
		again, err := u.svc.CreateCustomer(ctx, validRequest("k1"))
		if err != nil || !again.GetReplayed() {
			t.Fatalf("replay after rotation: %v %v", again, err)
		}
	})

	t.Run("key service down", func(t *testing.T) {
		u.keys.Down = true
		defer func() { u.keys.Down = false }()
		req := validRequest("k4")
		req.EmiratesId = "784-1979-1112223-4"
		_, err := u.svc.CreateCustomer(ctx, req)
		wantStatus(t, err, codes.Unavailable, "KEY_SERVICE_UNAVAILABLE")
	})

	t.Run("store errors become INTERNAL without detail", func(t *testing.T) {
		u.store.failWith = io.ErrUnexpectedEOF
		defer func() { u.store.failWith = nil }()
		req := validRequest("k5")
		req.EmiratesId = "784-1985-7654321-3"
		_, err := u.svc.CreateCustomer(ctx, req)
		wantStatus(t, err, codes.Internal, "INTERNAL")
	})

	t.Run("no identity", func(t *testing.T) {
		_, err := u.svc.CreateCustomer(context.Background(), validRequest("k6"))
		wantStatus(t, err, codes.Unauthenticated, "IDENTITY_MISSING")
	})

	assertNoPII(t, u.logs.String())
}

// A customer whose Emirates ID number is already registered is told only
// that onboarding cannot go ahead (#169): the refusal does not say why, and
// the reason is logged for staff without the number.
func TestCustomerActorDuplicateNumberIsAGenericRefusal(t *testing.T) {
	u := newUnit(t)
	if _, err := u.svc.CreateCustomer(ctxAs(Onboarding, "customer:sub-1"), validRequest("k1")); err != nil {
		t.Fatal(err)
	}
	u.logs.Reset()
	_, err := u.svc.CreateCustomer(ctxAs(Onboarding, "customer:sub-2"), validRequest("k2"))
	wantStatus(t, err, codes.FailedPrecondition, "CANNOT_ONBOARD")
	msg := strings.ToLower(status.Convert(err).Message())
	if strings.Contains(msg, "emirates") || strings.Contains(msg, "another customer") || strings.Contains(msg, "registered") {
		t.Fatalf("message gives the cause away: %q", msg)
	}
	if md := customerserr.Info(err).GetMetadata(); len(md) != 0 {
		t.Fatalf("metadata %v", md)
	}
	logs := u.logs.String()
	if !strings.Contains(logs, "duplicate_emirates_id") || !strings.Contains(logs, "customer:sub-2") {
		t.Fatalf("staff cannot see why: %s", logs)
	}
	if strings.Contains(logs, testEID) || strings.Contains(logs, testEIDRaw) {
		t.Fatalf("the number is logged: %s", logs)
	}
	// The refusal binds nothing: the same subject can onboard with its own number.
	req := validRequest("k3")
	req.EmiratesId = "784-1979-1112223-4"
	if _, err := u.svc.CreateCustomer(ctxAs(Onboarding, "customer:sub-2"), req); err != nil {
		t.Fatal(err)
	}
}

func TestGetCustomerUnit(t *testing.T) {
	u := newUnit(t)
	ctx := ctxAs("prove", "system:prove")
	resp, err := u.svc.CreateCustomer(ctx, validRequest("k1"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := u.svc.GetCustomer(ctx, &customersv1.GetCustomerRequest{CustomerId: resp.GetCustomer().GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCustomer().GetFullNameMasked() != "M*** A*** H***" || got.GetCustomer().GetId() != resp.GetCustomer().GetId() {
		t.Fatalf("got %v", got)
	}
	_, err = u.svc.GetCustomer(ctx, &customersv1.GetCustomerRequest{CustomerId: uuid.NewString()})
	wantStatus(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
	_, err = u.svc.GetCustomer(ctx, &customersv1.GetCustomerRequest{CustomerId: "nope"})
	wantStatus(t, err, codes.InvalidArgument, "INVALID_REQUEST")
}

func TestValidateCreate(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		field string
		mod   func(r *customersv1.CreateCustomerRequest)
	}{
		{"idempotency_key", func(r *customersv1.CreateCustomerRequest) { r.IdempotencyKey = "" }},
		{"idempotency_key", func(r *customersv1.CreateCustomerRequest) { r.IdempotencyKey = "has space" }},
		{"full_name", func(r *customersv1.CreateCustomerRequest) { r.FullName = "   " }},
		{"full_name", func(r *customersv1.CreateCustomerRequest) { r.FullName = "A\x00B" }},
		{"full_name", func(r *customersv1.CreateCustomerRequest) { r.FullName = strings.Repeat("a", 201) }},
		{"date_of_birth", func(r *customersv1.CreateCustomerRequest) { r.DateOfBirth = nil }},
		{"date_of_birth", func(r *customersv1.CreateCustomerRequest) { r.DateOfBirth = &date.Date{Year: 1990, Month: 2, Day: 30} }},
		{"date_of_birth", func(r *customersv1.CreateCustomerRequest) { r.DateOfBirth = &date.Date{Year: 2009, Month: 1, Day: 1} }},
		{"date_of_birth", func(r *customersv1.CreateCustomerRequest) { r.DateOfBirth = &date.Date{Year: 1899, Month: 1, Day: 1} }},
		{"nationality", func(r *customersv1.CreateCustomerRequest) { r.Nationality = "ae" }},
		{"nationality", func(r *customersv1.CreateCustomerRequest) { r.Nationality = "ARE" }},
		{"mobile", func(r *customersv1.CreateCustomerRequest) { r.Mobile = "0501234567" }},
		{"email", func(r *customersv1.CreateCustomerRequest) { r.Email = "not-an-email" }},
		{"emirates_id", func(r *customersv1.CreateCustomerRequest) { r.EmiratesId = "123-1990-1234567-1" }},
		{"emirates_id", func(r *customersv1.CreateCustomerRequest) { r.EmiratesId = "" }},
	} {
		r := validRequest("k")
		tc.mod(r)
		_, err := validateCreate(r, now)
		st, _ := status.FromError(err)
		if st.Code() != codes.InvalidArgument || customerserr.Reason(err) != "INVALID_REQUEST" || !strings.HasPrefix(st.Message(), tc.field+":") {
			t.Errorf("%s: got %v", tc.field, err)
		}
		// The error never echoes the value.
		for _, v := range []string{r.GetFullName(), r.GetMobile(), r.GetEmail(), r.GetEmiratesId()} {
			if len(v) > 3 && strings.Contains(st.Message(), v) {
				t.Errorf("%s: error echoes the value: %q", tc.field, st.Message())
			}
		}
	}
	in, err := validateCreate(&customersv1.CreateCustomerRequest{IdempotencyKey: "k", FullName: "  Mariam   Al Hashimi ",
		DateOfBirth: &date.Date{Year: 2008, Month: 12, Day: 20}, Nationality: "AE", Mobile: testMobile,
		Email: " Mariam@Example.AE ", EmiratesId: testEIDRaw}, now)
	if err != nil || in.fullName != testName || in.email != "mariam@example.ae" || in.emiratesID != testEIDRaw {
		t.Fatalf("normalised %+v, %v", in, err)
	}
}

func TestRequestHashIgnoresKeyAndNumberSpelling(t *testing.T) {
	m := bytes.Repeat([]byte{7}, 32)
	a, _ := requestHash(validRequest("a"), m)
	b, _ := requestHash(validRequest("b"), m)
	if !bytes.Equal(a, b) {
		t.Fatal("idempotency key changed the hash")
	}
	r := validRequest("a")
	r.EmiratesId = "784199099999990"
	c, _ := requestHash(r, m)
	if !bytes.Equal(a, c) {
		t.Fatal("the number itself entered the hash; only its MAC should")
	}
	d, _ := requestHash(validRequest("a"), bytes.Repeat([]byte{8}, 32))
	if bytes.Equal(a, d) {
		t.Fatal("a different MAC gave the same hash")
	}
}

func TestMasks(t *testing.T) {
	for in, want := range map[string]string{"Mariam Al Hashimi": "M*** A*** H***", "Ali": "A***", "مريم الهاشمي": "م*** ا***"} {
		if got := maskName(in); got != want {
			t.Errorf("maskName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := maskMobile("+971501234567"); got != "+971*******67" {
		t.Errorf("maskMobile = %q", got)
	}
	if got := maskMobile("+12345"); got != "******" {
		t.Errorf("short mobile = %q", got)
	}
	if got := maskEmail("mariam@example.ae"); got != "m***@example.ae" {
		t.Errorf("maskEmail = %q", got)
	}
	if got := maskEmail("broken"); got != "***" {
		t.Errorf("maskEmail(broken) = %q", got)
	}
}

func TestPolicyCoversEveryRPC(t *testing.T) {
	p := CustomersPolicy()
	sd := customersv1.File_mizan_customers_v1_customers_proto.Services().ByName("CustomerService")
	methods := sd.Methods()
	for i := 0; i < methods.Len(); i++ {
		full := "/" + string(sd.FullName()) + "/" + string(methods.Get(i).Name())
		if _, ok := p[full]; !ok {
			t.Errorf("no policy row for %s", full)
		}
	}
	if p.Allows(customersv1.CustomerService_RevealCustomerPii_FullMethodName, Payments) ||
		p.Allows(customersv1.CustomerService_RevealCustomerPii_FullMethodName, Onboarding) ||
		p.Allows(customersv1.CustomerService_GetCustomer_FullMethodName, AML) ||
		p.Allows(customersv1.CustomerService_CreateCustomer_FullMethodName, "ledger") {
		t.Error("policy allows more than the design note says")
	}
}

func TestStaffAPIPolicy(t *testing.T) {
	p := CustomersPolicy()
	for _, m := range []string{"GetCustomer", "GetKycStatus", "GetCustomerLimits", "ListScreeningCases", "ResolveScreeningMatch",
		"ApproveScreeningDismissal", "RequestCustomerChange", "ApproveCustomerChange", "RejectCustomerChange", "ListCustomerChanges"} {
		if !p.Allows("/mizan.customers.v1.CustomerService/"+m, StaffAPI) {
			t.Errorf("staffapi may not call %s", m)
		}
	}
	for _, m := range []string{"CreateCustomer", "RevealCustomerPii", "SubmitKyc", "NotARealMethod"} {
		if p.Allows("/mizan.customers.v1.CustomerService/"+m, StaffAPI) {
			t.Errorf("staffapi may call %s", m)
		}
	}
	// A person through the staff API sees what a person through the console sees.
	if !isStaff(StaffAPI) || !isStaff(Console) || isStaff(Onboarding) || isStaff(Payments) {
		t.Error("isStaff: staffapi and console are staff, customer-facing callers are not")
	}
}

func TestAuthorizeRefusesWithReason(t *testing.T) {
	intercept := AuthorizeUnary(CustomersPolicy(), MetadataService)
	_, err := intercept(ctxAs("payments", "system:x"), nil,
		&grpc.UnaryServerInfo{FullMethod: customersv1.CustomerService_RevealCustomerPii_FullMethodName},
		func(context.Context, any) (any, error) { t.Fatal("handler ran"); return nil, nil })
	wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
}

// assertNoPII fails if any form of the synthetic person's data appears in s.
func assertNoPII(t *testing.T, s string) {
	t.Helper()
	for _, v := range []string{testName, "Mariam", "Hashimi", testMobile, "501234567", testEmail, "mariam.alhashimi",
		testEID, testEIDRaw, "1990-04-17"} {
		if strings.Contains(s, v) {
			t.Errorf("logs contain %q:\n%s", v, s)
		}
	}
}

// fakeScreen is a ScreeningStore for the unit tests that only create
// customers: it records nothing and every call but RecordScreening panics.
type fakeScreen struct{ ScreeningStore }

func (fakeScreen) RecordScreening(_ context.Context, _ db.Identity, _ store.ScreeningRun) (store.ScreeningApplied, error) {
	return store.ScreeningApplied{ResultID: uuid.New()}, nil
}

// testLists loads the engine's synthetic lists (internal/screening/testdata).
func testLists(t testing.TB) *Lists {
	t.Helper()
	dir := filepath.Join(customerstest.RepoRoot(t), "internal", "screening", "testdata")
	l, err := LoadLists(ListFiles{UN: filepath.Join(dir, "un_list.xml"), PEP: filepath.Join(dir, "pep.csv")},
		screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// nopLedger is a Ledger the create/get unit tests never reach.
type nopLedger struct{}

func (nopLedger) Status(context.Context, uuid.UUID) (ledgerclient.AccountStatus, error) {
	return ledgerclient.StatusActive, nil
}
func (nopLedger) Restrict(context.Context, uuid.UUID, ledgerclient.AccountStatus, string) error {
	return nil
}
func (nopLedger) RequestUnblock(context.Context, uuid.UUID, string) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (nopLedger) ApproveChange(context.Context, uuid.UUID, string) error { return nil }

func (nopLedger) OpenCustomerAccount(context.Context, uuid.UUID, string, string) (uuid.UUID, error) {
	return uuid.Nil, nil
}

// TestOnboardingNeedsACustomerActor is issue #169 (3): the onboarding service
// speaks only for the signed-in customer, so on every RPC it may call
// (CustomersPolicy) any other actor is refused before anything is read or
// written.
func TestOnboardingNeedsACustomerActor(t *testing.T) {
	calls := map[string]func(*Service, context.Context) error{
		customersv1.CustomerService_CreateCustomer_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.CreateCustomer(c, validRequest("k"))
			return err
		},
		customersv1.CustomerService_GetCustomer_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.GetCustomer(c, &customersv1.GetCustomerRequest{CustomerId: uuid.NewString()})
			return err
		},
		customersv1.CustomerService_SubmitKyc_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.SubmitKyc(c, &customersv1.SubmitKycRequest{IdempotencyKey: "k", CustomerId: uuid.NewString()})
			return err
		},
		customersv1.CustomerService_GetKycStatus_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.GetKycStatus(c, &customersv1.GetKycStatusRequest{CustomerId: uuid.NewString()})
			return err
		},
		customersv1.CustomerService_GetCustomerLimits_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.GetCustomerLimits(c, &customersv1.GetCustomerLimitsRequest{CustomerId: uuid.NewString()})
			return err
		},
		customersv1.CustomerService_ResolveCustomerActor_FullMethodName: func(s *Service, c context.Context) error {
			_, err := s.ResolveCustomerActor(c, &customersv1.ResolveCustomerActorRequest{})
			return err
		},
	}
	// Every RPC the policy lets onboarding call is in the table.
	for method, svcs := range CustomersPolicy() {
		if slices.Contains(svcs, Onboarding) {
			if _, ok := calls[method]; !ok {
				t.Errorf("%s is callable by onboarding but not covered here", method)
			}
		}
	}
	for method, call := range calls {
		for _, actor := range []string{"user:amal", "system:onboarding", "system:payments-recovery"} {
			t.Run(method+" "+actor, func(t *testing.T) {
				u := newUnit(t)
				err := call(u.svc, ctxAs(Onboarding, actor))
				wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
				if u.store.calls != 0 || len(u.store.customers) != 0 {
					t.Fatalf("store reached %d times, %d customers", u.store.calls, len(u.store.customers))
				}
			})
		}
		t.Run(method+" missing or malformed actor", func(t *testing.T) {
			u := newUnit(t)
			for _, actor := range []string{"", "customer:", "bogus"} {
				if err := call(u.svc, ctxAs(Onboarding, actor)); status.Code(err) != codes.Unauthenticated {
					t.Fatalf("actor %q: %v", actor, err)
				}
			}
			if u.store.calls != 0 {
				t.Fatalf("store reached %d times", u.store.calls)
			}
		})
	}

	t.Run("customer actors and other services are unchanged", func(t *testing.T) {
		u := newUnit(t)
		if _, err := u.svc.CreateCustomer(ctxAs(Onboarding, "customer:sub-1"), validRequest("k1")); err != nil {
			t.Fatal(err)
		}
		if err := calls[customersv1.CustomerService_GetCustomer_FullMethodName](u.svc, ctxAs(Onboarding, "customer:sub-1")); err == nil ||
			customerserr.Reason(err) != "CUSTOMER_NOT_FOUND" {
			t.Fatalf("foreign id for a customer actor: %v", err)
		}
		if _, err := u.svc.ResolveCustomerActor(ctxAs(Onboarding, "customer:sub-1"), &customersv1.ResolveCustomerActorRequest{}); err != nil {
			t.Fatal(err)
		}
		if _, err := u.svc.CreateCustomer(ctxAs(Prove, "system:prove"), validRequest("k2")); customerserr.Reason(err) != "DUPLICATE_EMIRATES_ID" {
			t.Fatalf("prove with a system actor is not refused for its actor: %v", err)
		}
	})
}
