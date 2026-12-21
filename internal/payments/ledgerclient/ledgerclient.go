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
const ServiceName = "payments"

// TransferCode is the ledger transaction code of an internal transfer
// (ledger.txn_codes: payments only, posted only, customer and income
// accounts).
const TransferCode = "transfer"

// PaymentOutCode is the ledger transaction code of an outbound payment
// (ledger.txn_codes: payments only; hold, settle and void; customer and
// settlement accounts).
const PaymentOutCode = "payment_out"

// Statement lines. They are fixed: the payer's reference is
// attacker-controlled free text and stays in payments.
const (
	transferDescription = "Internal transfer"
	outboundDescription = "Payment to another bank"
)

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
	// AvailableMinor is what can be spent now (posted less holds, plus any
	// overdraft allowance), and CreatedAt when the account was opened: the
	// fraud rules read them for the debtor.
	AvailableMinor int64
	CreatedAt      time.Time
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
		Status: a.GetStatus(), AvailableMinor: a.GetAvailableBalanceMinor(), CreatedAt: timeOf(a.GetCreatedAt())}, nil
}

// HoldKey is the ledger idempotency key of an outbound payment's hold,
// derived from the payment id like PostKey, so every attempt (client retry,
// recovery) asks for the same hold.
func HoldKey(paymentID uuid.UUID) string { return "pay:" + paymentID.String() + ":hold" }

// SettleKey is the ledger idempotency key of settling that hold.
func SettleKey(paymentID uuid.UUID) string { return "pay:" + paymentID.String() + ":settle" }

// VoidKey is the ledger idempotency key of releasing that hold.
func VoidKey(paymentID uuid.UUID) string { return "pay:" + paymentID.String() + ":void" }

// Hold is the money an outbound payment reserves: the customer's account
// is debited and the bank's settlement account at the rail credited once
// the rail settles.
type Hold struct {
	PaymentID           uuid.UUID
	DebtorAccountID     uuid.UUID
	SettlementAccountID uuid.UUID
	AmountMinor         int64
	Currency            string
	// CounterpartyRef is the payee's masked IBAN ("AE07****3456"), never
	// the full IBAN or a name.
	CounterpartyRef string
}

// HoldRequest is the ledger request for h. It has no expires_at: an
// outbound hold must never be released by the ledger's hold-expiry worker,
// because the rail may have settled the payment (docs/design/payments.md,
// decision 4). Only the saga settles (ACSC) or voids (RJCT) it.
func HoldRequest(h Hold) *ledgerv1.CreateHoldRequest {
	return &ledgerv1.CreateHoldRequest{
		IdempotencyKey: HoldKey(h.PaymentID),
		Code:           PaymentOutCode,
		Entries: []*ledgerv1.Entry{
			{AccountId: h.DebtorAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: h.AmountMinor, Currency: h.Currency},
			{AccountId: h.SettlementAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: h.AmountMinor, Currency: h.Currency},
		},
		Description:     outboundDescription,
		ExternalRef:     h.PaymentID.String(),
		CounterpartyRef: h.CounterpartyRef,
	}
}

// CreateHold places h and returns the hold's transaction id. A replay of an
// earlier attempt returns the same id.
func (c *Client) CreateHold(ctx context.Context, actor string, h Hold) (uuid.UUID, error) {
	txn, err := c.ledger.CreateHold(as(ctx, actor), HoldRequest(h))
	if err != nil {
		return uuid.Nil, err
	}
	return checkTxn(txn, ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING, h.PaymentID, uuid.Nil)
}

// Resolve names the hold a settle or void resolves.
type Resolve struct {
	PaymentID       uuid.UUID
	HoldID          uuid.UUID
	CounterpartyRef string
}

// SettleHold posts the whole hold, after the rail's ACSC, and returns the
// settlement's transaction id. A replay returns the same id.
func (c *Client) SettleHold(ctx context.Context, actor string, r Resolve) (uuid.UUID, error) {
	txn, err := c.ledger.SettleHold(as(ctx, actor), &ledgerv1.SettleHoldRequest{
		IdempotencyKey: SettleKey(r.PaymentID), Code: PaymentOutCode, Description: outboundDescription,
		ExternalRef: r.PaymentID.String(), CounterpartyRef: r.CounterpartyRef, PendingId: r.HoldID.String(),
	})
	if err != nil {
		return uuid.Nil, err
	}
	return checkTxn(txn, ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING, r.PaymentID, r.HoldID)
}

// VoidHold releases the hold, after the rail's RJCT or its outright refusal
// of the message, and returns the void's transaction id. A replay returns
// the same id.
func (c *Client) VoidHold(ctx context.Context, actor string, r Resolve) (uuid.UUID, error) {
	txn, err := c.ledger.VoidHold(as(ctx, actor), &ledgerv1.VoidHoldRequest{
		IdempotencyKey: VoidKey(r.PaymentID), Code: PaymentOutCode, Description: outboundDescription,
		ExternalRef: r.PaymentID.String(), CounterpartyRef: r.CounterpartyRef, PendingId: r.HoldID.String(),
	})
	if err != nil {
		return uuid.Nil, err
	}
	return checkTxn(txn, ledgerv1.TransactionKind_TRANSACTION_KIND_VOID_PENDING, r.PaymentID, r.HoldID)
}

