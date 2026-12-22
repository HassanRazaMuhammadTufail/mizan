package service

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// fakePii answers PaymentOriginator with a fixed outcome or error.
type fakePii struct {
	PiiStore
	outcome string
	err     error
	audited []string // AuditOriginatorRefusal outcomes
}

func (f *fakePii) PaymentOriginator(context.Context, db.Identity, store.OriginatorRead) (store.Originator, error) {
	if f.err != nil {
		return store.Originator{}, f.err
	}
	o := store.Originator{Outcome: f.outcome}
	if f.outcome == store.OriginatorDisclosed {
		o.FullName, o.IBAN = testName, "AE070331234567890123456"
	}
	return o, nil
}

func (f *fakePii) ResolveAccount(context.Context, db.Identity, string) (store.ResolvedAccount, error) {
	if f.err != nil {
		return store.ResolvedAccount{}, f.err
	}
	return store.ResolvedAccount{Found: f.outcome == AccountResolved, CustomerID: uuid.New(), CustomerStatus: "active",
		Account: store.Account{LedgerAccountID: uuid.New(), IBAN: "AE070331234567890123456", Currency: "AED", ProductCode: "current"}}, nil
}

func (f *fakePii) AuditOriginatorRefusal(_ context.Context, _ db.Identity, _ store.OriginatorRead, outcome string) error {
	f.audited = append(f.audited, outcome)
	return nil
}

// TestOriginatorReadMetrics: every GetPaymentOriginator answer counts once,
// as disclosed or refused (issue #169, residual risk); a store failure is
// neither.
func TestOriginatorReadMetrics(t *testing.T) {
	u := newUnit(t)
	pii := &fakePii{}
	m := NewOriginatorMetrics()
	svc, err := New(Deps{Store: u.store, Kyc: (*store.Store)(nil), Screening: fakeScreen{}, Changes: (*store.Store)(nil), Pii: pii,
		Lists: testLists(t), Ledger: nopLedger{}, Verifier: MockIDVerifier{}, Sealer: u.ciph, Hasher: u.keys, Identity: MetadataIdentity{},
		OriginatorMetrics: m, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	req := &customersv1.GetPaymentOriginatorRequest{CustomerId: uuid.NewString(), LedgerAccountId: uuid.NewString(), PaymentId: uuid.NewString()}
	call := func(actor string) error {
		_, err := svc.GetPaymentOriginator(ctxAs(Payments, actor), req)
		return err
	}
	want := func(disclosed, refused int64) {
		t.Helper()
		if got := m.Get(OriginatorReadDisclosed); got != disclosed {
			t.Errorf("disclosed = %d, want %d", got, disclosed)
		}
		if got := m.Get(OriginatorReadRefused); got != refused {
			t.Errorf("refused = %d, want %d", got, refused)
		}
	}
	want(0, 0)

	pii.outcome = store.OriginatorDisclosed
	if err := call("system:payments-recovery"); err != nil {
		t.Fatal(err)
	}
	want(1, 0)
	if err := call("system:payments-recovery"); err != nil {
		t.Fatal(err)
	}
	want(2, 0)

	pii.outcome = store.OriginatorCustomerFrozen
	if err := call("system:payments-recovery"); err == nil {
		t.Fatal("frozen customer disclosed")
	}
	want(2, 1)

	// A customer actor naming someone else's customer: refused before the read.
	if err := call("customer:not-bound"); err == nil {
		t.Fatal("actor mismatch disclosed")
	}
	if len(pii.audited) != 1 || pii.audited[0] != store.OriginatorActorMismatch {
		t.Fatalf("audited refusals %v", pii.audited)
	}
	want(2, 2)

	// A store failure answers nothing: neither outcome.
	pii.err = errors.New("db down")
	if err := call("system:payments-recovery"); err == nil {
		t.Fatal("store failure answered")
	}
	want(2, 2)
}

// The metrics need not be given: New makes an unpublished set.
func TestOriginatorMetricsDefault(t *testing.T) {
	u := newUnit(t)
	if u.svc.OriginatorMetrics() == nil {
		t.Fatal("no default originator metrics")
	}
}

// TestAccountResolutionMetrics: every ResolveAccount answer counts once, as
// resolved or not_found; a refused or failed call answers nothing.
func TestAccountResolutionMetrics(t *testing.T) {
	u := newUnit(t)
	pii := &fakePii{outcome: AccountResolved}
	m := NewAccountResolutionMetrics()
	svc, err := New(Deps{Store: u.store, Kyc: (*store.Store)(nil), Screening: fakeScreen{}, Changes: (*store.Store)(nil), Pii: pii,
		Lists: testLists(t), Ledger: nopLedger{}, Verifier: MockIDVerifier{}, Sealer: u.ciph, Hasher: u.keys, Identity: MetadataIdentity{},
		AccountResolutionMetrics: m, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	call := func(actor, ib string) error {
		_, err := svc.ResolveAccount(ctxAs(Payments, actor), &customersv1.ResolveAccountRequest{Iban: ib})
		return err
	}
	want := func(resolved, notFound int64) {
		t.Helper()
		if r, n := m.Get(AccountResolved), m.Get(AccountNotFound); r != resolved || n != notFound {
			t.Errorf("resolved %d not_found %d, want %d %d", r, n, resolved, notFound)
		}
	}
	want(0, 0)
	const valid = "AE070331234567890123456"
	if err := call("system:rail", valid); err != nil {
		t.Fatal(err)
	}
	want(1, 0)
	pii.outcome = AccountNotFound
	if err := call("system:rail", valid); err == nil {
		t.Fatal("an unknown IBAN resolved")
	}
	want(1, 1)
	if call("system:rail", "AE00") == nil || call("customer:sub-1", valid) == nil {
		t.Fatal("an invalid IBAN or a customer actor was answered")
	}
	pii.err = errors.New("db down")
	if err := call("system:rail", valid); err == nil {
		t.Fatal("store failure answered")
	}
	want(1, 1)
	if u.svc.AccountResolutionMetrics() == nil {
		t.Fatal("no default account resolution metrics")
	}
}
