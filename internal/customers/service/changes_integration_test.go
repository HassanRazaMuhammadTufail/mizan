package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Synthetic people for the change tests, none real and none on the lists
// until a test adds them.
const (
	nameChgLimits  = "Yousef Darwish Alnuaimi"
	nameChgTier    = "Amal Fikri Alshamsi"
	nameChgContact = "Bilal Qasim Almazrouei"
	nameChgFrozenA = "Tariq Wahid Alkaabi"    // listed later, confirmed, freeze lifted
	nameChgFrozenB = "Sara Mahfouz Aldhaheri" // listed later, confirmed, lift rejected

	newMobile = "+971559876543"
	newEmail  = "new.address@example.ae"
)

// The change tests' people, who must appear in no log or audit row.
var chgNames = []string{"Darwish", "Alnuaimi", "Fikri", "Alshamsi", "Qasim", "Almazrouei", "Wahid", "Alkaabi",
	"Mahfouz", "Aldhaheri"}

func (e *kycEnv) requestChange(actor, key string, cid uuid.UUID, reason string, set func(*customersv1.RequestCustomerChangeRequest)) (*customersv1.RequestCustomerChangeResponse, error) {
	req := &customersv1.RequestCustomerChangeRequest{IdempotencyKey: key, CustomerId: cid.String(), ReasonCode: reason}
	set(req)
	return e.client.RequestCustomerChange(e.as(Console, actor), req)
}

func limitChange(kind customersv1.LimitKind, amount int64, remove bool) func(*customersv1.RequestCustomerChangeRequest) {
	return func(r *customersv1.RequestCustomerChangeRequest) {
		r.Change = &customersv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{
			Kind: kind, Currency: "AED", AmountMinor: amount, Remove: remove}}
	}
}

func tierChange(tier string) func(*customersv1.RequestCustomerChangeRequest) {
	return func(r *customersv1.RequestCustomerChangeRequest) {
		r.Change = &customersv1.RequestCustomerChangeRequest_TierChange{TierChange: &customersv1.TierChange{NewTier: tier}}
	}
}

func eddClear(r *customersv1.RequestCustomerChangeRequest) {
	r.Change = &customersv1.RequestCustomerChangeRequest_EddClear{EddClear: &customersv1.EddClear{}}
}

func freezeLift(r *customersv1.RequestCustomerChangeRequest) {
	r.Change = &customersv1.RequestCustomerChangeRequest_FreezeLift{FreezeLift: &customersv1.FreezeLift{}}
}

func (e *kycEnv) approveChange(actor, id string) (*customersv1.CustomerChange, error) {
	r, err := e.client.ApproveCustomerChange(e.as(Console, actor), &customersv1.ApproveCustomerChangeRequest{ChangeId: id})
	return r.GetChange(), err
}

func (e *kycEnv) rejectChange(actor, id, reason string) (*customersv1.CustomerChange, error) {
	r, err := e.client.RejectCustomerChange(e.as(Console, actor), &customersv1.RejectCustomerChangeRequest{ChangeId: id, ReasonCode: reason})
	return r.GetChange(), err
}

// limitsOf is what payments sees through GetCustomerLimits, by kind.
func (e *kycEnv) limitsOf(t *testing.T, cid uuid.UUID) (string, map[customersv1.LimitKind]*customersv1.Limit) {
	t.Helper()
	r, err := e.client.GetCustomerLimits(e.as(Payments, "system:payments"), &customersv1.GetCustomerLimitsRequest{CustomerId: cid.String()})
	if err != nil {
		t.Fatal(err)
	}
	out := map[customersv1.LimitKind]*customersv1.Limit{}
	for _, l := range r.GetLimits() {
		out[l.GetKind()] = l
	}
	return r.GetTier(), out
}

// asPerson runs sql on the app's pool as a console person, the way the store
// does, to show what the database refuses whatever the service checks.
func (e *kycEnv) asPerson(actor, sql string, args ...any) error {
	return db.WithIdentity(context.Background(), e.d.App, db.Identity{Service: Console, Actor: actor}, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), sql, args...)
		return err
	})
}

func wantPg(t *testing.T, err error, code, constraint string) {
	t.Helper()
	pe, ok := db.AsPgError(err)
	if !ok || pe.Code != code || (constraint != "" && pe.Constraint != constraint) {
		t.Fatalf("got %v, want sqlstate %s constraint %q", err, code, constraint)
	}
}

