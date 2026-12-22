package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
)

type fakeLookup struct {
	r     *customersv1.ResolveAccountResponse
	err   error
	actor string
	iban  string
}

func (f *fakeLookup) ResolveAccount(_ context.Context, actor, iban string) (*customersv1.ResolveAccountResponse, error) {
	f.actor, f.iban = actor, iban
	return f.r, f.err
}

// TestAccountResolver: only customers' own ACCOUNT_NOT_FOUND says "no such
// account" (and returns the money); every other failure, and an answer that
// does not make sense, is an error that recovery tries again.
func TestAccountResolver(t *testing.T) {
	const ib = "AE070331234567890123456"
	cid, acct := uuid.New(), uuid.New()
	answer := func(change func(*customersv1.ResolveAccountResponse)) *customersv1.ResolveAccountResponse {
		r := &customersv1.ResolveAccountResponse{CustomerId: cid.String(),
			CustomerStatus: customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE,
			Account:        &customersv1.CustomerAccount{LedgerAccountId: acct.String(), IbanMasked: "AE07****3456", Currency: "AED", ProductCode: "current"}}
		if change != nil {
			change(r)
		}
		return r
	}
	ctx := context.Background()

	for name, tc := range map[string]struct {
		status customersv1.CustomerStatus
		closed bool
	}{
		"active":    {customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE, false},
		"suspended": {customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED, false},
		"closed":    {customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED, true},
	} {
		f := &fakeLookup{r: answer(func(r *customersv1.ResolveAccountResponse) { r.CustomerStatus = tc.status })}
		got, err := NewAccountResolver(f).ResolveAccount(ctx, RailActor, ib)
		if err != nil || got != (ResolvedAccount{CustomerID: cid, AccountID: acct, Currency: "AED", CustomerClosed: tc.closed}) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
		if f.actor != RailActor || f.iban != ib {
			t.Errorf("%s: asked as %q", name, f.actor)
		}
	}

	_, err := NewAccountResolver(&fakeLookup{err: customerserr.New(codes.NotFound,
		customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND, "no customer account has this IBAN")}).ResolveAccount(ctx, RailActor, ib)
	if !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("not found: %v", err)
	}

	for name, e := range map[string]error{
		"unavailable":                status.Error(codes.Unavailable, "down"),
		"deadline":                   status.Error(codes.DeadlineExceeded, "slow"),
		"an older customers":         status.Error(codes.Unimplemented, "unknown method"),
		"a bare NOT_FOUND":           status.Error(codes.NotFound, "from a proxy"),
		"NOT_FOUND, another reason":  customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND, "x"),
		"the reason, another code":   customerserr.New(codes.Internal, customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND, "x"),
		"refused by customers":       customerserr.New(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED, "x"),
		"customers rejects the IBAN": customerserr.New(codes.InvalidArgument, customersv1.ErrorReason_ERROR_REASON_INVALID_REQUEST, "x"),
	} {
		_, err := NewAccountResolver(&fakeLookup{err: e}).ResolveAccount(ctx, RailActor, ib)
		if err == nil || errors.Is(err, ErrAccountNotFound) || status.Code(err) != status.Code(e) {
			t.Errorf("%s: %v, want the same failure, retried", name, err)
		}
	}

	for name, change := range map[string]func(*customersv1.ResolveAccountResponse){
		"no customer":       func(r *customersv1.ResolveAccountResponse) { r.CustomerId = "" },
		"nil customer":      func(r *customersv1.ResolveAccountResponse) { r.CustomerId = uuid.Nil.String() },
		"no account":        func(r *customersv1.ResolveAccountResponse) { r.Account = nil },
		"bad account id":    func(r *customersv1.ResolveAccountResponse) { r.Account.LedgerAccountId = "x" },
		"no currency":       func(r *customersv1.ResolveAccountResponse) { r.Account.Currency = "" },
		"no status":         func(r *customersv1.ResolveAccountResponse) { r.CustomerStatus = 0 },
		"an unknown status": func(r *customersv1.ResolveAccountResponse) { r.CustomerStatus = 99 },
	} {
		_, err := NewAccountResolver(&fakeLookup{r: answer(change)}).ResolveAccount(ctx, RailActor, ib)
		if err == nil || errors.Is(err, ErrAccountNotFound) {
			t.Errorf("%s: %v, want an error that is retried", name, err)
		}
		if err != nil && strings.Contains(err.Error(), ib) {
			t.Errorf("%s: the error has the IBAN", name)
		}
	}
}
