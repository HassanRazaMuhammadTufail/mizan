package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestIdentityValidate(t *testing.T) {
	tests := []struct {
		id Identity
		ok bool
	}{
		{Identity{"payments", "customer:1"}, true},
		{Identity{"", "customer:1"}, false},
		{Identity{"payments", ""}, false},
		{Identity{"  ", "x"}, false},
	}
	for _, tc := range tests {
		if got := tc.id.Validate() == nil; got != tc.ok {
			t.Errorf("%+v: valid=%v, want %v", tc.id, got, tc.ok)
		}
	}
}

func TestWithIdentityRejectsEmptyIdentityBeforeTouchingPool(t *testing.T) {
	// A nil pool would panic if Begin were reached.
	err := WithIdentity(context.Background(), nil, Identity{}, func(pgx.Tx) error { return nil })
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestOpenRefusesNonVerifyFullSSL(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:pw@localhost/db",
		"postgres://u:pw@localhost/db?sslmode=disable",
		"postgres://u:pw@localhost/db?sslmode=require",
		"postgres://u:pw@localhost/db?sslmode=verify-ca",
		"postgres://u:pw@localhost/db?sslmode=prefer",
		"host=localhost user=u password=pw dbname=db sslmode=disable",
	} {
		_, err := Open(context.Background(), Config{DSN: dsn})
		if err == nil || !strings.Contains(err.Error(), "verify-full") {
			t.Errorf("%q: got %v, want verify-full refusal", dsn, err)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Errorf("error leaks the password: %v", err)
		}
	}
}

func TestVerifiesServerAcceptsVerifyFull(t *testing.T) {
	pc, err := pgx.ParseConfig("postgres://u:pw@localhost/db?sslmode=verify-full")
	if err != nil {
		t.Skipf("cannot build verify-full config here: %v", err)
	}
	if !verifiesServer(pc) {
		t.Fatal("verify-full should be accepted")
	}
}

func TestOpenInvalidDSNDoesNotLeak(t *testing.T) {
	_, err := Open(context.Background(), Config{DSN: "postgres://u:topsecret@[bad/db"})
	if err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("got %v", err)
	}
}

func TestAsPgError(t *testing.T) {
	src := &pgconn.PgError{Code: "23505", ConstraintName: "uq_idem", Message: "duplicate"}
	got, ok := AsPgError(fmt.Errorf("insert: %w", src))
	if !ok || got.Code != "23505" || got.Constraint != "uq_idem" {
		t.Fatalf("got %+v ok=%v", got, ok)
	}
	if _, ok := AsPgError(errors.New("plain")); ok {
		t.Fatal("plain error is not a PgError")
	}
	if _, ok := AsPgError(nil); ok {
		t.Fatal("nil is not a PgError")
	}
}
