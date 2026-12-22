// Package service is the payments service's gRPC API
// (proto/mizan/payments/v1, docs/design/payments.md). This version moves
// money between Mizan customers (CreateInternalTransfer), pays saved payees
// at other banks over the instant rail (CreateOutboundPayment, the saga in
// outbound.go, with the rail's pacs.002 callbacks in railcallback.go) and
// reads payments (GetPayment, ListPayments), credits or returns inbound
// payments and applies returns of outbound ones (inbound.go), and keeps
// customers' saved payees (payees.go).
//
// Every transfer follows ADR-002: the idempotency key and the payment are
// committed before anything leaves the service; the decision (KYC, customer
// status, accounts, the fraud rules (fraud.go), limits) is recorded as an
// approval before the ledger is called; the ledger posting uses a key
// derived from the payment id; and the key is completed or failed in the
// same transaction as the payment's final state. A crash anywhere is
// finished by a retry with the same key or by RecoverStale, with exactly
// one ledger posting.
//
// Logs, errors and ledger requests carry ids and reason codes only: never
// the payer's reference text, an IBAN or a name.
package service

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/sanctions"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Store is the part of *store.Store the service uses.
type Store interface {
	Begin(ctx context.Context, id db.Identity, c store.Claim, p *store.NewPayment) (store.Begun, error)
	Reclaim(ctx context.Context, id db.Identity, ref store.KeyRef, staleBefore time.Time) (store.IdempotencyKey, error)
	KeyForPayment(ctx context.Context, id db.Identity, paymentID uuid.UUID) (store.IdempotencyKey, error)
	GetPayment(ctx context.Context, id db.Identity, paymentID uuid.UUID) (store.Payment, error)
	Approve(ctx context.Context, id db.Identity, paymentID uuid.UUID, l store.Limits) (store.Approval, error)
	GetApproval(ctx context.Context, id db.Identity, paymentID uuid.UUID) (store.Approval, error)
	TransitionPayment(ctx context.Context, id db.Identity, t store.Transition, f *store.Finish) (store.Payment, error)
	ListOpenPayments(ctx context.Context, id db.Identity, before time.Time, limit int32) ([]store.Payment, error)
	ListStaleKeys(ctx context.Context, id db.Identity, staleBefore time.Time, limit int32) ([]store.IdempotencyKey, error)
	Complete(ctx context.Context, id db.Identity, ref store.KeyRef, r store.Response) (store.IdempotencyKey, error)
	GetPaymentByUETR(ctx context.Context, id db.Identity, uetr string) (store.Payment, error)
	SetRailStatus(ctx context.Context, id db.Identity, u store.RailStatusUpdate) (store.Payment, error)
	RecordRefusal(ctx context.Context, id db.Identity, paymentID uuid.UUID, reason string) (store.Payment, error)
	RecordHoldRefusal(ctx context.Context, id db.Identity, paymentID, holdID uuid.UUID, reason string) (store.Payment, error)
	GetPayee(ctx context.Context, id db.Identity, payeeID uuid.UUID) (store.Payee, error)
	ListCustomerPayments(ctx context.Context, id db.Identity, customerID uuid.UUID, accountIDs []uuid.UUID,
		after store.PageCursor, limit int32) ([]store.Payment, error)
	ListPaymentsForReconciliation(ctx context.Context, id db.Identity, uetrs []string, ids []uuid.UUID,
		afterID uuid.UUID, limit int32) ([]store.ReconPayment, error)

	// Inbound payments and returns (P3.6).
	CreatePayment(ctx context.Context, id db.Identity, p store.NewPayment) (store.Payment, error)
	RecordInboundDecision(ctx context.Context, id db.Identity, paymentID uuid.UUID, d store.InboundDecision) (store.Payment, error)
	RejectInbound(ctx context.Context, id db.Identity, paymentID uuid.UUID, reason, returnCode string, sc *store.Screening) (store.Payment, store.InboundReturn, error)
	GetInboundReturn(ctx context.Context, id db.Identity, paymentID uuid.UUID) (store.InboundReturn, error)
	ListDueInboundReturns(ctx context.Context, id db.Identity, before time.Time, limit int32) ([]store.InboundReturn, error)
	MarkInboundReturn(ctx context.Context, id db.Identity, paymentID uuid.UUID, refusedStatus int32) (store.InboundReturn, error)
	GetLiveReturn(ctx context.Context, id db.Identity, originalID uuid.UUID) (store.Payment, error)
	SettleReturn(ctx context.Context, id db.Identity, ret store.Payment, ledgerTxnID uuid.UUID) (store.Payment, error)

	// Payees (P3.7).
	AddPayeeOnce(ctx context.Context, id db.Identity, c store.Claim, p store.NewPayee, sc store.Screening, answer store.PayeeAnswer) (store.Begun, store.Payee, error)
	GetLivePayeeByIBAN(ctx context.Context, id db.Identity, customerID uuid.UUID, iban string) (store.Payee, error)
	ListPayees(ctx context.Context, id db.Identity, customerID uuid.UUID) ([]store.Payee, error)
	DeletePayee(ctx context.Context, id db.Identity, customerID, payeeID uuid.UUID) (store.Payee, error)

	// Fraud rules (P3.8).
	RecordFraudDecision(ctx context.Context, id db.Identity, d store.NewFraudDecision) (store.FraudDecision, error)
	GetFraudDecision(ctx context.Context, id db.Identity, paymentID uuid.UUID) (store.FraudDecision, error)
	ListFraudActivity(ctx context.Context, id db.Identity, customerID uuid.UUID, since, before time.Time, maxRows int32) ([]store.FraudActivity, error)
	LastFraudActivity(ctx context.Context, id db.Identity, customerID uuid.UUID, before time.Time) (time.Time, bool, error)
	PayeePaidBefore(ctx context.Context, id db.Identity, payeeID, paymentID uuid.UUID) (bool, error)
}

