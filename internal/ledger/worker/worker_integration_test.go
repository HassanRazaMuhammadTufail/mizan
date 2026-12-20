package worker

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgertest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// *seal.Sealer is what cmd/ledger passes as the day close's sealer.
var _ SealSigner = (*seal.Sealer)(nil)

var payments = db.Identity{Service: "payments", Actor: "system:worker-test"}

type fixture struct {
	db     ledgertest.DB
	st     *store.Store
	settle uuid.UUID
	income uuid.UUID // hot
}

func newFixture(t *testing.T) *fixture {
	d := ledgertest.New(t)
	st := store.New(d.App)
	f := &fixture{db: d, st: st}
	var err error
	ctx := context.Background()
	if f.settle, err = st.GetAccountByCode(ctx, payments, "settlement:aani:AED"); err != nil {
		t.Fatal(err)
	}
	if f.income, err = st.GetAccountByCode(ctx, payments, "income:fees:AED"); err != nil {
		t.Fatal(err)
	}
	return f
}

func hashOf(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func newTxn(kind sqlcgen.LedgerTxnKind, code string) sqlcgen.InsertTransactionParams {
	key := uuid.NewString()
	return sqlcgen.InsertTransactionParams{ID: uuid.New(), Kind: kind, Code: code, IdempotencyKey: key, RequestHash: hashOf(key)}
}

func leg(acct uuid.UUID, side sqlcgen.LedgerEntrySide, amount int64) store.Leg {
	return store.Leg{AccountID: acct, Currency: "AED", Side: side, Amount: amount}
}

const (
	debit  = sqlcgen.LedgerEntrySideDebit
	credit = sqlcgen.LedgerEntrySideCredit
)

// customer opens a customer account funded with amount.
func (f *fixture) customer(t *testing.T, amount int64) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	cust := uuid.New()
	id, err := f.st.OpenAccount(ctx, payments, store.OpenAccountParams{
		ID: uuid.New(), Code: "cust:" + cust.String() + ":AED",
		Type: sqlcgen.LedgerAccountTypeLiability, AccountClass: sqlcgen.LedgerAccountClassCustomer,
		Currency: "AED", CustomerID: pgtype.UUID{Bytes: cust, Valid: true},
		ProductCode: pgtype.Text{String: "current", Valid: true}, BalanceLimit: sqlcgen.LedgerBalanceLimitDebitsWithinCredits,
	})
	if err != nil {
		t.Fatal(err)
	}
	if amount == 0 {
		return id
	}
	if _, err := f.st.Post(ctx, payments, store.PostParams{
		Txn:  newTxn(sqlcgen.LedgerTxnKindPosted, "payment_in"),
		Legs: []store.Leg{leg(f.settle, debit, amount), leg(id, credit, amount)},
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// hold places a payment_out hold with a fee to the hot income account.
func (f *fixture) hold(t *testing.T, acct uuid.UUID, expires time.Time) uuid.UUID {
	t.Helper()
	tx := newTxn(sqlcgen.LedgerTxnKindPending, "payment_out")
	tx.ExpiresAt = pgtype.Timestamptz{Time: expires, Valid: true}
	if _, err := f.st.Post(context.Background(), payments, store.PostParams{Txn: tx, Legs: []store.Leg{
		leg(acct, debit, 110), leg(f.settle, credit, 100), leg(f.income, credit, 10),
	}}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	return tx.ID
}

// transfer moves 100 from a to b with a fee of 1 to the hot income account.
func (f *fixture) transfer(ctx context.Context, a, b uuid.UUID) (uuid.UUID, error) {
	tx := newTxn(sqlcgen.LedgerTxnKindPosted, "transfer")
	_, err := f.st.Post(ctx, payments, store.PostParams{Txn: tx, Legs: []store.Leg{
		leg(a, debit, 101), leg(b, credit, 100), leg(f.income, credit, 1),
	}})
	return tx.ID, err
}

func (f *fixture) count(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.Owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (f *fixture) openExpiredHolds(t *testing.T) int64 {
	return f.count(t, `SELECT count(*) FROM ledger.transactions t WHERE t.kind = 'pending'
		AND t.expires_at <= now() AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)`)
}

func runner(t *testing.T, pool *pgxpool.Pool, o Options, jobs ...Job) *Runner {
	t.Helper()
	r, err := NewRunner(pool, o, jobs...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// secondApp opens another pool as the same app login: a second process.
func (f *fixture) secondApp(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.NewWithConfig(context.Background(), f.db.App.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// verifyLedger runs ledger.verify_ledger() and fails on any problem.
// ledgertest has no auditor login, so it runs as the owner, which may
// execute every ledger function.
func (f *fixture) verifyLedger(t *testing.T) {
	t.Helper()
	rows, err := f.db.Owner.Query(context.Background(), `SELECT problem || ': ' || subject FROM ledger.verify_ledger()`)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("verify_ledger() found %d problems: %s", len(problems), strings.Join(problems, "; "))
	}
}

// waitBlocked waits until some backend waits on a lock (pg_locks is
// readable by every role, unlike other sessions' wait events).
func (f *fixture) waitBlocked(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.count(t, `SELECT count(*) FROM pg_locks WHERE NOT granted`) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker never blocked on the lock")
}

func TestHoldExpiry(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)

	t.Run("expired holds are voided once, live ones kept", func(t *testing.T) {
		a := f.customer(t, 10_000)
		var expired []uuid.UUID
		for i := 0; i < 5; i++ {
			expired = append(expired, f.hold(t, a, past))
		}
		live := f.hold(t, a, time.Now().Add(time.Hour))
		j := ExpireHolds{Batch: 2}
		r := runner(t, f.db.App, Options{}, j)
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if err := r.RunOnce(ctx, j); err != nil { // nothing left: a no-op
			t.Fatal(err)
		}
		if got := r.Metrics().Get("hold-expiry", "holds_expired"); got != 5 {
			t.Fatalf("holds_expired = %d, want 5 (batch 2 loops while full)", got)
		}
		for _, h := range expired {
			hd, err := f.st.GetHold(ctx, payments, h)
			if err != nil || !hd.ResolutionID.Valid {
				t.Fatalf("hold %s not resolved: %v", h, err)
			}
		}
		if f.count(t, `SELECT count(*) FROM ledger.transactions WHERE pending_id = $1`, live) != 0 {
			t.Fatal("live hold was voided")
		}
		if n := f.count(t, `SELECT count(*) FROM ledger.transactions WHERE kind = 'void_pending'
			AND initiated_service = 'ledger' AND initiated_actor = 'system:hold-expiry'`); n != 5 {
			t.Fatalf("voids by system:hold-expiry = %d", n)
		}
		f.drainDeltas(t)
		f.verifyLedger(t)
	})

	t.Run("two runners in parallel expire each hold exactly once", func(t *testing.T) {
		const holds = 300
		var accts []uuid.UUID
		for i := 0; i < 10; i++ {
			accts = append(accts, f.customer(t, 1_000_000))
		}
		for i := 0; i < holds; i++ {
			f.hold(t, accts[i%len(accts)], past)
		}
		j := ExpireHolds{Batch: 7, Every: 5 * time.Millisecond}
		m := NewMetrics()
		r1 := runner(t, f.db.App, Options{Metrics: m}, j)
		r2 := runner(t, f.secondApp(t), Options{Metrics: m}, j)
		rctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, r := range []*Runner{r1, r2} {
			wg.Add(1)
			go func() { defer wg.Done(); _ = r.Run(rctx) }()
		}
		deadline := time.Now().Add(30 * time.Second)
		for f.openExpiredHolds(t) > 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		wg.Wait()
		if n := f.openExpiredHolds(t); n != 0 {
			t.Fatalf("%d expired holds left", n)
		}
		if got := m.Get("hold-expiry", "holds_expired"); got != holds {
			t.Fatalf("holds_expired across both runners = %d, want %d", got, holds)
		}
		if n := f.count(t, `SELECT count(*) - count(DISTINCT pending_id) FROM ledger.transactions WHERE pending_id IS NOT NULL`); n != 0 {
			t.Fatalf("%d holds resolved twice", n)
		}
		f.drainDeltas(t)
		f.verifyLedger(t)
	})

	t.Run("runner stopped mid-batch loses nothing, the rerun finishes", func(t *testing.T) {
		a := f.customer(t, 10_000)
		for i := 0; i < 3; i++ {
			f.hold(t, a, past)
		}
		// The owner locks the account, so expire_holds blocks inside its
		// transaction; then the runner is stopped with no grace.
		lockTx, err := f.db.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE`, a); err != nil {
			t.Fatal(err)
		}
		j := ExpireHolds{}
		r := runner(t, f.db.App, Options{}, j)
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- r.RunOnce(rctx, j) }()
		f.waitBlocked(t)
		cancel()
		if err := <-done; err == nil {
			t.Fatal("cancelled run reported success")
		}
		_ = lockTx.Rollback(ctx)
		if n := f.openExpiredHolds(t); n != 3 {
			t.Fatalf("after the abandoned run %d holds are open, want 3 (all rolled back)", n)
		}
		f.verifyLedger(t)
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if n := f.openExpiredHolds(t); n != 0 {
			t.Fatalf("%d holds left after rerun", n)
		}
		f.drainDeltas(t)
		f.verifyLedger(t)
	})

	t.Run("a stop within grace lets the in-flight call commit", func(t *testing.T) {
		a := f.customer(t, 10_000)
		f.hold(t, a, past)
		lockTx, err := f.db.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE`, a); err != nil {
			t.Fatal(err)
		}
		j := ExpireHolds{}
		r := runner(t, f.db.App, Options{Grace: 10 * time.Second}, j)
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- r.RunOnce(rctx, j) }()
		f.waitBlocked(t)
		cancel()
		time.Sleep(50 * time.Millisecond)
		_ = lockTx.Rollback(ctx)
		if err := <-done; err != nil {
			t.Fatalf("in-flight call within grace failed: %v", err)
		}
		if n := f.openExpiredHolds(t); n != 0 {
			t.Fatalf("%d holds left", n)
		}
	})
}

// drainDeltas applies every queued hot-account delta.
func (f *fixture) drainDeltas(t *testing.T) {
	t.Helper()
	j := ApplyBalanceDeltas{}
	// The worker's try-lock is transaction-scoped. A run that was just
	// abandoned may still hold it while its backend shuts down; then RunOnce
	// correctly applies nothing. Retry, as the next tick would in production.
	deadline := time.Now().Add(10 * time.Second)
	var n int64
	for {
		if err := runner(t, f.db.App, Options{}, j).RunOnce(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		if n = f.count(t, `SELECT count(*) FROM ledger.balance_deltas`); n == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n != 0 {
		t.Fatalf("%d deltas still queued", n)
	}
}

func TestBalanceDeltas(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.customer(t, 1_000_000)
	b := f.customer(t, 0)
	stored := func() int64 {
		return f.count(t, `SELECT credits_posted FROM ledger.accounts WHERE id = $1`, f.income)
	}

	t.Run("deltas applied, queue depth reported, balances match entries", func(t *testing.T) {
		for i := 0; i < 25; i++ {
			if _, err := f.transfer(ctx, a, b); err != nil {
				t.Fatal(err)
			}
		}
		if stored() != 0 {
			t.Fatal("hot account counter moved before the worker ran")
		}
		j := ApplyBalanceDeltas{Batch: 10}
		r := runner(t, f.db.App, Options{}, j)
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if got := stored(); got != 25 {
			t.Fatalf("stored income = %d, want 25", got)
		}
		if d := r.Metrics().Get("balance-deltas", "queue_depth"); d != 0 {
			t.Fatalf("queue_depth = %d", d)
		}
		f.verifyLedger(t)
		// Depth is reported when work is waiting and the lock is elsewhere.
		if _, err := f.transfer(ctx, a, b); err != nil {
			t.Fatal(err)
		}
		lockTx, err := f.db.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT pg_advisory_xact_lock(7243003)`); err != nil {
			t.Fatal(err)
		}
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		_ = lockTx.Rollback(ctx)
		if d := r.Metrics().Get("balance-deltas", "queue_depth"); d != 1 {
			t.Fatalf("queue_depth while another worker holds the lock = %d, want 1", d)
		}
		f.drainDeltas(t)
	})

	t.Run("two runners alongside postings: every delta applied once", func(t *testing.T) {
		before := stored()
		j := ApplyBalanceDeltas{Every: 2 * time.Millisecond, Batch: 5}
		rctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, p := range []*pgxpool.Pool{f.db.App, f.secondApp(t)} {
			r := runner(t, p, Options{}, j)
			wg.Add(1)
			go func() { defer wg.Done(); _ = r.Run(rctx) }()
		}
		var posted atomic.Int64
		var pw sync.WaitGroup
		for g := 0; g < 4; g++ {
			pw.Add(1)
			go func() {
				defer pw.Done()
				for i := 0; i < 40; i++ {
					if _, err := f.transfer(ctx, a, b); err != nil {
						t.Error(err)
						return
					}
					posted.Add(1)
				}
			}()
		}
		pw.Wait()
		cancel()
		wg.Wait()
		f.drainDeltas(t)
		if got := stored() - before; got != posted.Load() {
			t.Fatalf("income grew by %d, want %d", got, posted.Load())
		}
		f.verifyLedger(t)
	})

	t.Run("runner stopped mid-batch loses nothing", func(t *testing.T) {
		before := stored()
		for i := 0; i < 5; i++ {
			if _, err := f.transfer(ctx, a, b); err != nil {
				t.Fatal(err)
			}
		}
		// Block the UPDATE of the hot account after the DELETE has run.
		lockTx, err := f.db.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lockTx.Exec(ctx, `SELECT 1 FROM ledger.accounts WHERE id = $1 FOR UPDATE`, f.income); err != nil {
			t.Fatal(err)
		}
		j := ApplyBalanceDeltas{}
		r := runner(t, f.db.App, Options{}, j)
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan error)
		go func() { done <- r.RunOnce(rctx, j) }()
		f.waitBlocked(t)
		cancel()
		if err := <-done; err == nil {
			t.Fatal("cancelled run reported success")
		}
		_ = lockTx.Rollback(ctx)
		if n := f.count(t, `SELECT count(*) FROM ledger.balance_deltas`); n != 5 {
			t.Fatalf("%d deltas queued after the abandoned run, want 5", n)
		}
		f.verifyLedger(t) // reads stay exact with deltas queued
		f.drainDeltas(t)
		if got := stored() - before; got != 5 {
			t.Fatalf("income grew by %d, want 5", got)
		}
		f.verifyLedger(t)
	})
}

func (f *fixture) openDay(t *testing.T) time.Time {
	t.Helper()
	d, err := readOpenDay(context.Background(), f.db.App)
	if err != nil {
		t.Fatal(err)
	}
	return d.date
}

type countingSealer struct{ calls atomic.Int64 }

func (c *countingSealer) SignPending(context.Context, *pgxpool.Pool) (int, error) {
	c.calls.Add(1)
	return 1, nil
}

func TestDayClose(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	loc, err := Dubai()
	if err != nil {
		t.Fatal(err)
	}
	cut, err := ParseCutoff("18:00", loc)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("cut-off: not due before, closed once after, even by two processes", func(t *testing.T) {
		d := f.openDay(t)
		var clock atomic.Pointer[time.Time]
		set := func(tm time.Time) { clock.Store(&tm) }
		now := func() time.Time { return *clock.Load() }
		set(cut.At(d).Add(-time.Second))

		sealer := &countingSealer{}
		j1, _ := NewCloseBusinessDay(cut, time.Hour, sealer)
		j1.Now = now
		j2, _ := NewCloseBusinessDay(cut, time.Hour, nil)
		j2.Now = now
		m := NewMetrics()
		r1 := runner(t, f.db.App, Options{Metrics: m}, j1)
		r2 := runner(t, f.secondApp(t), Options{Metrics: m}, j2)

		if err := r1.RunOnce(ctx, j1); err != nil {
			t.Fatal(err)
		}
		if !sameDate(f.openDay(t), d) {
			t.Fatal("closed before the cut-off")
		}
		set(cut.At(d))
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			for _, rj := range []struct {
				r *Runner
				j Job
			}{{r1, j1}, {r2, j2}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := rj.r.RunOnce(ctx, rj.j); err != nil {
						t.Error(err)
					}
				}()
			}
		}
		wg.Wait()
		if got := f.openDay(t); !sameDate(got, d.AddDate(0, 0, 1)) {
			t.Fatalf("open day %s, want %s: closed more than once", got.Format(time.DateOnly), d.AddDate(0, 0, 1).Format(time.DateOnly))
		}
		if got := m.Get("day-close", "days_closed"); got != 1 {
			t.Fatalf("days_closed = %d, want 1", got)
		}
		if sealer.calls.Load() == 0 {
			t.Fatal("sealer not called after the close")
		}
		if n := f.count(t, `SELECT count(*) FROM ledger.audit_log WHERE action = 'business_day.closed' AND actor = 'system:day-close'`); n != 1 {
			t.Fatalf("close audit rows by system:day-close = %d", n)
		}
		f.verifyLedger(t)

		// Down for three cut-offs: one tick catches up, day by day.
		set(cut.At(d.AddDate(0, 0, 3)).Add(time.Minute))
		if err := r1.RunOnce(ctx, j1); err != nil {
			t.Fatal(err)
		}
		if got := f.openDay(t); !sameDate(got, d.AddDate(0, 0, 4)) {
			t.Fatalf("after catch-up open day %s, want %s", got.Format(time.DateOnly), d.AddDate(0, 0, 4).Format(time.DateOnly))
		}
		if got := m.Get("day-close", "open_business_date"); got != dateNumber(d.AddDate(0, 0, 4)) {
			t.Fatalf("open_business_date = %d", got)
		}
		f.verifyLedger(t)
	})

	t.Run("manual trigger closes exactly one day", func(t *testing.T) {
		d := f.openDay(t)
		j, _ := NewCloseBusinessDay(Manual{}, time.Hour, nil)
		r := runner(t, f.db.App, Options{}, j)
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if !sameDate(f.openDay(t), d) {
			t.Fatal("manual schedule closed by itself")
		}
		j.Trigger()
		j.Trigger()
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if err := r.RunOnce(ctx, j); err != nil {
			t.Fatal(err)
		}
		if got := f.openDay(t); !sameDate(got, d.AddDate(0, 0, 1)) {
			t.Fatalf("open day %s after one trigger", got.Format(time.DateOnly))
		}
	})

	t.Run("closes while postings are in flight: each lands in exactly one day", func(t *testing.T) {
		a := f.customer(t, 100_000_000)
		b := f.customer(t, 0)
		startDays := f.count(t, `SELECT count(*) FROM ledger.business_days WHERE status = 'closed'`)

		rctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, p := range []*pgxpool.Pool{f.db.App, f.secondApp(t)} {
			j, _ := NewCloseBusinessDay(Every(80*time.Millisecond), 10*time.Millisecond, nil)
			r := runner(t, p, Options{}, j, ApplyBalanceDeltas{Every: 5 * time.Millisecond}, ExpireHolds{Every: 5 * time.Millisecond})
			wg.Add(1)
			go func() { defer wg.Done(); _ = r.Run(rctx) }()
		}
		var mu sync.Mutex
		var ids []uuid.UUID
		var pw sync.WaitGroup
		stopAt := time.Now().Add(2 * time.Second)
		for g := 0; g < 6; g++ {
			pw.Add(1)
			go func() {
				defer pw.Done()
				for time.Now().Before(stopAt) {
					id, err := f.transfer(ctx, a, b)
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					ids = append(ids, id)
					mu.Unlock()
				}
			}()
		}
		pw.Wait()
		cancel()
		wg.Wait()

		closed := f.count(t, `SELECT count(*) FROM ledger.business_days WHERE status = 'closed'`) - startDays
		if closed < 5 {
			t.Fatalf("only %d days closed during the run", closed)
		}
		// Every acknowledged posting exists once, dated a real business day.
		var dated int64
		if err := f.db.Owner.QueryRow(ctx, `SELECT count(*) FROM ledger.transactions t
			JOIN ledger.business_days d ON d.business_date = t.effective_date WHERE t.id = ANY($1)`, ids).Scan(&dated); err != nil {
			t.Fatal(err)
		}
		if dated != int64(len(ids)) {
			t.Fatalf("%d of %d postings found with a business day", dated, len(ids))
		}
		// Seals count what each closed day holds; the rest is in the open day.
		if n := f.count(t, `SELECT (SELECT count(*) FROM ledger.transactions)
			- (SELECT coalesce(sum(transactions), 0) FROM ledger.day_seals)
			- (SELECT count(*) FROM ledger.transactions t JOIN ledger.business_days d
			   ON d.business_date = t.effective_date AND d.status = 'open')`); n != 0 {
			t.Fatalf("%d transactions are in no day or in two", n)
		}
		f.drainDeltas(t)
		f.verifyLedger(t) // includes every seal's digest: nothing landed in a closed day
	})

	t.Run("negative control: a job without identity fails loudly", func(t *testing.T) {
		d := f.openDay(t)
		j, _ := NewCloseBusinessDay(Manual{}, time.Hour, nil)
		r := runner(t, f.db.App, Options{}, j)
		r.identity = func(string) db.Identity { return db.Identity{} }
		j.Trigger()
		if err := r.RunOnce(ctx, j); err == nil || !strings.Contains(err.Error(), "identity") {
			t.Fatalf("err = %v, want an identity error", err)
		}
		// Bypassing WithIdentity altogether: the schema refuses (ML017).
		err := pgx.BeginFunc(ctx, f.db.App, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT ledger.close_business_day()`)
			return err
		})
		if pe, ok := db.AsPgError(err); !ok || pe.Code != "ML017" {
			t.Fatalf("close without identity: %v, want ML017", err)
		}
		if r.Metrics().Get("day-close", "errors") != 1 || r.Metrics().Get("day-close", "last_success_unix") != 0 {
			t.Fatalf("failure not in metrics: %v", r.Metrics().Snapshot())
		}
		if !sameDate(f.openDay(t), d) {
			t.Fatal("a day closed without identity")
		}
	})
}
