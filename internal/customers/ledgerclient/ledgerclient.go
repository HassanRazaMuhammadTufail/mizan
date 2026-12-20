// Package ledgerclient is the customers service's client of the ledger's
// gRPC API: it opens a customer's account. It speaks as service "customers"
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

// Dial connects to the ledger at addr. A nil creds is plaintext, for tests
// only (cmd/customers refuses it unless GRPC_INSECURE_FOR_TESTS=true). The
// connection is lazy: nothing is sent until the first call.
func Dial(addr string, creds credentials.TransportCredentials) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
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
