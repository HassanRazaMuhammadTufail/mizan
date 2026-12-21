// Package ledgerclient is the customers service's client of the ledger's
// gRPC API: it opens a customer's account and, for sanctions screening,
// blocks, freezes and (with a second person's approval) unblocks it. It speaks as service "customers"
// (the certificate's name under mutual TLS; the x-mizan-service header only
// has to agree with it) and as actor system:kyc-onboarding.
package ledgerclient

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

// Caller identity sent with every call.
const (
	ServiceName = "customers"
	Actor       = "system:kyc-onboarding"
)

// AccountStatus is a ledger account's status, as far as customers cares.
type AccountStatus int

// Statuses in increasing severity. Closed is above frozen: nothing to restrict.
const (
	StatusActive AccountStatus = iota
	StatusDebitBlocked
	StatusFrozen
	StatusClosed
)

func (s AccountStatus) String() string {
	switch s {
	case StatusDebitBlocked:
		return "debit_blocked"
	case StatusFrozen:
		return "frozen"
	case StatusClosed:
		return "closed"
	}
	return "active"
}

// ErrNotApplied means the ledger accepted a restriction but did not apply
// it at once, so it would wait for an approval nobody is going to give. It
// should not happen: restrictions short of closing apply immediately.
var ErrNotApplied = errors.New("ledgerclient: the ledger did not apply the restriction at once")

// ErrAccountMismatch means the ledger has an account with the code but with
// other attributes, or returned an account that is not the one asked for.
// Retrying cannot fix it.
var ErrAccountMismatch = errors.New("ledgerclient: ledger account does not match the request")

// Client opens customer accounts in the ledger.
type Client struct {
	ledger ledgerv1.LedgerServiceClient
}

// New wraps a ledger client.
func New(c ledgerv1.LedgerServiceClient) *Client { return &Client{ledger: c} }

// Dial connects to the ledger at addr. opts (tracing: otel Provider.DialOptions) are
// added after the transport credentials. A nil creds is plaintext, for tests
// only (cmd/customers refuses it unless GRPC_INSECURE_FOR_TESTS=true). The
// connection is lazy: nothing is sent until the first call.
func Dial(addr string, creds credentials.TransportCredentials, opts ...grpc.DialOption) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("ledgerclient: dial: %w", err)
	}
	return New(ledgerv1.NewLedgerServiceClient(conn)), conn, nil
}

// AccountCode is the ledger account code of a customer's account in a
// currency. It is also the idempotency key of opening it: the ledger returns
// the existing account when the code and attributes match, so deriving the
// code from the customer id means a retry never opens a second account.
func AccountCode(customerID uuid.UUID, currency string) string {
	return "cust:" + customerID.String() + ":" + currency
}

// OpenCustomerAccount opens (or finds) the customer's deposit account in
// currency and returns its ledger id. Safe to repeat and to run
// concurrently.
func (c *Client) OpenCustomerAccount(ctx context.Context, customerID uuid.UUID, currency, product string) (uuid.UUID, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "x-mizan-service", ServiceName, "x-mizan-actor", Actor)
	code := AccountCode(customerID, currency)
	acc, err := c.ledger.OpenAccount(ctx, &ledgerv1.OpenAccountRequest{
		Code:         code,
		Type:         ledgerv1.AccountType_ACCOUNT_TYPE_LIABILITY,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER,
		Currency:     currency,
		CustomerId:   customerID.String(),
		ProductCode:  product,
		// A deposit account may not go overdrawn.
		BalanceLimit: ledgerv1.BalanceLimit_BALANCE_LIMIT_DEBITS_WITHIN_CREDITS,
	})
	if err != nil {
		return uuid.Nil, err
	}
	id, perr := uuid.Parse(acc.GetId())
	if perr != nil || acc.GetCode() != code || acc.GetCustomerId() != customerID.String() ||
		acc.GetCurrency() != currency {
		return uuid.Nil, ErrAccountMismatch
	}
	return id, nil
}

