// Package ledgerclient is the payments service's client of the ledger's
// gRPC API. It speaks as service "payments" (the certificate's name under
// mutual TLS; the x-mizan-service header only has to agree with it), with
// the actor of the payment's request, or a system actor for recovery.
//
// Errors are the ledger's gRPC statuses, unchanged: the caller branches on
// their ledger.mizan reason (ledgererr.Reason).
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

// ServiceName is the caller identity sent with every call.
const ServiceName = "payments"

// TransferCode is the ledger transaction code of an internal transfer
// (ledger.txn_codes: payments only, posted only, customer and income
// accounts).
const TransferCode = "transfer"

// transferDescription is the statement line. It is fixed: the payer's
// reference is attacker-controlled free text and stays in payments.
const transferDescription = "Internal transfer"

// ErrBadResponse means the ledger answered with something that is not the
// transaction or account asked for. Retrying cannot fix it.
var ErrBadResponse = errors.New("ledgerclient: unexpected ledger response")

// Client calls the ledger.
type Client struct {
	ledger ledgerv1.LedgerServiceClient
}

// New wraps a ledger client.
func New(c ledgerv1.LedgerServiceClient) *Client { return &Client{ledger: c} }

// Dial connects to the ledger at addr. A nil creds is plaintext, for tests
// only (cmd/payments refuses it unless GRPC_INSECURE_FOR_TESTS=true). The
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

func as(ctx context.Context, actor string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-service", ServiceName, "x-mizan-actor", actor)
}

// PostKey is the ledger idempotency key of a payment's posting. Derived
// from the payment id, so every retry of the payment, by the client or by
// recovery, is the same ledger request and posts at most once.
func PostKey(paymentID uuid.UUID) string { return "pay:" + paymentID.String() + ":post" }

// Transfer is an internal transfer to post.
type Transfer struct {
	PaymentID         uuid.UUID
	DebtorAccountID   uuid.UUID
	CreditorAccountID uuid.UUID
	AmountMinor       int64
	Currency          string
}

// PostRequest is the ledger request for t. It depends on t alone, so every
// attempt sends the same request under the same key.
func PostRequest(t Transfer) *ledgerv1.PostRequest {
	return &ledgerv1.PostRequest{
		IdempotencyKey: PostKey(t.PaymentID),
		Code:           TransferCode,
		Entries: []*ledgerv1.Entry{
			{AccountId: t.DebtorAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: t.AmountMinor, Currency: t.Currency},
			{AccountId: t.CreditorAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: t.AmountMinor, Currency: t.Currency},
		},
		Description: transferDescription,
		ExternalRef: t.PaymentID.String(),
	}
}

// PostTransfer posts t and returns the ledger transaction id. A replay of
// an earlier attempt returns the same id.
func (c *Client) PostTransfer(ctx context.Context, actor string, t Transfer) (uuid.UUID, error) {
	txn, err := c.ledger.Post(as(ctx, actor), PostRequest(t))
	if err != nil {
		return uuid.Nil, err
	}
	id, perr := uuid.Parse(txn.GetId())
	if perr != nil || txn.GetCode() != TransferCode || txn.GetExternalRef() != t.PaymentID.String() {
		return uuid.Nil, ErrBadResponse
	}
	return id, nil
}

// Account is what payments needs to know about a ledger account.
type Account struct {
	ID         uuid.UUID
	Class      ledgerv1.AccountClass
	Currency   string
	CustomerID string
	Status     ledgerv1.AccountStatus
}

// GetAccount returns an account's class, currency, owner and status.
func (c *Client) GetAccount(ctx context.Context, actor string, accountID uuid.UUID) (Account, error) {
	a, err := c.ledger.GetAccount(as(ctx, actor), &ledgerv1.GetAccountRequest{AccountId: accountID.String()})
	if err != nil {
		return Account{}, err
	}
	id, perr := uuid.Parse(a.GetId())
	if perr != nil || id != accountID {
		return Account{}, ErrBadResponse
	}
	return Account{ID: id, Class: a.GetAccountClass(), Currency: a.GetCurrency(), CustomerID: a.GetCustomerId(),
		Status: a.GetStatus()}, nil
}
