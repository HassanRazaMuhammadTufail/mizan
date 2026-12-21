// Package customersclient is the payments service's client of the
// customers service's gRPC API: KYC state, customer status, accounts and
// limits. It never asks for personal data (ADR-007). It speaks as service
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
func Dial(addr string, creds credentials.TransportCredentials) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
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