// checkTxn accepts only the transaction the request asked for: its kind,
// code, payment and, for a settle or void, its hold.
func checkTxn(txn *ledgerv1.Transaction, kind ledgerv1.TransactionKind, paymentID, holdID uuid.UUID) (uuid.UUID, error) {
	id, err := uuid.Parse(txn.GetId())
	if err != nil || txn.GetKind() != kind || txn.GetCode() != PaymentOutCode || txn.GetExternalRef() != paymentID.String() {
		return uuid.Nil, ErrBadResponse
	}
	if holdID != uuid.Nil && txn.GetPendingId() != holdID.String() {
		return uuid.Nil, ErrBadResponse
	}
	if kind == ledgerv1.TransactionKind_TRANSACTION_KIND_PENDING && txn.GetExpiresAt() != nil {
		// Decision 4: an outbound hold that can expire is a bug.
		return uuid.Nil, ErrBadResponse
	}
	return id, nil
}

// Codes of the postings inbound payments and returns make.
const (
	// PaymentInCode credits an inbound payment from the settlement account
	// to the customer's account (ledger.txn_codes: payments, posted,
	// customer and settlement accounts).
	PaymentInCode = "payment_in"
	// PaymentReturnCode reverses a settled outbound payment the other bank
	// returned (pacs.004): settlement account to the customer's account.
	PaymentReturnCode = "payment_return"
	// PaymentSuspenseCode moves an inbound payment from the settlement
	// account into the suspense account while compliance reviews a potential
	// sanctions match. It needs ledger migration 00004 (not in this
	// repository yet; docs/design/payments.md, "Needed from the ledger").
	PaymentSuspenseCode = "payment_suspense"
)

// Statement lines of those postings. Fixed, as above.
const (
	inboundDescription  = "Payment from another bank"
	returnDescription   = "Payment returned by the other bank"
	suspenseDescription = "Incoming payment under review"
)

// SuspenseKey is the ledger idempotency key of an inbound payment's
// posting into suspense.
func SuspenseKey(paymentID uuid.UUID) string { return "pay:" + paymentID.String() + ":suspense" }

// Posting is one two-entry posting a payment makes: debit one account,
// credit another, under a key derived from the payment.
type Posting struct {
	PaymentID       uuid.UUID
	Code            string // PaymentInCode, PaymentReturnCode or PaymentSuspenseCode
	DebitAccountID  uuid.UUID
	CreditAccountID uuid.UUID
	AmountMinor     int64
	Currency        string
	// CounterpartyRef is the other bank's customer's masked IBAN, never a
	// name.
	CounterpartyRef string
}

func (p Posting) key() string {
	if p.Code == PaymentSuspenseCode {
		return SuspenseKey(p.PaymentID)
	}
	return PostKey(p.PaymentID)
}

func (p Posting) description() string {
	switch p.Code {
	case PaymentReturnCode:
		return returnDescription
	case PaymentSuspenseCode:
		return suspenseDescription
	}
	return inboundDescription
}

// PostingRequest is the ledger request for p; it depends on p alone.
func PostingRequest(p Posting) *ledgerv1.PostRequest {
	return &ledgerv1.PostRequest{
		IdempotencyKey: p.key(),
		Code:           p.Code,
		Entries: []*ledgerv1.Entry{
			{AccountId: p.DebitAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_DEBIT, AmountMinor: p.AmountMinor, Currency: p.Currency},
			{AccountId: p.CreditAccountID.String(), Side: ledgerv1.EntrySide_ENTRY_SIDE_CREDIT, AmountMinor: p.AmountMinor, Currency: p.Currency},
		},
		Description:     p.description(),
		ExternalRef:     p.PaymentID.String(),
		CounterpartyRef: p.CounterpartyRef,
	}
}

// PostPayment posts p and returns the transaction id. A replay of an
// earlier attempt returns the same id.
func (c *Client) PostPayment(ctx context.Context, actor string, p Posting) (uuid.UUID, error) {
	txn, err := c.ledger.Post(as(ctx, actor), PostingRequest(p))
	if err != nil {
		return uuid.Nil, err
	}
	id, perr := uuid.Parse(txn.GetId())
	if perr != nil || txn.GetCode() != p.Code || txn.GetExternalRef() != p.PaymentID.String() ||
		txn.GetKind() != ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED {
		return uuid.Nil, ErrBadResponse
	}
	return id, nil
}

// timeOf is a timestamp's time, zero if it is unset.
func timeOf(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}
