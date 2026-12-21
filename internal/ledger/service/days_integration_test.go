package service_test

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
)

var eod = as("eod", "system:eod")

func pbDay(t time.Time) *date.Date {
	return &date.Date{Year: int32(t.Year()), Month: int32(t.Month()), Day: int32(t.Day())} //nolint:gosec // test dates
}

func dayOf(d *date.Date) time.Time {
	return time.Date(int(d.GetYear()), time.Month(d.GetMonth()), int(d.GetDay()), 0, 0, 0, 0, time.UTC)
}

// fakeSigner signs with a hash, so seal_signed can be checked without OpenBao.
type fakeSigner struct{}

func (fakeSigner) Sign(_ context.Context, digest []byte) (string, int, error) {
	sum := sha256.Sum256(digest)
	return seal.FormatSignature(1, sum[:]), 1, nil
}

func (fakeSigner) Verify(context.Context, []byte, string) (bool, error) { return true, nil }

func TestIntegrationBusinessDays(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dubai, err := worker.Dubai()
	if err != nil {
		t.Fatal(err)
	}
	// The service's clock: noon in Dubai on a given business date.
	var clock atomic.Pointer[time.Time]
	start := time.Now()
	clock.Store(&start)
	setToday := func(d time.Time) {
		noon := time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, dubai)
		clock.Store(&noon)
	}
	service.SetNow(e.svc, func() time.Time { return *clock.Load() })
	sealer, err := seal.NewSealer(fakeSigner{}, seal.DefaultKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	var seals atomic.Int64
	e.svc.SetSealer(func(ctx context.Context) (int, error) {
		seals.Add(1)
		return sealer.SignPending(ctx, e.db.App)
	})

	open := func(t *testing.T) *ledgerv1.BusinessDay {
		t.Helper()
		return must(e.client.GetBusinessDay(eod, &ledgerv1.GetBusinessDayRequest{}))(t)
	}
	closeAudits := func(d time.Time) int {
		return e.count(`SELECT count(*) FROM ledger.audit_log WHERE action = 'business_day.closed' AND subject = $1`,
			d.Format(time.DateOnly))
	}

	t.Run("get the open day and a closed one", func(t *testing.T) {
		d := open(t)
		if d.GetStatus() != ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_OPEN || d.GetClosedAt() != nil ||
			d.GetSealSigned() || d.GetOpenedAt() == nil || d.GetBusinessDate() == nil {
			t.Fatalf("open day = %v", d)
		}
		same := must(e.client.GetBusinessDay(eod, &ledgerv1.GetBusinessDayRequest{BusinessDate: d.GetBusinessDate()}))(t)
		if dayOf(same.GetBusinessDate()) != dayOf(d.GetBusinessDate()) || same.GetStatus() != d.GetStatus() {
			t.Fatalf("by date = %v", same)
		}
		_, err := e.client.GetBusinessDay(eod, &ledgerv1.GetBusinessDayRequest{BusinessDate: pbDay(dayOf(d.GetBusinessDate()).AddDate(-1, 0, 0))})
		wantErr(t, err, codes.NotFound, "BUSINESS_DAY_NOT_FOUND")
		_, err = e.client.GetBusinessDay(eod, &ledgerv1.GetBusinessDayRequest{BusinessDate: &date.Date{Year: 2026, Month: 2, Day: 30}})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.GetBusinessDay(eod, &ledgerv1.GetBusinessDayRequest{BusinessDate: &date.Date{Year: 2026, Month: 2}})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})

	t.Run("expired holds not yet voided are counted", func(t *testing.T) {
		a := e.customer(0)
		e.fund(a, 1000)
		before := open(t).GetUnresolvedExpiredHolds()
		h := hold("expiring-"+uuid.NewString(), a, e.cards, 100)
		h.ExpiresAt = timestamppb.New(time.Now().Add(time.Hour))
		must(e.client.CreateHold(payments, h))(t)
		if got := open(t).GetUnresolvedExpiredHolds(); got != before {
			t.Fatalf("a live hold was counted: %d", got)
		}
		e.exec(`INSERT INTO ledger.test_clock (at) VALUES (now() + interval '2 hours')`)
		defer e.exec(`DELETE FROM ledger.test_clock`)
		if got := open(t).GetUnresolvedExpiredHolds(); got != before+1 {
			t.Fatalf("unresolved expired holds = %d, want %d", got, before+1)
		}
		e.exec(`SELECT ledger.expire_holds(100)`)
		if got := open(t).GetUnresolvedExpiredHolds(); got != 0 {
			t.Fatalf("after hold expiry = %d, want 0", got)
		}
	})

	t.Run("close refusals", func(t *testing.T) {
		d := dayOf(open(t).GetBusinessDate())
		setToday(d)
		_, err := e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d.AddDate(0, 0, 1))})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST") // after today in Dubai
		// Tomorrow, asking for the day after the open one: refused, nothing closed.
		setToday(d.AddDate(0, 0, 1))
		_, err = e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d.AddDate(0, 0, 1))})
		wantErr(t, err, codes.FailedPrecondition, "DAY_NOT_OPEN")
		_, err = e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d.AddDate(-1, 0, 0))})
		wantErr(t, err, codes.NotFound, "BUSINESS_DAY_NOT_FOUND")
		_, err = e.client.CloseBusinessDay(context.Background(), &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d)})
		wantErr(t, err, codes.Unauthenticated, "IDENTITY_MISSING")
		if got := dayOf(open(t).GetBusinessDate()); got != d {
			t.Fatalf("a refused close moved the open day to %s", got.Format(time.DateOnly))
		}
	})

	t.Run("close the open day, seal it, and again is idempotent", func(t *testing.T) {
		d := dayOf(open(t).GetBusinessDate())
		setToday(d)
		got := must(e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d)}))(t)
		if dayOf(got.GetBusinessDate()) != d || got.GetStatus() != ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED ||
			got.GetClosedAt() == nil || !got.GetSealSigned() {
			t.Fatalf("closed day = %v", got)
		}
		if next := dayOf(open(t).GetBusinessDate()); next != d.AddDate(0, 0, 1) {
			t.Fatalf("open day after the close = %s", next.Format(time.DateOnly))
		}
		again := must(e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d)}))(t)
		if !again.GetClosedAt().AsTime().Equal(got.GetClosedAt().AsTime()) || again.GetStatus() != got.GetStatus() {
			t.Fatalf("second close = %v, want %v", again, got)
		}
		if next := dayOf(open(t).GetBusinessDate()); next != d.AddDate(0, 0, 1) {
			t.Fatalf("the repeated close moved the open day to %s", next.Format(time.DateOnly))
		}
		if n := closeAudits(d); n != 1 {
			t.Fatalf("close audit rows for %s = %d", d.Format(time.DateOnly), n)
		}
		if n := e.count(`SELECT count(*) FROM ledger.audit_log WHERE action = 'business_day.closed' AND service = 'eod' AND actor = 'system:eod'`); n != 1 {
			t.Fatalf("close audited as eod/system:eod %d times", n)
		}
		if seals.Load() == 0 {
			t.Fatal("sealer not called")
		}
		if n := e.count(`SELECT count(*) FROM ledger.verify_ledger()`); n != 0 {
			t.Fatalf("verify_ledger found %d problems", n)
		}
	})

	t.Run("racing the worker's cut-off close: D closes once, D+1 never", func(t *testing.T) {
		cut, err := worker.ParseCutoff("18:00", dubai)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 12; i++ {
			d := dayOf(open(t).GetBusinessDate())
			after := cut.At(time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, dubai)).Add(time.Minute)
			clock.Store(&after) // still D in Dubai, past D's cut-off, before D+1's
			jobs := make([]*worker.CloseBusinessDay, 2)
			runners := make([]*worker.Runner, 2)
			for k, p := range []*pgxpool.Pool{e.db.App, e.db.App} {
				j, err := worker.NewCloseBusinessDay(cut, time.Hour, nil)
				if err != nil {
					t.Fatal(err)
				}
				j.Now = func() time.Time { return after }
				r, err := worker.NewRunner(p, worker.Options{Logger: slog.New(slog.DiscardHandler)}, j)
				if err != nil {
					t.Fatal(err)
				}
				jobs[k], runners[k] = j, r
			}
			var wg sync.WaitGroup
			results := make(chan *ledgerv1.BusinessDay, 3)
			for k := range jobs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := runners[k].RunOnce(ctx, jobs[k]); err != nil {
						t.Error(err)
					}
				}()
			}
			for k := 0; k < 3; k++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got, err := e.client.CloseBusinessDay(eod, &ledgerv1.CloseBusinessDayRequest{BusinessDate: pbDay(d)})
					if err != nil {
						t.Error(err)
						return
					}
					results <- got
				}()
			}
			wg.Wait()
			close(results)
			for got := range results {
				if dayOf(got.GetBusinessDate()) != d || got.GetStatus() != ledgerv1.BusinessDayStatus_BUSINESS_DAY_STATUS_CLOSED {
					t.Fatalf("round %d: RPC returned %v", i, got)
				}
			}
			if next := dayOf(open(t).GetBusinessDate()); next != d.AddDate(0, 0, 1) {
				t.Fatalf("round %d: open day %s, want %s", i, next.Format(time.DateOnly), d.AddDate(0, 0, 1).Format(time.DateOnly))
			}
			if n := closeAudits(d); n != 1 {
				t.Fatalf("round %d: %s closed %d times", i, d.Format(time.DateOnly), n)
			}
			if n := closeAudits(d.AddDate(0, 0, 1)); n != 0 {
				t.Fatalf("round %d: D+1 was closed", i)
			}
		}
		if n := e.count(`SELECT count(*) FROM ledger.verify_ledger()`); n != 0 {
			t.Fatalf("verify_ledger found %d problems", n)
		}
	})

	t.Run("list accounts by class and activity, paged", func(t *testing.T) {
		idle := e.customer(0)
		busy := e.customer(0)
		e.fund(busy, 500)
		today := dayOf(open(t).GetBusinessDate())

		var all []*ledgerv1.Account
		tok := ""
		pages := 0
		for {
			r := must(e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{
				AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, PageSize: 2, PageToken: tok}))(t)
			all = append(all, r.GetAccounts()...)
			pages++
			if tok = r.GetNextPageToken(); tok == "" {
				break
			}
		}
		if want := e.count(`SELECT count(*) FROM ledger.accounts WHERE account_class = 'customer'`); len(all) != want || pages < 2 {
			t.Fatalf("listed %d customer accounts in %d pages, want %d", len(all), pages, want)
		}
		seen := map[string]bool{}
		for i, a := range all {
			if a.GetAccountClass() != ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER || a.GetCode() == "" || a.GetCurrency() != "AED" ||
				a.GetStatus() == ledgerv1.AccountStatus_ACCOUNT_STATUS_UNSPECIFIED || a.GetCustomerId() == "" {
				t.Fatalf("account = %v", a)
			}
			if a.GetPostedBalanceMinor() != 0 || a.GetBalanceAsOf() != nil {
				t.Fatalf("balances leaked into the list: %v", a)
			}
			if i > 0 && all[i-1].GetId() >= a.GetId() {
				t.Fatal("not in id order")
			}
			seen[a.GetId()] = true
		}
		if !seen[idle] || !seen[busy] {
			t.Fatal("an account is missing")
		}

		active := must(e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, ActiveThrough: pbDay(today), PageSize: 500}))(t)
		ids := map[string]bool{}
		for _, a := range active.GetAccounts() {
			ids[a.GetId()] = true
		}
		if !ids[busy] || ids[idle] {
			t.Fatalf("active_through: busy=%v idle=%v", ids[busy], ids[idle])
		}
		before := must(e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{ActiveThrough: pbDay(today.AddDate(0, 0, -1)), PageSize: 500}))(t)
		for _, a := range before.GetAccounts() {
			if a.GetId() == busy {
				t.Fatal("an account first active today was listed as active yesterday")
			}
		}
		settlement := must(e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT}))(t)
		if len(settlement.GetAccounts()) < 2 {
			t.Fatalf("settlement accounts = %d", len(settlement.GetAccounts()))
		}

		first := must(e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{PageSize: 1}))(t)
		_, err := e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{PageSize: 1, PageToken: first.GetNextPageToken(),
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST") // token from other filters
		_, err = e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{PageToken: "garbage!"})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{AccountClass: ledgerv1.AccountClass(99)})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.ListAccounts(eod, &ledgerv1.ListAccountsRequest{PageSize: -1})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
	})
}

