// Package customersclient is the payments service's client of the
// customers service's gRPC API: KYC state, customer status, accounts and
// limits, and, for one outbound payment at a time, the originator details
// its pacs.008 must carry (issue #128), which the caller uses and never
// stores or logs (ADR-007). It speaks as service
// "payments" (the certificate's name under mutual TLS) with the actor of
// the payment's request, or a system actor for recovery.
//
// Errors are the customers service's gRPC statuses, unchanged: the caller
// branches on their customers.mizan reason (customerserr.Reason).
package customersclient

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
)

// ServiceName is the caller identity sent with every call.
const ServiceName = "payments"

// Client calls the customers service.
type Client struct {
	customers customersv1.CustomerServiceClient
}

// New wraps a customers client.
func New(c customersv1.CustomerServiceClient) *Client { return &Client{customers: c} }

// Dial connects to the customers service at addr. A nil creds is plaintext,
// for tests only. The connection is lazy.
func Dial(addr string, creds credentials.TransportCredentials, opts ...grpc.DialOption) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("customersclient: dial: %w", err)
	}
	return New(customersv1.NewCustomerServiceClient(conn)), conn, nil
}

func as(ctx context.Context, actor string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-service", ServiceName, "x-mizan-actor", actor)
}

// KycStatus returns the customer's KYC state, status and accounts.
func (c *Client) KycStatus(ctx context.Context, actor string, customerID uuid.UUID) (*customersv1.GetKycStatusResponse, error) {
	return c.customers.GetKycStatus(as(ctx, actor), &customersv1.GetKycStatusRequest{CustomerId: customerID.String()})
}

// Limits returns the limits that apply to the customer now.
func (c *Client) Limits(ctx context.Context, actor string, customerID uuid.UUID) (*customersv1.GetCustomerLimitsResponse, error) {
	return c.customers.GetCustomerLimits(as(ctx, actor), &customersv1.GetCustomerLimitsRequest{CustomerId: customerID.String()})
}

// ResolveActor returns the customer bound to a customer actor
// ("customer:<subject>"). The subject is the login's, not a customer id:
// only the customers service knows which customer it belongs to (issue
// #123). An unbound subject is CUSTOMER_NOT_FOUND.
func (c *Client) ResolveActor(ctx context.Context, actor string) (uuid.UUID, error) {
	r, err := c.customers.ResolveCustomerActor(as(ctx, actor), &customersv1.ResolveCustomerActorRequest{})
	if err != nil {
		return uuid.Nil, err
	}
	id, err := uuid.Parse(r.GetCustomerId())
	if err != nil {
		return uuid.Nil, fmt.Errorf("customersclient: resolved customer id: %w", err)
	}
	return id, nil
}

// Originator is what a pacs.008 says about the customer who sends it
// (FATF Recommendation 16). Personal data: never logged, never stored.
type Originator struct {
	FullName string
	IBAN     string // electronic form
	// CustomerReference is the customer identification number (the
	// customer id without hyphens).
	CustomerReference string
}

// PaymentOriginator returns the originator of one outbound payment from
// the given debtor account. The customers service audits every call.
// ACCOUNT_NOT_FOUND if the account is not the customer's,
// ORIGINATOR_NOT_ALLOWED (with a cause) if the customer may not send now.
func (c *Client) PaymentOriginator(ctx context.Context, actor string, customerID, accountID, paymentID uuid.UUID) (Originator, error) {
	r, err := c.customers.GetPaymentOriginator(as(ctx, actor), &customersv1.GetPaymentOriginatorRequest{
		CustomerId: customerID.String(), LedgerAccountId: accountID.String(), PaymentId: paymentID.String()})
	if err != nil {
		return Originator{}, err
	}
	return Originator{FullName: r.GetFullName(), IBAN: r.GetIban(), CustomerReference: r.GetCustomerReference()}, nil
}