var _ Store = (*store.Store)(nil)

// Ledger is the part of the ledger payments uses; *ledgerclient.Client.
type Ledger interface {
	PostTransfer(ctx context.Context, actor string, t ledgerclient.Transfer) (uuid.UUID, error)
	GetAccount(ctx context.Context, actor string, accountID uuid.UUID) (ledgerclient.Account, error)
	CreateHold(ctx context.Context, actor string, h ledgerclient.Hold) (uuid.UUID, error)
	SettleHold(ctx context.Context, actor string, r ledgerclient.Resolve) (uuid.UUID, error)
	VoidHold(ctx context.Context, actor string, r ledgerclient.Resolve) (uuid.UUID, error)
	PostPayment(ctx context.Context, actor string, p ledgerclient.Posting) (uuid.UUID, error)
}

var _ Ledger = (*ledgerclient.Client)(nil)

// Customers is the part of the customers service payments uses;
// *customersclient.Client.
type Customers interface {
	KycStatus(ctx context.Context, actor string, customerID uuid.UUID) (*customersv1.GetKycStatusResponse, error)
	Limits(ctx context.Context, actor string, customerID uuid.UUID) (*customersv1.GetCustomerLimitsResponse, error)
	// ResolveActor is the customer bound to a customer actor's login
	// subject; the actor is never read as a customer id (issue #123).
	ResolveActor(ctx context.Context, actor string) (uuid.UUID, error)
	// PaymentOriginator is the customer's name, IBAN and reference for one
	// outbound payment's pacs.008 (issue #128). Used, never stored or
	// logged.
	PaymentOriginator(ctx context.Context, actor string, customerID, accountID, paymentID uuid.UUID) (customersclient.Originator, error)
}

var _ Customers = (*customersclient.Client)(nil)

// Rail submits pacs.008 and pacs.004 messages; *railclient.Client.
type Rail interface {
	Submit(ctx context.Context, pacs008 []byte) (railclient.Outcome, error)
	SubmitReturn(ctx context.Context, pacs004 []byte) (railclient.Outcome, int, error)
}

// ResolvedAccount is the Mizan account an IBAN belongs to.
type ResolvedAccount struct {
	CustomerID uuid.UUID
	AccountID  uuid.UUID // the ledger account
	Currency   string
	// CustomerClosed is true when the customer is no longer a customer.
	CustomerClosed bool
}