func withActor(ctx context.Context, actor string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-service", ServiceName, "x-mizan-actor", actor)
}

// Status reads an account's status.
func (c *Client) Status(ctx context.Context, accountID uuid.UUID) (AccountStatus, error) {
	acc, err := c.ledger.GetAccount(withActor(ctx, Actor), &ledgerv1.GetAccountRequest{AccountId: accountID.String()})
	if err != nil {
		return StatusActive, err
	}
	switch acc.GetStatus() {
	case ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE:
		return StatusActive, nil
	case ledgerv1.AccountStatus_ACCOUNT_STATUS_DEBIT_BLOCKED:
		return StatusDebitBlocked, nil
	case ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN:
		return StatusFrozen, nil
	case ledgerv1.AccountStatus_ACCOUNT_STATUS_CLOSED:
		return StatusClosed, nil
	}
	return StatusActive, fmt.Errorf("ledgerclient: unknown account status %v", acc.GetStatus())
}

// Restrict makes an account more restrictive: debit_blocked or frozen, for
// reason sanctions. The ledger applies this at once, without a second
// person, so a sanctions match is stopped without delay. It does nothing if
// the account is already at least that restricted. actor is who is
// responsible: a person (user:<id>) or a job (system:<name>).
func (c *Client) Restrict(ctx context.Context, accountID uuid.UUID, to AccountStatus, actor string) error {
	var target ledgerv1.AccountStatus
	switch to {
	case StatusDebitBlocked:
		target = ledgerv1.AccountStatus_ACCOUNT_STATUS_DEBIT_BLOCKED
	case StatusFrozen:
		target = ledgerv1.AccountStatus_ACCOUNT_STATUS_FROZEN
	default:
		return fmt.Errorf("ledgerclient: cannot restrict to %s", to)
	}
	cur, err := c.Status(ctx, accountID)
	if err != nil {
		return err
	}
	if cur >= to {
		return nil
	}
	ch, err := c.ledger.RequestAccountChange(withActor(ctx, actor), &ledgerv1.RequestAccountChangeRequest{
		AccountId: accountID.String(), NewStatus: target, NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_SANCTIONS})
	if err != nil {
		return err
	}
	if !ch.GetApplied() {
		return ErrNotApplied
	}
	return nil
}

// RequestUnblock asks the ledger to make the account active again. The
// ledger holds the request until a different person approves it
// (ApproveChange); it returns the request's id. It returns uuid.Nil and no
// error if the account is already active, since there is nothing to approve.
func (c *Client) RequestUnblock(ctx context.Context, accountID uuid.UUID, actor string) (uuid.UUID, error) {
	cur, err := c.Status(ctx, accountID)
	if err != nil {
		return uuid.Nil, err
	}
	if cur == StatusActive {
		return uuid.Nil, nil
	}
	ch, err := c.ledger.RequestAccountChange(withActor(ctx, actor), &ledgerv1.RequestAccountChangeRequest{
		AccountId: accountID.String(), NewStatus: ledgerv1.AccountStatus_ACCOUNT_STATUS_ACTIVE,
		NewStatusReason: ledgerv1.StatusReason_STATUS_REASON_NONE})
	if err != nil {
		return uuid.Nil, err
	}
	id, perr := uuid.Parse(ch.GetId())
	if perr != nil {
		return uuid.Nil, ErrAccountMismatch
	}
	return id, nil
}

// ApproveChange approves a waiting change as actor. The ledger refuses the
// person who requested it and any system actor (PERMISSION_DENIED).
func (c *Client) ApproveChange(ctx context.Context, changeID uuid.UUID, actor string) error {
	_, err := c.ledger.ApproveAccountChange(withActor(ctx, actor), &ledgerv1.ApproveAccountChangeRequest{ChangeId: changeID.String()})
	return err
}
