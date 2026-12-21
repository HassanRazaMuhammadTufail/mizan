// Package ledgerclient is the cards service's client of the ledger's gRPC
// API. It speaks as service "cards" (the certificate's name under mutual
// TLS; the x-mizan-service header only has to agree with it) and actor
// "system:card-network": every card movement is started by the network, not
// by a person.
//
// Errors are the ledger's gRPC statuses, unchanged: the caller branches on
// their ledger.mizan reason (ledgererr.Reason).
package ledgerclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

// ServiceName is the caller identity sent with every call.
const ServiceName = "cards"

// Actor is the actor of every call.
const Actor = "system:card-network"

// Transaction codes (ledger.txn_codes). card_capture is proposed by P7.4;
// see docs/design/card-processing.md.
const (
	CodeAuth       = "card_auth"    // hold, settle, void
	CodeRefund     = "card_refund"  // posted: settlement to customer
	CodeChargeback = "chargeback"   // posted: suspense to customer (provisional credit)
	CodeCapture    = "card_capture" // posted: a capture without an open hold
)

// ErrBadResponse means the ledger answered with something that is not what
// was asked for. Retrying cannot fix it.
var ErrBadResponse = errors.New("ledgerclient: unexpected ledger response")

// Client calls the ledger.
type Client struct {
	ledger  ledgerv1.LedgerServiceClient
	service string
}

// New wraps a ledger client. service is the name sent in x-mizan-service;
// empty means ServiceName.
func New(c ledgerv1.LedgerServiceClient, service string) *Client {
	if service == "" {
		service = ServiceName
	}
	return &Client{ledger: c, service: service}
}

// Dial connects to the ledger at addr. opts (tracing: otel Provider.DialOptions) are
// added after the transport credentials. A nil creds is plaintext, for tests
// only. The connection is lazy.
func Dial(addr string, creds credentials.TransportCredentials, service string, opts ...grpc.DialOption) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("ledgerclient: dial: %w", err)
	}
	return New(ledgerv1.NewLedgerServiceClient(conn), service), conn, nil
}

func (c *Client) as(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-service", c.service, "x-mizan-actor", Actor)
}

// Account is what card processing needs to know about a ledger account.
type Account struct {
	ID         uuid.UUID
	Class      ledgerv1.AccountClass
	Currency   string
	CustomerID string
	Status     ledgerv1.AccountStatus
}

// GetAccount returns an account's class, currency, owner and status.
func (c *Client) GetAccount(ctx context.Context, id uuid.UUID) (Account, error) {
	a, err := c.ledger.GetAccount(c.as(ctx), &ledgerv1.GetAccountRequest{AccountId: id.String()})
	if err != nil {
		return Account{}, err
	}
	got, perr := uuid.Parse(a.GetId())
	if perr != nil || got != id {
		return Account{}, ErrBadResponse
	}
	return Account{ID: got, Class: a.GetAccountClass(), Currency: a.GetCurrency(), CustomerID: a.GetCustomerId(),
		Status: a.GetStatus()}, nil
}

// Movement is one ledger request. Which fields matter depends on the call.
type Movement struct {
	Key         string
	Code        string
	Debit       uuid.UUID
	Credit      uuid.UUID
	AmountMinor int64
	Currency    string
	ExpiresAt   time.Time
	Target      uuid.UUID // the hold to settle or void, or the transaction to reverse
	Description string
	Ref         string // external_ref: the authorisation or dispute id
}

func (m Movement) entries() []*ledgerv1.Entry {
	return []*ledgerv1.Entry{
		{AccountId: m.Debit.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: m.AmountMinor, Currency: m.Currency},
		{AccountId: m.Credit.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: m.AmountMinor, Currency: m.Currency},
	}
}

func txnID(t *ledgerv1.Transaction, err error) (uuid.UUID, error) {
	if err != nil {
		return uuid.Nil, err
	}
	id, perr := uuid.Parse(t.GetId())
	if perr != nil {
		return uuid.Nil, ErrBadResponse
	}
	return id, nil
}

// CreateHold places a hold: debit and credit pending, until ExpiresAt.
func (c *Client) CreateHold(ctx context.Context, m Movement) (uuid.UUID, error) {
	return txnID(c.ledger.CreateHold(c.as(ctx), &ledgerv1.CreateHoldRequest{
		IdempotencyKey: m.Key, Code: m.Code, Entries: m.entries(), Description: m.Description,
		ExternalRef: m.Ref, ExpiresAt: timestamppb.New(m.ExpiresAt),
	}))
}

// SettleHold settles AmountMinor of hold Target (all of it when zero); the
// rest of the hold is released.
func (c *Client) SettleHold(ctx context.Context, m Movement) (uuid.UUID, error) {
	return txnID(c.ledger.SettleHold(c.as(ctx), &ledgerv1.SettleHoldRequest{
		IdempotencyKey: m.Key, Code: m.Code, Description: m.Description, ExternalRef: m.Ref,
		PendingId: m.Target.String(), AmountMinor: m.AmountMinor,
	}))
}

// VoidHold releases hold Target.
func (c *Client) VoidHold(ctx context.Context, m Movement) (uuid.UUID, error) {
	return txnID(c.ledger.VoidHold(c.as(ctx), &ledgerv1.VoidHoldRequest{
		IdempotencyKey: m.Key, Code: m.Code, Description: m.Description, ExternalRef: m.Ref,
		PendingId: m.Target.String(),
	}))
}

// Post posts a two-leg movement.
func (c *Client) Post(ctx context.Context, m Movement) (uuid.UUID, error) {
	return txnID(c.ledger.Post(c.as(ctx), &ledgerv1.PostRequest{
		IdempotencyKey: m.Key, Code: m.Code, Entries: m.entries(), Description: m.Description, ExternalRef: m.Ref,
	}))
}

// Reverse mirrors posted transaction Target.
func (c *Client) Reverse(ctx context.Context, m Movement) (uuid.UUID, error) {
	return txnID(c.ledger.Reverse(c.as(ctx), &ledgerv1.ReverseRequest{
		IdempotencyKey: m.Key, Code: m.Code, Description: m.Description, ExternalRef: m.Ref,
		ReversesId: m.Target.String(),
	}))
}