// ErrAccountNotFound is what an AccountResolver returns for an IBAN that is
// not a Mizan account.
var ErrAccountNotFound = errors.New("payments: no Mizan account has this IBAN")

// AccountResolver finds the Mizan account an IBAN names; NewAccountResolver
// asks the customers service. Errors other than ErrAccountNotFound are a
// lookup that did not work and is tried again.
type AccountResolver interface {
	ResolveAccount(ctx context.Context, actor, iban string) (ResolvedAccount, error)
}

// NameScreener screens a name against the sanctions list;
// *sanctions.List.
type NameScreener interface {
	ScreenName(name string) (sanctions.Result, error)
}

var _ NameScreener = (*sanctions.List)(nil)

var _ Rail = (*railclient.Client)(nil)

// RailConfig is how Mizan appears on the rail.
type RailConfig struct {
	// BIC is Mizan's BIC as a rail participant (the debtor agent).
	BIC string
	// SettlementAccountID is the ledger account of Mizan's position at the
	// rail (settlement:aani:AED): outbound holds are credited to it.
	SettlementAccountID uuid.UUID
	// SuspenseAccountID is the ledger's suspense account (suspense:AED):
	// inbound payments whose sender is a potential sanctions match wait
	// there for compliance. Needed to credit inbound payments.
	SuspenseAccountID uuid.UUID
}

// Defaults for Deps.
const (
	// DefaultLease is how long an attempt holds an idempotency key before a
	// retry or recovery may take it over.
	DefaultLease = 30 * time.Second
	// DefaultCallTimeout bounds the work after the claim. It is detached
	// from the client's context, so a client that hangs up does not leave
	// a payment half-way.
	DefaultCallTimeout = 15 * time.Second
)

// RecoveryActor is the actor recorded for steps recovery takes.
const RecoveryActor = "system:payments-recovery"

// Service implements paymentsv1.PaymentServiceServer.
type Service struct {
	paymentsv1.UnimplementedPaymentServiceServer

	store       Store
	ledger      Ledger
	customers   Customers
	identity    IdentityFromContext
	log         *slog.Logger
	lease       atomic.Int64 // time.Duration
	callTimeout time.Duration
	now         func() time.Time
	newID       func() (uuid.UUID, error)

	rail    Rail // nil: outbound payments are not configured
	railCfg RailConfig

	accounts  AccountResolver // nil: inbound payments are stored, not credited
	sanctions NameScreener    // nil: no payees can be added; inbound stored only
	coolOff   time.Duration

	fraud     fraud.Decider
	stepUp    fraud.StepUpVerifier // nil: no step-up can be passed
	stepUpTTL time.Duration
	// crash, in tests, stops a saga at a named point as if the process
	// died there: nothing after it runs. Nil in production.
	crash func(point string) bool
}

// Deps are what New needs.
type Deps struct {
	Store     Store     // *store.Store over a mizan_payments_app pool
	Ledger    Ledger    // posts transfers, reads accounts
	Customers Customers // KYC, status, accounts and limits
	Identity  IdentityFromContext
	Logger    *slog.Logger
	// Lease is DefaultLease if zero.
	Lease time.Duration
	// CallTimeout is DefaultCallTimeout if zero.
	CallTimeout time.Duration
	// Rail and RailConfig enable outbound payments; with no Rail,
	// CreateOutboundPayment answers RAIL_NOT_CONFIGURED.
	Rail       Rail
	RailConfig RailConfig
	// Accounts resolves the creditor IBAN of an inbound pacs.008. With
	// Sanctions, a Rail and RailConfig.SuspenseAccountID it enables
	// crediting inbound payments; without them they are stored and left
	// for recovery once configured.
	Accounts AccountResolver
	// Sanctions screens payee names and inbound debtors. Without it
	// AddPayee answers SCREENING_NOT_CONFIGURED.
	Sanctions NameScreener
	// PayeeCoolingOff is how long after it was added a payee can first be
	// paid. Zero is none.
	PayeeCoolingOff time.Duration
	// Fraud decides every internal transfer and outbound payment before its
	// approval (P3.8). Nil is fraud.DefaultConfig() over payments' own
	// history (NewFraudHistory); there is no way to run without the rules.
	Fraud fraud.Decider
	// StepUp verifies the extra authentication a step-up decision asks for.
	// Nil: step-up refusals carry no challenge and cannot be passed.
	// fraud.MockStepUp is for local runs and tests only.
	StepUp fraud.StepUpVerifier
	// StepUpTTL is how long after a step-up refusal its confirmation is
	// accepted; DefaultStepUpTTL if zero.
	StepUpTTL time.Duration
}