func (e *kycEnv) auditCount(t *testing.T, action, changeID string) int {
	t.Helper()
	var n int
	if err := e.d.Super.QueryRow(context.Background(), `SELECT count(*) FROM customers.audit_log
		WHERE action = $1 AND details->>'change_id' = $2`, action, changeID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCustomerChanges(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	f := e.fixture(t)

	limitsCust, _ := e.verifiedFunded(t, f, nameChgLimits, dobOrd)

	t.Run("only the console, and only a person, may make or decide a change", func(t *testing.T) {
		for _, svc := range []string{Onboarding, Payments, AML, Prove} {
			_, err := e.client.RequestCustomerChange(e.as(svc, "user:alice"), &customersv1.RequestCustomerChangeRequest{
				IdempotencyKey: "authz", CustomerId: limitsCust.String(), ReasonCode: "x", Change: &customersv1.RequestCustomerChangeRequest_EddClear{}})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
			_, err = e.client.ApproveCustomerChange(e.as(svc, "user:bob"), &customersv1.ApproveCustomerChangeRequest{ChangeId: uuid.NewString()})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
			_, err = e.client.RejectCustomerChange(e.as(svc, "user:bob"), &customersv1.RejectCustomerChangeRequest{ChangeId: uuid.NewString(), ReasonCode: "x"})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
			_, err = e.client.ListCustomerChanges(e.as(svc, "user:bob"), &customersv1.ListCustomerChangesRequest{})
			wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		}
		_, err := e.requestChange("system:job", "authz-sys", limitsCust, "limit_review", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 1, false))
		wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		_, err = e.approveChange("system:job", uuid.NewString())
		wantRefused(t, err, codes.PermissionDenied, "RPC_NOT_ALLOWED")
		// The database refuses a job as maker too.
		wantPg(t, e.asPerson("system:job", `INSERT INTO customers.change_requests (id, customer_id, kind, reason_code, expires_at,
			request_idempotency_key, request_hash) VALUES ($1, $2, 'edd_clear', 'x', now() + interval '1 hour', 'db-sys', decode(repeat('ab', 32), 'hex'))`,
			uuid.New(), limitsCust), "23514", "change_requested_by_person")
		// Malformed requests name the field.
		_, err = e.requestChange("user:alice", "bad-1", limitsCust, "Free text!", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 1, false))
		wantRefused(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.requestChange("user:alice", "bad-2", limitsCust, "limit_review", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, -1, false))
		wantRefused(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.requestChange("user:alice", "bad-3", limitsCust, "limit_review", func(*customersv1.RequestCustomerChangeRequest) {})
		wantRefused(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.requestChange("user:alice", "bad-4", uuid.New(), "limit_review", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 1, false))
		wantRefused(t, err, codes.NotFound, "CUSTOMER_NOT_FOUND")
	})

	t.Run("a limit override takes a second person and shows in GetCustomerLimits", func(t *testing.T) {
		tier, before := e.limitsOf(t, limitsCust)
		if tier != "standard" || before[customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT].GetAmountMinor() != 5000000 ||
			before[customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT].GetOverridden() {
			t.Fatalf("before: %s %v", tier, before)
		}
		r, err := e.requestChange("user:alice", "raise-single", limitsCust, "salary_customer", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 9000000, false))
		if err != nil || r.GetChange().GetState() != customersv1.ChangeState_CHANGE_STATE_PENDING || r.GetChange().GetRequestedBy() != "user:alice" ||
			r.GetChange().GetLimitOverride().GetAmountMinor() != 9000000 || !r.GetChange().GetExpiresAt().AsTime().After(time.Now()) {
			t.Fatalf("%v %v", r, err)
		}
		c := r.GetChange()
		// Same request, same key: the same request, replayed. Another request on that key is refused.
		again, err := e.requestChange("user:alice", "raise-single", limitsCust, "salary_customer", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 9000000, false))
		if err != nil || !again.GetReplayed() || again.GetChange().GetId() != c.GetId() {
			t.Fatalf("replay %v %v", again, err)
		}
		_, err = e.requestChange("user:alice", "raise-single", limitsCust, "salary_customer", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 9900000, false))
		wantRefused(t, err, codes.AlreadyExists, "IDEMPOTENCY_KEY_REUSED")
		// One pending request per limit.
		_, err = e.requestChange("user:carol", "raise-single-2", limitsCust, "salary_customer", limitChange(customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, 7000000, false))
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_ALREADY_PENDING")
		// Nothing applies while pending.
		if _, now := e.limitsOf(t, limitsCust); now[customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT].GetAmountMinor() != 5000000 {
			t.Fatal("applied before approval")
		}

		// The maker cannot approve: refused by the service ...
		_, err = e.approveChange("user:alice", c.GetId())
		wantRefused(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
		// ... and by the database, through its approval function ...
		wantPg(t, e.asPerson("user:alice", `SELECT customers.approve_change($1)`, c.GetId()), "23514", "change_checker_is_second_person")
		// ... which is also the only way to approve.
		wantPg(t, e.asPerson("user:bob", `UPDATE customers.change_requests SET state = 'approved', decided_at = now(), decided_by = 'user:bob'
			WHERE id = $1`, c.GetId()), "MC005", "")
		wantPg(t, e.asPerson("user:bob", `INSERT INTO customers.customer_limit_overrides (customer_id, kind, currency, amount_minor, request_id)
			VALUES ($1, 'single_payment', 'AED', 1, $2)`, limitsCust, c.GetId()), "42501", "")

		done, err := e.approveChange("user:bob", c.GetId())
		if err != nil || done.GetState() != customersv1.ChangeState_CHANGE_STATE_APPROVED || done.GetDecidedBy() != "user:bob" {
			t.Fatalf("%v %v", done, err)
		}
		_, after := e.limitsOf(t, limitsCust)
		single := after[customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT]
		if single.GetAmountMinor() != 9000000 || !single.GetOverridden() || single.GetTierAmountMinor() != 5000000 {
			t.Fatalf("single %v", single)
		}
		if after[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW].GetOverridden() {
			t.Fatal("daily overridden too")
		}

		// Approving twice, by anyone, is one effect.
		for _, who := range []string{"user:bob", "user:carol"} {
			if again, err := e.approveChange(who, c.GetId()); err != nil || again.GetState() != customersv1.ChangeState_CHANGE_STATE_APPROVED || again.GetDecidedBy() != "user:bob" {
				t.Fatalf("repeat by %s: %v %v", who, again, err)
			}
		}
		if n := e.auditCount(t, "change.approved", c.GetId()); n != 1 {
			t.Fatalf("%d approval audit rows", n)
		}
		if n := e.auditCount(t, "customer.limit_overridden", c.GetId()); n != 1 {
			t.Fatalf("%d override audit rows", n)
		}
		// An approved request cannot be rejected.
		_, err = e.rejectChange("user:carol", c.GetId(), "too_high")
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_REQUEST_STATE_NOT_ALLOWED")

		// Lower the daily limit, then remove the override again.
		r, err = e.requestChange("user:alice", "lower-daily", limitsCust, "risk_review", limitChange(customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW, 2000000, false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.approveChange("user:carol", r.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		if _, now := e.limitsOf(t, limitsCust); now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW].GetAmountMinor() != 2000000 ||
			!now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW].GetOverridden() {
			t.Fatalf("daily %v", now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW])
		}
		r, err = e.requestChange("user:alice", "remove-daily", limitsCust, "risk_review_closed", limitChange(customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW, 0, true))
		if err != nil || !r.GetChange().GetLimitOverride().GetRemove() {
			t.Fatalf("%v %v", r, err)
		}
		if _, err := e.approveChange("user:bob", r.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		if _, now := e.limitsOf(t, limitsCust); now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW].GetAmountMinor() != 10000000 ||
			now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW].GetOverridden() {
			t.Fatalf("daily after removal %v", now[customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW])
		}
	})

	tierCust, _ := e.verifiedFunded(t, f, nameChgTier, dobOrd)
	t.Run("a tier change: rejected, then approved; the database refuses it without approval", func(t *testing.T) {
		r, err := e.requestChange("user:alice", "tier-1", tierCust, "wealth_onboarding", tierChange("premium"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.rejectChange("user:alice", r.GetChange().GetId(), "not_eligible")
		wantRefused(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
		rej, err := e.rejectChange("user:bob", r.GetChange().GetId(), "not_eligible")
		if err != nil || rej.GetState() != customersv1.ChangeState_CHANGE_STATE_REJECTED || rej.GetDecisionReason() != "not_eligible" || rej.GetDecidedBy() != "user:bob" {
			t.Fatalf("%v %v", rej, err)
		}
		if again, err := e.rejectChange("user:carol", r.GetChange().GetId(), "not_eligible"); err != nil || again.GetDecidedBy() != "user:bob" {
			t.Fatalf("repeat reject %v %v", again, err)
		}
		_, err = e.approveChange("user:carol", r.GetChange().GetId())
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_REQUEST_STATE_NOT_ALLOWED")
		if got := e.staffView(t, tierCust); got.GetTier() != "standard" {
			t.Fatalf("rejected change applied: %s", got.GetTier())
		}
		// The app cannot change the tier on its own, only raise basic to standard.
		wantPg(t, e.asPerson("user:bob", `UPDATE customers.customers SET tier = 'premium' WHERE id = $1`, tierCust), "MC007", "")
		// The same tier is not a change.
		_, err = e.requestChange("user:alice", "tier-same", tierCust, "wealth_onboarding", tierChange("standard"))
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_NOT_ALLOWED")
		_, err = e.requestChange("user:alice", "tier-none", tierCust, "wealth_onboarding", tierChange("platinum"))
		wantRefused(t, err, codes.InvalidArgument, "INVALID_REQUEST")

		r, err = e.requestChange("user:alice", "tier-2", tierCust, "wealth_onboarding", tierChange("premium"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.approveChange("user:bob", r.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		tier, ls := e.limitsOf(t, tierCust)
		if tier != "premium" || ls[customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT].GetAmountMinor() != 20000000 {
			t.Fatalf("after tier change %s %v", tier, ls)
		}
	})

	t.Run("stale requests expire and cannot be approved; EDD is cleared only by an approved request", func(t *testing.T) {
		pep, _ := e.person(t, namePEP, dobPEP)
		if !e.staffView(t, pep).GetEnhancedDueDiligence() {
			t.Fatal("PEP not flagged")
		}
		// The app cannot clear the flag on its own.
		wantPg(t, e.asPerson("user:bob", `UPDATE customers.customers SET enhanced_due_diligence = false WHERE id = $1`, pep), "MC007", "")

		e.svc.changeTTL = 2 * time.Second
		r, err := e.requestChange("user:alice", "edd-stale", pep, "edd_completed", eddClear)
		if err != nil {
			t.Fatal(err)
		}
		r2, err := e.requestChange("user:alice", "tier-stale", tierCust, "downgrade", tierChange("standard"))
		e.svc.changeTTL = DefaultChangeTTL
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2500 * time.Millisecond)

		// A late approval is refused and expires the request; nothing changes.
		_, err = e.approveChange("user:bob", r.GetChange().GetId())
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_REQUEST_EXPIRED")
		// The database refuses it too, whatever the service checks.
		wantPg(t, e.asPerson("user:bob", `SELECT customers.approve_change($1)`, r2.GetChange().GetId()), "MC006", "")
		if !e.staffView(t, pep).GetEnhancedDueDiligence() {
			t.Fatal("an expired request cleared the flag")
		}
		got, err := e.client.ListCustomerChanges(e.as(Console, "user:bob"), &customersv1.ListCustomerChangesRequest{CustomerId: pep.String()})
		if err != nil || len(got.GetChanges()) != 1 || got.GetChanges()[0].GetState() != customersv1.ChangeState_CHANGE_STATE_EXPIRED {
			t.Fatalf("%v %v", got, err)
		}
		// The sweep expires the other one.
		if n, err := e.svc.ExpireChangeRequests(ctx); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		if n, err := e.svc.ExpireChangeRequests(ctx); err != nil || n != 0 {
			t.Fatalf("second sweep %d %v", n, err)
		}
		if e.staffView(t, tierCust).GetTier() != "premium" {
			t.Fatal("an expired tier change applied")
		}
		if e.auditCount(t, "change.expired", r.GetChange().GetId()) != 1 || e.auditCount(t, "change.expired", r2.GetChange().GetId()) != 1 {
			t.Fatal("expiry not audited")
		}
		_, err = e.rejectChange("user:bob", r2.GetChange().GetId(), "late")
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_REQUEST_STATE_NOT_ALLOWED")

		// A fresh request, approved in time, clears it.
		r, err = e.requestChange("user:alice", "edd-fresh", pep, "edd_completed", eddClear)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.approveChange("user:bob", r.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		if e.staffView(t, pep).GetEnhancedDueDiligence() {
			t.Fatal("flag not cleared")
		}
		_, err = e.requestChange("user:alice", "edd-again", pep, "edd_completed", eddClear)
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_NOT_ALLOWED")
	})

	t.Run("a contact change: masked in responses, field names only in the audit log", func(t *testing.T) {
		cid, _ := e.person(t, nameChgContact, dobOrd)
		r, err := e.requestChange("user:alice", "contact-1", cid, "customer_request", func(r *customersv1.RequestCustomerChangeRequest) {
			r.Change = &customersv1.RequestCustomerChangeRequest_ContactChange{ContactChange: &customersv1.ContactChange{
				Mobile: newMobile, Email: strings.ToUpper(newEmail)}}
		})
		if err != nil {
			t.Fatal(err)
		}
		cc := r.GetChange().GetContactChange()
		if cc.GetMobile() == newMobile || cc.GetEmail() == newEmail || !strings.HasSuffix(cc.GetEmail(), "@example.ae") {
			t.Fatalf("not masked: %v", cc)
		}
		_, err = e.requestChange("user:alice", "contact-bad", cid, "customer_request", func(r *customersv1.RequestCustomerChangeRequest) {
			r.Change = &customersv1.RequestCustomerChangeRequest_ContactChange{ContactChange: &customersv1.ContactChange{Mobile: "0501234567"}}
		})
		wantRefused(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		if _, err := e.approveChange("user:bob", r.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
		var mobile, email string
		if err := e.d.Super.QueryRow(ctx, `SELECT mobile, email FROM customers.customers WHERE id = $1`, cid).Scan(&mobile, &email); err != nil {
			t.Fatal(err)
		}
		if mobile != newMobile || email != newEmail {
			t.Fatal("contact details not changed")
		}
		var details string
		if err := e.d.Super.QueryRow(ctx, `SELECT details::text FROM customers.audit_log WHERE action = 'customer.contact_changed'
			AND details->>'change_id' = $1`, r.GetChange().GetId()).Scan(&details); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(details, `"mobile"`) || !strings.Contains(details, `"email"`) {
			t.Fatalf("audit details %s", details)
		}
		// The reporting role sees the request but not the new values.
		if _, err := e.d.Reader.Exec(ctx, `SELECT new_mobile FROM customers.change_requests`); err == nil {
			t.Fatal("the reader selected a new mobile number")
		}
		var n int
		if err := e.d.Reader.QueryRow(ctx, `SELECT count(*) FROM customers.change_requests WHERE kind = 'contact_change'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("reader sees %d, %v", n, err)
		}
	})

	// Two customers who become confirmed sanctions matches with frozen accounts.
	files := copyLists(t)
	lists, err := LoadLists(files, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	e.svc.lists = lists
	frozenA, acctA := e.verifiedFunded(t, f, nameChgFrozenA, dobOrd)
	frozenB, acctB := e.verifiedFunded(t, f, nameChgFrozenB, dobOrd)
	listIndividuals(t, files.UN, [4]string{"Tariq", "Wahid", "Alkaabi", "1992-05-05"}, [4]string{"Sara", "Mahfouz", "Aldhaheri", "1992-05-05"})
	if changed, err := lists.Reload(); err != nil || !changed {
		t.Fatalf("reload %v %v", changed, err)
	}
	if st, err := e.svc.RescreenAll(ctx); err != nil || st.NewCases != 2 {
		t.Fatalf("rescreen %+v %v", st, err)
	}
	for _, cid := range []uuid.UUID{frozenA, frozenB} {
		if _, err := e.resolve("user:alice", e.caseOf(t, cid), customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM); err != nil {
			t.Fatal(err)
		}
		if s := e.ledgerStatus(t, cid); s != "frozen" {
			t.Fatalf("ledger %s", s)
		}
	}

	t.Run("lifting a confirmed freeze: two people, in customers and in the ledger", func(t *testing.T) {
		caseA := e.caseOf(t, frozenA)
		// Nothing else lifts it: not a dismissal, not the database on its own.
		_, err := e.resolve("user:carol", caseA, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS)
		wantRefused(t, err, codes.FailedPrecondition, "SCREENING_CASE_STATE_NOT_ALLOWED")
		wantPg(t, e.asPerson("user:dave", `UPDATE customers.screening_cases SET state = 'dismissed', decided_at = now(), decided_by = 'user:carol',
			approved_at = now(), approved_by = 'user:dave' WHERE id = $1`, caseA.GetId()), "MC004", "")
		// A customer with no confirmed case has nothing to lift.
		_, err = e.requestChange("user:carol", "lift-none", limitsCust, "delisted", freezeLift)
		wantRefused(t, err, codes.FailedPrecondition, "CHANGE_NOT_ALLOWED")

		r, err := e.requestChange("user:carol", "lift-a", frozenA, "delisted", freezeLift)
		if err != nil {
			t.Fatal(err)
		}
		c := r.GetChange()
		if c.GetState() != customersv1.ChangeState_CHANGE_STATE_PENDING || c.GetScreeningCaseId() != caseA.GetId() || !c.GetLedgerChangeRequested() {
			t.Fatalf("%v", c)
		}
		// Nothing is lifted yet, in customers or the ledger.
		if s := e.ledgerStatus(t, frozenA); s != "frozen" {
			t.Fatalf("ledger %s before approval", s)
		}
		if err := e.pay(f, acctA, 100); err == nil {
			t.Fatal("paid before approval")
		}
		// Repeating the request makes no second ledger request.
		before := e.ledgerChangeRequests(t, acctA)
		if again, err := e.requestChange("user:carol", "lift-a", frozenA, "delisted", freezeLift); err != nil || !again.GetReplayed() {
			t.Fatalf("%v %v", again, err)
		}
		if after := e.ledgerChangeRequests(t, acctA); after != before {
			t.Fatalf("ledger requests %d -> %d", before, after)
		}

		// The maker cannot approve, in customers or in the ledger.
		_, err = e.approveChange("user:carol", c.GetId())
		wantRefused(t, err, codes.PermissionDenied, "SAME_MAKER_AND_CHECKER")
		var ledgerChange uuid.UUID
		if err := e.d.Super.QueryRow(ctx, `SELECT ledger_change_id FROM customers.change_requests WHERE id = $1`, c.GetId()).Scan(&ledgerChange); err != nil {
			t.Fatal(err)
		}
		_, lerr := e.lraw.ApproveAccountChange(ledgerCtx("customers", "user:carol"), &ledgerv1.ApproveAccountChangeRequest{ChangeId: ledgerChange.String()})
		if lerr == nil || ledgererr.Reason(lerr) != "SAME_MAKER_AND_CHECKER" {
			t.Fatalf("the ledger let the maker approve: %v", lerr)
		}

		done, err := e.approveChange("user:dave", c.GetId())
		if err != nil || done.GetState() != customersv1.ChangeState_CHANGE_STATE_APPROVED || done.GetDecidedBy() != "user:dave" {
			t.Fatalf("%v %v", done, err)
		}
		got := e.staffView(t, frozenA)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR {
			t.Fatalf("not restored: %v %v", got.GetStatus(), got.GetScreeningStatus())
		}
		lacc, err := e.lraw.GetAccount(ledgerCtx("customers", "system:test"), &ledgerv1.GetAccountRequest{AccountId: acctA})
		if err != nil || lacc.GetStatus() != ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE {
			t.Fatalf("ledger account %v %v", lacc, err)
		}
		if err := e.pay(f, acctA, 100); err != nil {
			t.Fatalf("a lifted account cannot pay: %v", err)
		}
		var state, decidedBy, approvedBy string
		var lift uuid.UUID
		if err := e.d.Super.QueryRow(ctx, `SELECT state::text, decided_by, approved_by, lift_request_id FROM customers.screening_cases WHERE id = $1`,
			caseA.GetId()).Scan(&state, &decidedBy, &approvedBy, &lift); err != nil {
			t.Fatal(err)
		}
		if state != "dismissed" || decidedBy != "user:carol" || approvedBy != "user:dave" || lift.String() != c.GetId() {
			t.Fatalf("case %s %s %s %s", state, decidedBy, approvedBy, lift)
		}
		// Approving again changes nothing: one approval in customers, one in the ledger.
		if again, err := e.approveChange("user:erin", c.GetId()); err != nil || again.GetDecidedBy() != "user:dave" {
			t.Fatalf("%v %v", again, err)
		}
		var approvals int
		if err := e.ldb.Owner.QueryRow(ctx, `SELECT count(*) FROM ledger.account_change_approvals WHERE request_id = $1`, ledgerChange).Scan(&approvals); err != nil || approvals != 1 {
			t.Fatalf("ledger approvals %d %v", approvals, err)
		}
		for _, a := range []string{"change.approved", "screening.freeze_lifted"} {
			if n := e.auditCount(t, a, c.GetId()); n != 1 {
				t.Fatalf("%s audit rows: %d", a, n)
			}
		}
	})

	t.Run("a rejected freeze lift leaves the account frozen, even if the ledger had lifted it", func(t *testing.T) {
		r, err := e.requestChange("user:carol", "lift-b", frozenB, "delisted", freezeLift)
		if err != nil {
			t.Fatal(err)
		}
		var ledgerChange uuid.UUID
		if err := e.d.Super.QueryRow(ctx, `SELECT ledger_change_id FROM customers.change_requests WHERE id = $1`, r.GetChange().GetId()).Scan(&ledgerChange); err != nil {
			t.Fatal(err)
		}
		// Someone approves the ledger request outside the customers service.
		if _, err := e.lraw.ApproveAccountChange(ledgerCtx("customers", "user:mallory"), &ledgerv1.ApproveAccountChangeRequest{ChangeId: ledgerChange.String()}); err != nil {
			t.Fatal(err)
		}
		if s := e.ledgerStatus(t, frozenB); s != "active" {
			t.Fatalf("ledger %s", s)
		}
		rej, err := e.rejectChange("user:dave", r.GetChange().GetId(), "still_listed")
		if err != nil || rej.GetState() != customersv1.ChangeState_CHANGE_STATE_REJECTED {
			t.Fatalf("%v %v", rej, err)
		}
		if s := e.ledgerStatus(t, frozenB); s != "frozen" {
			t.Fatalf("ledger %s after the rejection", s)
		}
		if err := e.pay(f, acctB, 100); err == nil {
			t.Fatal("paid after a rejected lift")
		}
		got := e.staffView(t, frozenB)
		if got.GetStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED || got.GetScreeningStatus() != customersv1.ScreeningStatus_SCREENING_STATUS_CONFIRMED_MATCH {
			t.Fatalf("%v %v", got.GetStatus(), got.GetScreeningStatus())
		}
		if c := e.caseOf(t, frozenB); c.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED || !c.GetLedgerSynced() {
			t.Fatalf("case %v", c)
		}
	})

	t.Run("the pending list, and nothing in a request is ever personal data in the audit log or logs", func(t *testing.T) {
		pending, err := e.client.ListCustomerChanges(e.as(Console, "user:bob"), &customersv1.ListCustomerChangesRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pending.GetChanges() {
			if c.GetState() != customersv1.ChangeState_CHANGE_STATE_PENDING {
				t.Fatalf("pending list has %v", c.GetState())
			}
		}
		rows, err := e.d.Super.Query(ctx, `SELECT action, details::text FROM customers.audit_log
			WHERE action LIKE 'change.%' OR action IN ('customer.limit_overridden', 'customer.tier_changed', 'customer.edd_cleared',
			'customer.contact_changed', 'screening.freeze_lifted') ORDER BY seq`)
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
		for _, a := range []string{"change.requested", "change.ledger_requested", "change.approved", "change.rejected", "change.expired",
			"customer.limit_overridden", "customer.tier_changed", "customer.edd_cleared", "customer.contact_changed", "screening.freeze_lifted"} {
			if seen[a] == 0 {
				t.Errorf("no %s audit row (have %v)", a, seen)
			}
		}
		for where, text := range map[string]string{"audit log": all.String(), "service logs": e.logs.String()} {
			low := strings.ToLower(text)
			for _, v := range append(append([]string{newMobile, strings.TrimPrefix(newMobile, "+"), newEmail, "new.address", testMobile, testEmail}, chgNames...), forbiddenNames...) {
				if strings.Contains(low, strings.ToLower(v)) {
					t.Errorf("%s contains %q", where, v)
				}
			}
		}
	})
}
