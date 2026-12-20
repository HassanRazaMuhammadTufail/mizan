package service

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/audit"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
)

// syncBuffer is a bytes.Buffer safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestCustomersEndToEnd runs the service over gRPC, with the policy, against
// a migrated database as the app role, with OpenBao faked. Every log line
// the service and its interceptors write is captured and searched for the
// customer's personal data at the end.
func TestCustomersEndToEnd(t *testing.T) {
	d := customerstest.New(t)
	ctx := context.Background()

	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(d.App)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := logging.New(logs, "customers", slog.LevelDebug)
	svc, err := New(Deps{Store: st, Sealer: ciph, Hasher: keys, Identity: MetadataIdentity{}, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	srv := NewGRPCServer(svc, ServerOptions{Policy: CustomersPolicy(), Caller: MetadataService, Logger: log})
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(ctx) })
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := customersv1.NewCustomerServiceClient(conn)
	as := func(svc, actor string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, ServiceHeader, svc, ActorHeader, actor)
	}
	onboarding := as(Onboarding, "system:onboarding")

	first, err := client.CreateCustomer(onboarding, validRequest("onb-1"))
	if err != nil {
		t.Fatal(err)
	}
	cid := uuid.MustParse(first.GetCustomer().GetId())

	t.Run("stored encrypted: the number is nowhere in the row", func(t *testing.T) {
		var env, mac []byte
		var row string
		if err := d.Super.QueryRow(ctx, `SELECT emirates_id_envelope, emirates_id_index_mac, c::text
			FROM customers.customers c WHERE id = $1`, cid).Scan(&env, &mac, &row); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains([]byte(row), []byte(testEIDRaw)) || bytes.Contains(env, []byte(testEIDRaw)) {
			t.Fatal("the Emirates ID number is stored in clear")
		}
		plain, err := ciph.Open(ctx, emiratesIDContext(cid), env)
		if err != nil || string(plain) != testEIDRaw {
			t.Fatalf("envelope opens to %q, %v", plain, err)
		}
		ix, err := envelope.EmiratesIDIndex(ctx, keys, testEID)
		if err != nil || !bytes.Equal(ix.MAC, mac) {
			t.Fatalf("stored index does not match: %v", err)
		}
	})

	t.Run("replay returns the same customer and writes nothing", func(t *testing.T) {
		before := countRows(ctx, t, d, "customers.customers") + countRows(ctx, t, d, "customers.audit_log")
		again, err := client.CreateCustomer(onboarding, validRequest("onb-1"))
		if err != nil || !again.GetReplayed() || again.GetCustomer().GetId() != cid.String() {
			t.Fatalf("replay: %v %v", again, err)
		}
		if after := countRows(ctx, t, d, "customers.customers") + countRows(ctx, t, d, "customers.audit_log"); after != before {
			t.Fatalf("replay wrote rows: %d -> %d", before, after)
		}
	})

	t.Run("concurrent requests with one key create one customer", func(t *testing.T) {
		req := validRequest("onb-race")
		req.EmiratesId = "784-1988-7654321-5"
		var wg sync.WaitGroup
		ids := make(chan string, 4)
		for range 4 {
			wg.Go(func() {
				r, err := client.CreateCustomer(onboarding, req)
				if err != nil {
					t.Errorf("concurrent create: %v", err)
					return
				}
				ids <- r.GetCustomer().GetId()
			})
		}
		wg.Wait()
		close(ids)
		seen := map[string]bool{}
		for id := range ids {
			seen[id] = true
		}
		if len(seen) != 1 {
			t.Fatalf("customers created: %v", seen)
		}
	})

	t.Run("same key, different request", func(t *testing.T) {
		req := validRequest("onb-1")
		req.Email = "someone.else@example.ae"
		_, err := client.CreateCustomer(onboarding, req)
		wantStatus(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
	})

	t.Run("duplicate Emirates ID refused via the blind index", func(t *testing.T) {
		req := validRequest("onb-2")
		req.FullName, req.Email, req.EmiratesId = "Another Person", "another@example.ae", testEIDRaw
		_, err := client.CreateCustomer(onboarding, req)
		wantStatus(t, err, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID")
	})

	t.Run("duplicate Emirates ID refused across an index key rotation", func(t *testing.T) {
		keys.RotateIndexKey()
		req := validRequest("onb-3")
		req.EmiratesId = testEIDRaw
		_, err := client.CreateCustomer(onboarding, req)
		wantStatus(t, err, codes.AlreadyExists, "DUPLICATE_EMIRATES_ID")
		// A new number is indexed under the new version.
		req = validRequest("onb-4")
		req.EmiratesId = "784-1979-1112223-4"
		r, err := client.CreateCustomer(onboarding, req)
		if err != nil {
			t.Fatal(err)
		}
		var v int
		if err := d.Super.QueryRow(ctx, `SELECT emirates_id_index_version FROM customers.customers WHERE id = $1`,
			r.GetCustomer().GetId()).Scan(&v); err != nil || v != 2 {
			t.Fatalf("index version %d, %v", v, err)
		}
	})

	t.Run("GetCustomer masks", func(t *testing.T) {
		got, err := client.GetCustomer(as(Console, "user:staff-7"), &customersv1.GetCustomerRequest{CustomerId: cid.String()})
		if err != nil {
			t.Fatal(err)
		}
		c := got.GetCustomer()
		if c.GetFullNameMasked() != "M*** A*** H***" || c.GetMobileMasked() != "+971*******67" ||
			c.GetEmailMasked() != "m***@example.ae" || c.GetNationality() != "AE" || c.GetTier() != "basic" ||
			c.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING ||
			c.GetKycState() != customersv1.KycState_KYC_STATE_NOT_SUBMITTED ||
			c.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_NOT_SCREENED {
			t.Fatalf("customer %v", c)
		}
		raw := c.String()
		for _, v := range []string{testName, testMobile, testEmail, testEID, testEIDRaw} {
			if bytes.Contains([]byte(raw), []byte(v)) {
				t.Fatalf("GetCustomer returned %q", v)
			}
		}
	})

	t.Run("policy", func(t *testing.T) {
		_, err := client.GetCustomer(as(Payments, "system:payments"), &customersv1.GetCustomerRequest{CustomerId: cid.String()})
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = client.CreateCustomer(as(Console, "user:staff-7"), validRequest("console-1"))
		wantStatus(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
	})

	t.Run("the skeleton's other RPCs are UNIMPLEMENTED", func(t *testing.T) {
		console := as(Console, "user:staff-7")
		_, err := client.RevealCustomerPii(console, &customersv1.RevealCustomerPiiRequest{CustomerId: cid.String()})
		wantCode := func(err error) {
			t.Helper()
			if status.Code(err) != codes.Unimplemented {
				t.Fatalf("got %v", err)
			}
		}
		wantCode(err)
		_, err = client.SubmitKyc(onboarding, &customersv1.SubmitKycRequest{CustomerId: cid.String()})
		wantCode(err)
		_, err = client.GetKycStatus(console, &customersv1.GetKycStatusRequest{CustomerId: cid.String()})
		wantCode(err)
		_, err = client.GetCustomerLimits(console, &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
		wantCode(err)
	})

	t.Run("one audit row per customer created, chain intact", func(t *testing.T) {
		var customers, audits int
		if err := d.Super.QueryRow(ctx, `SELECT (SELECT count(*) FROM customers.customers),
			(SELECT count(*) FROM customers.audit_log WHERE action = 'customer.created'
			   AND service = 'onboarding' AND actor = 'system:onboarding')`).Scan(&customers, &audits); err != nil {
			t.Fatal(err)
		}
		if customers != audits || customers != 3 {
			t.Fatalf("customers %d, audit rows %d; want 3 and 3", customers, audits)
		}
		var details string
		if err := d.Super.QueryRow(ctx, `SELECT details::text FROM customers.audit_log WHERE subject = $1`, cid.String()).Scan(&details); err != nil {
			t.Fatal(err)
		}
		assertNoPII(t, details)
		problems, err := audit.Verify(ctx, d.Auditor, "customers")
		if err != nil || len(problems) != 0 {
			t.Fatalf("verify_audit: %v %v", problems, err)
		}
	})

	t.Run("no personal data in the logs", func(t *testing.T) {
		out := logs.String()
		if !bytes.Contains([]byte(out), []byte(`"msg":"grpc call"`)) || !bytes.Contains([]byte(out), []byte(cid.String())) {
			t.Fatalf("expected call logs mentioning the customer id, got:\n%s", out)
		}
		assertNoPII(t, out)
		for _, v := range []string{"Another Person", "someone.else@example.ae", "784198876543215", "784-1988-7654321-5"} {
			if bytes.Contains([]byte(out), []byte(v)) {
				t.Errorf("logs contain %q", v)
			}
		}
	})
}

func countRows(ctx context.Context, t *testing.T, d customerstest.DB, table string) int {
	t.Helper()
	var n int
	if err := d.Super.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