// New returns the payments service.
func New(d Deps) (*Service, error) {
	if d.Store == nil || d.Ledger == nil || d.Customers == nil || d.Identity == nil {
		return nil, errors.New("payments service: store, ledger, customers and identity are required")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Lease == 0 {
		d.Lease = DefaultLease
	}
	if d.CallTimeout == 0 {
		d.CallTimeout = DefaultCallTimeout
	}
	if d.Rail != nil {
		if err := d.RailConfig.validate(); err != nil {
			return nil, err
		}
	}
	s := &Service{store: d.Store, ledger: d.Ledger, customers: d.Customers, identity: d.Identity,
		log: d.Logger, callTimeout: d.CallTimeout, now: time.Now, newID: uuid.NewV7,
		rail: d.Rail, railCfg: d.RailConfig, accounts: d.Accounts, sanctions: d.Sanctions, coolOff: d.PayeeCoolingOff}
	if d.StepUpTTL == 0 {
		d.StepUpTTL = DefaultStepUpTTL
	}
	if d.StepUpTTL < 0 {
		return nil, errors.New("payments service: the step-up TTL cannot be negative")
	}
	if d.Fraud == nil {
		cfg := fraud.DefaultConfig()
		eng, err := fraud.New(cfg, NewFraudHistory(d.Store, cfg.MaxHistory))
		if err != nil {
			return nil, err
		}
		d.Fraud = eng
	}
	s.fraud, s.stepUp, s.stepUpTTL = d.Fraud, d.StepUp, d.StepUpTTL
	if d.PayeeCoolingOff < 0 {
		return nil, errors.New("payments service: the payee cooling-off period cannot be negative")
	}
	s.lease.Store(int64(d.Lease))
	return s, nil
}

func (s *Service) staleBefore() time.Time {
	return s.now().Add(-time.Duration(s.lease.Load()))
}

// ---------------------------------------------------------------------------
// Errors. Logged with what failed and ids, never with request data.
// ---------------------------------------------------------------------------

func errInternal() error {
	return paymentserr.New(codes.Internal, paymentsv1.ErrorReason_ERROR_REASON_INTERNAL, "internal error")
}

func (s *Service) internal(ctx context.Context, what string, err error) error {
	s.log.ErrorContext(ctx, "internal error", "op", what, "error", safeError(err))
	return errInternal()
}

// safeError is what is logged of an error: the store's and clients'
// sentinel texts, or for a status, its code and reason, never its message
// (another service's message could quote a request).
func safeError(err error) string {
	if st, ok := status.FromError(err); ok && st.Code() != codes.OK {
		return st.Code().String()
	}
	if pe, ok := db.AsPgError(err); ok {
		return "sqlstate " + pe.Code + " " + pe.Constraint
	}
	return err.Error()
}

func errUnavailable(what string) error {
	return paymentserr.New(codes.Unavailable, paymentsv1.ErrorReason_ERROR_REASON_DEPENDENCY_UNAVAILABLE,
		what+" did not answer; retry the same request with the same idempotency key")
}

func invalid(field, msg string) error {
	return paymentserr.WithMetadata(codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_INVALID_REQUEST,
		field+": "+msg, map[string]string{"field": field})
}

func errPaymentNotFound() error {
	return paymentserr.New(codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYMENT_NOT_FOUND, "no such payment")
}

// transient reports whether a call to another service failed in a way a
// retry may cure: it did not answer, or answered "try again".
func transient(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Aborted, codes.ResourceExhausted, codes.Unknown:
		return true
	}
	return false
}