func TestIntegrationCancelAndExpireAccountChange(t *testing.T) {
	e := newEnv(t)
	frozenCustomer := func(t *testing.T) string {
		t.Helper()
		c := e.customer(0)
		must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: c,
			NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_SANCTIONS}))(t)
		return c
	}
	lift := func(t *testing.T, c string) *ledgerv1.AccountChange {
		t.Helper()
		ch := must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: c,
			NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_NONE}))(t)
		if ch.GetState() != ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_PENDING || ch.GetApplied() || ch.GetExpiresAt() == nil {
			t.Fatalf("lift = %v", ch)
		}
		return ch
	}
	status := func(t *testing.T, c string) ledgerv1.AccountStatus {
		t.Helper()
		return must(e.client.GetAccount(alice, &ledgerv1.GetAccountRequest{AccountId: c}))(t).GetStatus()
	}

	t.Run("a new request expires in seven days", func(t *testing.T) {
		ch := lift(t, frozenCustomer(t))
		left := time.Until(ch.GetExpiresAt().AsTime())
		if left < 7*24*time.Hour-time.Hour || left > 7*24*time.Hour+time.Hour {
			t.Fatalf("expires in %v", left)
		}
	})

	t.Run("cancelled, then approval refused (a rejected sanctions lift)", func(t *testing.T) {
		c := frozenCustomer(t)
		ch := lift(t, c)
		got := must(e.client.CancelAccountChange(as("customers", "system:screening"),
			&ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "lift rejected in customers"}))(t)
		if got.GetState() != ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_CANCELLED ||
			got.GetCancelledBy() != "customers/system:screening" || got.GetCancelledAt() == nil ||
			got.GetCancelReason() != "lift rejected in customers" {
			t.Fatalf("cancelled = %v", got)
		}
		_, err := e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: ch.GetId()})
		wantErr(t, err, codes.FailedPrecondition, "CHANGE_CANCELLED")
		if s := status(t, c); s != ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN {
			t.Fatalf("account %v after a cancelled lift was approved", s)
		}
		again := must(e.client.CancelAccountChange(bob, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "again"}))(t)
		if again.GetCancelReason() != "lift rejected in customers" || again.GetCancelledBy() != "customers/system:screening" {
			t.Fatalf("second cancel changed the record: %v", again)
		}
		if n := e.count(`SELECT count(*) FROM ledger.audit_log WHERE action = 'account.change_cancelled' AND details->>'request' = $1`, ch.GetId()); n != 1 {
			t.Fatalf("cancel audit rows = %d", n)
		}
	})

	t.Run("expired, then approval refused", func(t *testing.T) {
		c := frozenCustomer(t)
		ch := lift(t, c)
		e.exec(`INSERT INTO ledger.test_clock (at) VALUES (now() + interval '7 days 1 minute')`)
		defer e.exec(`DELETE FROM ledger.test_clock`)
		_, err := e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: ch.GetId()})
		wantErr(t, err, codes.FailedPrecondition, "CHANGE_EXPIRED")
		if s := status(t, c); s != ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN {
			t.Fatalf("account %v after an expired lift was approved", s)
		}
		// Still cancellable, so customers can close its side either way.
		got := must(e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "expired in customers"}))(t)
		if got.GetState() != ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_CANCELLED {
			t.Fatalf("state = %v", got.GetState())
		}
	})

	t.Run("refusals", func(t *testing.T) {
		c := frozenCustomer(t)
		ch := lift(t, c)
		_, err := e.client.CancelAccountChange(as("payments", "system:test"), &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "x"})
		wantErr(t, err, codes.PermissionDenied, "NOT_REQUESTER")
		_, err = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId()})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: string(make([]byte, 201))})
		wantErr(t, err, codes.InvalidArgument, "INVALID_REQUEST")
		_, err = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: uuid.NewString(), Reason: "x"})
		wantErr(t, err, codes.NotFound, "CHANGE_NOT_FOUND")

		approved := must(e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: ch.GetId()}))(t)
		if approved.GetState() != ledgerv1.AccountChangeState_ACCOUNT_CHANGE_STATE_APPLIED {
			t.Fatalf("approved state = %v", approved.GetState())
		}
		_, err = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "too late"})
		wantErr(t, err, codes.FailedPrecondition, "CHANGE_ALREADY_APPROVED")
		// An approved change stays applied after its expiry; a second approval
		// is still "already approved", not "expired".
		e.exec(`INSERT INTO ledger.test_clock (at) VALUES (now() + interval '8 days')`)
		defer e.exec(`DELETE FROM ledger.test_clock`)
		_, err = e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: ch.GetId()})
		wantErr(t, err, codes.FailedPrecondition, "CHANGE_ALREADY_APPROVED")

		// A freeze takes effect at once and has nothing to cancel.
		freeze := must(e.client.RequestAccountChange(alice, &ledgerv1.RequestAccountChangeRequest{AccountId: e.customer(0),
			NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_FRAUD}))(t)
		_, err = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: freeze.GetId(), Reason: "x"})
		wantErr(t, err, codes.NotFound, "CHANGE_NOT_FOUND")
	})

	t.Run("cancel racing approve: exactly one wins", func(t *testing.T) {
		for i := 0; i < 10; i++ {
			c := frozenCustomer(t)
			ch := lift(t, c)
			var wg sync.WaitGroup
			var cancelErr, approveErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, cancelErr = e.client.CancelAccountChange(alice, &ledgerv1.CancelAccountChangeRequest{ChangeId: ch.GetId(), Reason: "race"})
			}()
			go func() {
				defer wg.Done()
				_, approveErr = e.client.ApproveAccountChange(bob, &ledgerv1.ApproveAccountChangeRequest{ChangeId: ch.GetId()})
			}()
			wg.Wait()
			if (cancelErr == nil) == (approveErr == nil) {
				t.Fatalf("round %d: cancel err %v, approve err %v; want exactly one to succeed", i, cancelErr, approveErr)
			}
			s := status(t, c)
			if approveErr == nil && s != ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE ||
				cancelErr == nil && s != ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN {
				t.Fatalf("round %d: status %v, cancel err %v, approve err %v", i, s, cancelErr, approveErr)
			}
		}
	})
}
