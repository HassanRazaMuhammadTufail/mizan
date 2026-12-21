package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Same pinned image as compose and the schema tests.
const pgImage = "postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a"

const testPassword = "test-only-password"

var (
	payments = db.Identity{Service: "payments", Actor: "system:test"}
	teller   = db.Identity{Service: "customers", Actor: "user:alice"}
	officer  = db.Identity{Service: "customers", Actor: "user:bob"}
)

// newStore builds the ledger database the way every environment does: the
// bootstrap SQL as superuser, the goose migration as mizan_ledger_owner, then
// connects as a plain login that is only a member of mizan_ledger_app, so the
// grants are exercised for real.
func newStore(t *testing.T) *store.Store {
	t.Helper()
	return newStoreEnv(t).store
}

// storeEnv is a migrated ledger database: the store as the app login, and
// DSNs for the app login (ledger_svc), the publisher login (ledger_pub) and
// the superuser.
type storeEnv struct {
	store          *store.Store
	app, pub, root string
}

func newStoreEnv(t *testing.T) storeEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test needs Docker; skipped with -short")
	}
	ctx := context.Background()
	initDir := filepath.Join("..", "..", "..", "deploy", "postgres", "init")

	ctr, err := tcpostgres.Run(ctx, pgImage,
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		// WithWaitStrategy replaces BasicWaitStrategies, so wait for both: the
		// second "ready" line (the first comes from the temporary init server,
		// which would answer 57P03) and the port.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		).WithDeadline(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres (is Docker reachable?): %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	for _, f := range []string{"01-databases.sql", "02-ledger-roles.sql"} {
		if err := ctr.CopyFileToContainer(ctx, filepath.Join(initDir, f), "/tmp/"+f, 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, err := ctr.Exec(ctx, []string{"psql", "-U", "test", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + f})
		if err != nil || code != 0 {
			b, _ := readAll(out)
			t.Fatalf("bootstrap %s: code=%d err=%v out=%s", f, code, err, b)
		}
	}
	// Logins: the migration login and a service login in the app group.
	super, err := ctr.ConnectionString(ctx, "sslmode=disable", "dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sql.Open("pgx", super)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		fmt.Sprintf("ALTER ROLE mizan_ledger_migrate PASSWORD '%s'", testPassword),
		fmt.Sprintf("CREATE ROLE ledger_svc LOGIN PASSWORD '%s' IN ROLE mizan_ledger_app", testPassword),
		fmt.Sprintf("CREATE ROLE ledger_pub LOGIN PASSWORD '%s' IN ROLE mizan_ledger_publisher", testPassword),
		"GRANT CONNECT ON DATABASE ledger TO ledger_svc, ledger_pub",
	} {
		if _, err := sdb.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = sdb.Close()

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := func(user string) string {
		return fmt.Sprintf("postgres://%s:%s@%s:%s/ledger?sslmode=disable", user, testPassword, host, port.Port())
	}

	// Migrate as the owner (the login's sessions start as mizan_ledger_owner).
	mdb, err := sql.Open("pgx", dsn("mizan_ledger_migrate"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mdb.Close() }()
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join("..", "..", "..", "migrations", "ledger")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Up(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	pool, err := db.Open(ctx, db.Config{DSN: dsn("ledger_svc"), AllowInsecureForTests: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return storeEnv{store: store.New(pool), app: dsn("ledger_svc"), pub: dsn("ledger_pub"),
		root: fmt.Sprintf("postgres://test:test@%s:%s/ledger?sslmode=disable", host, port.Port())}
}

func readAll(r interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil //nolint:nilerr // EOF ends the output
		}
	}
}

func pgText(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func openCustomer(t *testing.T, s *store.Store, limit sqlcgen.LedgerBalanceLimit) uuid.UUID {
	t.Helper()
	cust := uuid.New()
	id := uuid.New()
	got, err := s.OpenAccount(context.Background(), payments, store.OpenAccountParams{
		ID: id, Code: "cust:" + cust.String() + ":AED",
		Type: sqlcgen.LedgerAccountTypeLiability, AccountClass: sqlcgen.LedgerAccountClassCustomer,
		Currency: "AED", CustomerID: pgtype.UUID{Bytes: cust, Valid: true},
		ProductCode: pgText("current"), BalanceLimit: limit,
	})
	if err != nil {
		t.Fatalf("open account: %v", err)
	}
	if got != id {
		t.Fatalf("id = %s, want %s", got, id)
	}
	return id
}

func settlement(t *testing.T, s *store.Store) uuid.UUID {
	t.Helper()
	id, err := s.GetAccountByCode(context.Background(), payments, "settlement:aani:AED")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func hash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func txn(kind sqlcgen.LedgerTxnKind, code, key string) sqlcgen.InsertTransactionParams {
	return sqlcgen.InsertTransactionParams{
		ID: uuid.New(), Kind: kind, Code: code, IdempotencyKey: key, RequestHash: hash(key),
	}
}

func leg(account uuid.UUID, side sqlcgen.LedgerEntrySide, amount int64) store.Leg {
	return store.Leg{AccountID: account, Currency: "AED", Side: side, Amount: amount}
}

// credit funds a customer account from the Aani settlement account.
func credit(t *testing.T, s *store.Store, cust, settle uuid.UUID, amount int64) {
	t.Helper()
	_, err := s.Post(context.Background(), payments, store.PostParams{
		Txn: txn(sqlcgen.LedgerTxnKindPosted, "payment_in", "fund-"+uuid.NewString()),
		Legs: []store.Leg{
			leg(settle, sqlcgen.LedgerEntrySideDebit, amount),
			leg(cust, sqlcgen.LedgerEntrySideCredit, amount),
		},
	})
	if err != nil {
		t.Fatalf("fund: %v", err)
	}
}

func balances(t *testing.T, s *store.Store, acct uuid.UUID) (posted, pending, available int64) {
	t.Helper()
	a, err := s.GetAccount(context.Background(), payments, acct)
	if err != nil {
		t.Fatal(err)
	}
	return a.PostedBalance, a.PendingBalance, a.AvailableBalance
}

func requireReason(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want reason %s, got nil error", want)
	}
	if got := ledgererr.Reason(err); got != want {
		t.Fatalf("reason = %q, want %q (err: %v)", got, want, err)
	}
}

func TestStore(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	settle := settlement(t, s)

	t.Run("open account and read it back", func(t *testing.T) {
		id := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		a, err := s.GetAccount(ctx, payments, id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Status != sqlcgen.LedgerAccountStatusActive || a.PostedBalance != 0 || a.AvailableBalance != 0 || a.Currency != "AED" {
			t.Fatalf("unexpected account: %+v", a)
		}
		if _, err := s.GetAccount(ctx, payments, uuid.New()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing account: %v", err)
		}
		rows, err := s.GetAccountsByIDs(ctx, payments, []uuid.UUID{id, uuid.New()})
		if err != nil || len(rows) != 1 {
			t.Fatalf("GetAccountsByIDs: %v %v", rows, err)
		}
	})

	t.Run("duplicate account code is ACCOUNT_EXISTS", func(t *testing.T) {
		_, err := s.OpenAccount(ctx, payments, store.OpenAccountParams{
			ID: uuid.New(), Code: "settlement:aani:AED",
			Type: sqlcgen.LedgerAccountTypeAsset, AccountClass: sqlcgen.LedgerAccountClassSettlement, Currency: "AED",
			BalanceLimit: sqlcgen.LedgerBalanceLimitNone,
		})
		requireReason(t, err, "ACCOUNT_EXISTS")
	})

	t.Run("balanced transfer, replay lookup", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		b := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		credit(t, s, a, settle, 10_000)

		p := txn(sqlcgen.LedgerTxnKindPosted, "transfer", "transfer-1")
		p.Description = pgText("rent")
		posted, err := s.Post(ctx, payments, store.PostParams{
			Txn: p,
			Legs: []store.Leg{
				leg(a, sqlcgen.LedgerEntrySideDebit, 2_500),
				leg(b, sqlcgen.LedgerEntrySideCredit, 2_500),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if posted.EffectiveDate.IsZero() || !posted.PostedAt.Valid || posted.InitiatedService != "payments" || posted.InitiatedActor != "system:test" {
			t.Fatalf("database-set fields missing: %+v", posted)
		}
		if got, _, _ := balances(t, s, a); got != 7_500 {
			t.Errorf("a posted = %d, want 7500", got)
		}
		if got, _, _ := balances(t, s, b); got != 2_500 {
			t.Errorf("b posted = %d, want 2500", got)
		}

		// Replay lookup.
		got, err := s.GetTransactionByKey(ctx, payments, "payments", "transfer-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != p.ID || string(got.RequestHash) != string(hash("transfer-1")) || len(got.Entries) != 2 {
			t.Fatalf("replay lookup: %+v", got)
		}
		if _, err := s.GetTransactionByKey(ctx, payments, "payments", "nope"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing key: %v", err)
		}
		// Same key again: the store reports it for the service to compare hashes.
		dup := txn(sqlcgen.LedgerTxnKindPosted, "transfer", "transfer-1")
		_, err = s.Post(ctx, payments, store.PostParams{Txn: dup, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 1), leg(b, sqlcgen.LedgerEntrySideCredit, 1),
		}})
		if !errors.Is(err, store.ErrIdempotencyKeyExists) {
			t.Fatalf("duplicate key: %v", err)
		}
		byID, err := s.GetTransaction(ctx, payments, p.ID)
		if err != nil || byID.Description.String != "rent" {
			t.Fatalf("GetTransaction: %+v %v", byID, err)
		}
	})

	t.Run("unbalanced transaction is UNBALANCED", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		b := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		_, err := s.Post(ctx, payments, store.PostParams{
			Txn: txn(sqlcgen.LedgerTxnKindPosted, "transfer", "unbalanced-1"),
			Legs: []store.Leg{
				leg(a, sqlcgen.LedgerEntrySideDebit, 100),
				leg(b, sqlcgen.LedgerEntrySideCredit, 99),
			},
		})
		requireReason(t, err, "UNBALANCED")
	})

	t.Run("insufficient funds", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		b := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		credit(t, s, a, settle, 100)
		_, err := s.Post(ctx, payments, store.PostParams{
			Txn: txn(sqlcgen.LedgerTxnKindPosted, "transfer", "nsf-1"),
			Legs: []store.Leg{
				leg(a, sqlcgen.LedgerEntrySideDebit, 101),
				leg(b, sqlcgen.LedgerEntrySideCredit, 101),
			},
		})
		requireReason(t, err, "INSUFFICIENT_FUNDS")
		if got, _, _ := balances(t, s, a); got != 100 {
			t.Errorf("rolled back balance = %d, want 100", got)
		}
	})

	t.Run("frozen account", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		b := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		credit(t, s, a, settle, 1_000)

		reqID, err := s.RequestAccountChange(ctx, teller, store.ChangeParams{
			AccountID: a,
			Status:    sqlcgen.NullLedgerAccountStatus{LedgerAccountStatus: sqlcgen.LedgerAccountStatusFrozen, Valid: true},
			Reason:    sqlcgen.NullLedgerStatusReason{LedgerStatusReason: sqlcgen.LedgerStatusReasonSanctions, Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		ch, err := s.GetAccountChange(ctx, teller, reqID)
		if err != nil || !ch.AppliedAtRequest {
			t.Fatalf("restricting change should apply at once: %+v %v", ch, err)
		}
		_, err = s.Post(ctx, payments, store.PostParams{
			Txn: txn(sqlcgen.LedgerTxnKindPosted, "transfer", "frozen-1"),
			Legs: []store.Leg{
				leg(a, sqlcgen.LedgerEntrySideDebit, 10),
				leg(b, sqlcgen.LedgerEntrySideCredit, 10),
			},
		})
		requireReason(t, err, "ACCOUNT_NOT_ACTIVE")

		// Lifting needs a second person: same actor is refused, another approves.
		lift, err := s.RequestAccountChange(ctx, teller, store.ChangeParams{
			AccountID: a,
			Status:    sqlcgen.NullLedgerAccountStatus{LedgerAccountStatus: sqlcgen.LedgerAccountStatusActive, Valid: true},
			Reason:    sqlcgen.NullLedgerStatusReason{LedgerStatusReason: sqlcgen.LedgerStatusReasonNone, Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		requireReason(t, s.ApproveAccountChange(ctx, teller, lift), "SAME_MAKER_AND_CHECKER")
		if err := s.ApproveAccountChange(ctx, officer, lift); err != nil {
			t.Fatal(err)
		}
		ch, err = s.GetAccountChange(ctx, officer, lift)
		if err != nil || ch.ApprovedBy.String != "user:bob" {
			t.Fatalf("approval not recorded: %+v %v", ch, err)
		}
		requireReason(t, s.ApproveAccountChange(ctx, officer, uuid.New()), "CHANGE_NOT_FOUND")
		if _, err := s.Post(ctx, payments, store.PostParams{
			Txn: txn(sqlcgen.LedgerTxnKindPosted, "transfer", "frozen-2"),
			Legs: []store.Leg{
				leg(a, sqlcgen.LedgerEntrySideDebit, 10),
				leg(b, sqlcgen.LedgerEntrySideCredit, 10),
			},
		}); err != nil {
			t.Fatalf("post after lift: %v", err)
		}
	})

	t.Run("hold then partial settle", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		credit(t, s, a, settle, 5_000)

		hold := txn(sqlcgen.LedgerTxnKindPending, "payment_out", "hold-1")
		hold.ExpiresAt = pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: hold, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 3_000),
			leg(settle, sqlcgen.LedgerEntrySideCredit, 3_000),
		}}); err != nil {
			t.Fatal(err)
		}
		posted, pending, avail := balances(t, s, a)
		if posted != 5_000 || pending != 3_000 || avail != 2_000 {
			t.Fatalf("after hold: posted=%d pending=%d available=%d", posted, pending, avail)
		}

		h, err := s.GetHold(ctx, payments, hold.ID)
		if err != nil {
			t.Fatal(err)
		}
		if h.Kind != sqlcgen.LedgerTxnKindPending || h.ResolutionID.Valid || len(h.Entries) != 2 {
			t.Fatalf("hold: %+v", h)
		}

		settleTxn := txn(sqlcgen.LedgerTxnKindPostPending, "payment_out", "settle-1")
		settleTxn.PendingID = pgtype.UUID{Bytes: hold.ID, Valid: true}
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: settleTxn, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 1_200),
			leg(settle, sqlcgen.LedgerEntrySideCredit, 1_200),
		}}); err != nil {
			t.Fatal(err)
		}
		posted, pending, avail = balances(t, s, a)
		if posted != 3_800 || pending != 0 || avail != 3_800 {
			t.Fatalf("after settle: posted=%d pending=%d available=%d", posted, pending, avail)
		}
		h, err = s.GetHold(ctx, payments, hold.ID)
		if err != nil || !h.ResolutionID.Valid || h.ResolutionKind.LedgerTxnKind != sqlcgen.LedgerTxnKindPostPending {
			t.Fatalf("resolved hold: %+v %v", h, err)
		}

		// A second resolution is refused.
		void := txn(sqlcgen.LedgerTxnKindVoidPending, "payment_out", "void-late")
		void.PendingID = pgtype.UUID{Bytes: hold.ID, Valid: true}
		_, err = s.Post(ctx, payments, store.PostParams{Txn: void})
		requireReason(t, err, "HOLD_NOT_OPEN")
	})

	t.Run("settle above the hold", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		credit(t, s, a, settle, 5_000)
		hold := txn(sqlcgen.LedgerTxnKindPending, "payment_out", "hold-big")
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: hold, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 1_000), leg(settle, sqlcgen.LedgerEntrySideCredit, 1_000),
		}}); err != nil {
			t.Fatal(err)
		}
		over := txn(sqlcgen.LedgerTxnKindPostPending, "payment_out", "settle-big")
		over.PendingID = pgtype.UUID{Bytes: hold.ID, Valid: true}
		_, err := s.Post(ctx, payments, store.PostParams{Txn: over, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 1_001), leg(settle, sqlcgen.LedgerEntrySideCredit, 1_001),
		}})
		requireReason(t, err, "AMOUNT_EXCEEDS_HOLD")
	})

	t.Run("hold then void", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitDebitsWithinCredits)
		credit(t, s, a, settle, 2_000)
		hold := txn(sqlcgen.LedgerTxnKindPending, "card_auth", "hold-void")
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: hold, Legs: []store.Leg{
			leg(a, sqlcgen.LedgerEntrySideDebit, 800), leg(settle, sqlcgen.LedgerEntrySideCredit, 800),
		}}); err != nil {
			t.Fatal(err)
		}
		if _, pending, avail := balances(t, s, a); pending != 800 || avail != 1_200 {
			t.Fatalf("held: pending=%d available=%d", pending, avail)
		}
		void := txn(sqlcgen.LedgerTxnKindVoidPending, "card_auth", "void-1")
		void.PendingID = pgtype.UUID{Bytes: hold.ID, Valid: true}
		if _, err := s.Post(ctx, payments, store.PostParams{Txn: void}); err != nil {
			t.Fatal(err)
		}
		if posted, pending, avail := balances(t, s, a); posted != 2_000 || pending != 0 || avail != 2_000 {
			t.Fatalf("voided: posted=%d pending=%d available=%d", posted, pending, avail)
		}
	})

	t.Run("list entries pages newest first", func(t *testing.T) {
		a := openCustomer(t, s, sqlcgen.LedgerBalanceLimitNone)
		for i := 1; i <= 5; i++ {
			credit(t, s, a, settle, int64(i)*100)
		}
		var seen []int64
		var before int64
		pages := 0
		for {
			page, err := s.ListEntries(ctx, payments, a, before, 2)
			if err != nil {
				t.Fatal(err)
			}
			pages++
			for _, it := range page.Items {
				seen = append(seen, it.Amount)
				if it.Code != "payment_in" {
					t.Errorf("code = %q", it.Code)
				}
			}
			if page.NextBefore == 0 {
				break
			}
			before = page.NextBefore
		}
		want := []int64{500, 400, 300, 200, 100}
		if pages != 3 || fmt.Sprint(seen) != fmt.Sprint(want) {
			t.Fatalf("pages=%d seen=%v, want %v", pages, seen, want)
		}
	})

	t.Run("identity is required", func(t *testing.T) {
		_, err := s.GetAccount(ctx, db.Identity{}, uuid.New())
		if err == nil {
			t.Fatal("empty identity accepted")
		}
	})
}
