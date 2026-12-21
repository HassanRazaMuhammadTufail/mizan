package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// OpCreateTransfer is the idempotency key operation of CreateInternalTransfer.
const OpCreateTransfer = "create_transfer"

const (
	maxKeyLen       = 128
	maxReferenceLen = 140
)

var keyChars = func() (ok [256]bool) {
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.:-" {
		ok[c] = true
	}
	return
}()

// transferIn is a validated CreateInternalTransferRequest.
type transferIn struct {
	customerID, debtor, creditor uuid.UUID
	amount                       int64
	currency, reference          string
	stepUp                       *stepUpIn
}

// bicPattern is a BIC8 or BIC11.
var bicPattern = regexp.MustCompile(`^[A-Z0-9]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$`)

func validKey(k string) error {
	if k == "" || len(k) > maxKeyLen || strings.IndexFunc(k, func(r rune) bool { return r > 255 || !keyChars[r] }) >= 0 {
		return invalid("idempotency_key", "must be 1 to 128 of A-Z a-z 0-9 _ . : -")
	}
	return nil
}

func validateTransfer(req *paymentsv1.CreateInternalTransferRequest) (transferIn, error) {
	var in transferIn
	if err := validKey(req.GetIdempotencyKey()); err != nil {
		return in, err
	}
	var err error
	if in.customerID, err = parseID("customer_id", req.GetCustomerId()); err != nil {
		return in, err
	}
	if in.debtor, err = parseID("debtor_account_id", req.GetDebtorAccountId()); err != nil {
		return in, err
	}
	switch c := req.GetCreditor().(type) {
	case *paymentsv1.CreateInternalTransferRequest_CreditorAccountId:
		if in.creditor, err = parseID("creditor_account_id", c.CreditorAccountId); err != nil {
			return in, err
		}
		if in.creditor == in.debtor {
			return in, invalid("creditor_account_id", "must not be the debtor account")
		}
	case *paymentsv1.CreateInternalTransferRequest_CreditorIban:
		i, err := iban.Parse(c.CreditorIban)
		if err != nil || i.Country() != "AE" {
			return in, invalid("creditor_iban", "must be a valid UAE IBAN")
		}
		if i.BankCode() != iban.MizanBankCode {
			return in, paymentserr.New(codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_NOT_A_MIZAN_IBAN,
				"the creditor IBAN is at another bank; send an outbound payment")
		}
		return in, paymentserr.New(codes.Unimplemented, paymentsv1.ErrorReason_ERROR_REASON_CREDITOR_IBAN_NOT_SUPPORTED,
			"naming the creditor by IBAN is not supported yet; name the creditor account")
	default:
		return in, invalid("creditor", "set creditor_account_id or creditor_iban")
	}
	if in.amount = req.GetAmountMinor(); in.amount <= 0 {
		return in, invalid("amount_minor", "must be greater than zero")
	}
	in.currency = req.GetCurrency()
	if len(in.currency) != 3 || strings.IndexFunc(in.currency, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
		return in, invalid("currency", "must be an ISO 4217 code")
	}
	in.reference = req.GetReference()
	if in.reference != "" && (!utf8.ValidString(in.reference) || utf8.RuneCountInString(in.reference) > maxReferenceLen ||
		strings.IndexFunc(in.reference, unicode.IsControl) >= 0) {
		return in, invalid("reference", "must be at most 140 characters with no control characters")
	}
	in.stepUp, err = validateStepUp(req.GetStepUp())
	return in, err
}

func parseID(field, s string) (uuid.UUID, error) {
	u, err := uuid.Parse(s)
	if err != nil || u == uuid.Nil || len(s) != 36 {
		return uuid.Nil, invalid(field, "must be a UUID")
	}
	return u, nil
}

// requestHash is the SHA-256 of the request's deterministic protobuf
// encoding with the idempotency key cleared. The caller's identity travels
// in metadata, and the key is scoped by it already.
func requestHash(req *paymentsv1.CreateInternalTransferRequest) ([]byte, error) {
	c := proto.Clone(req).(*paymentsv1.CreateInternalTransferRequest)
	c.IdempotencyKey = ""
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// CreateInternalTransfer implements paymentsv1.PaymentServiceServer.
func (s *Service) CreateInternalTransfer(ctx context.Context, req *paymentsv1.CreateInternalTransferRequest) (*paymentsv1.CreateInternalTransferResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	in, err := validateTransfer(req)
	if err != nil {
		return nil, err
	}
	if err := s.actFor(ctx, who, in.customerID); err != nil {
		return nil, err
	}
	hash, err := requestHash(req)
	if err != nil {
		return nil, s.internal(ctx, "request hash", err)
	}
	pid, err := s.newID()
	if err != nil {
		return nil, s.internal(ctx, "generate id", err)
	}
	ref := store.KeyRef{ClientID: who.ClientID, Key: req.GetIdempotencyKey()}
	np := store.NewPayment{
		ID: pid, Kind: store.KindInternal, AmountMinor: in.amount, Currency: in.currency,
		CustomerID: pgUUID(in.customerID), DebtorAccountID: pgUUID(in.debtor), CreditorAccountID: pgUUID(in.creditor),
	}
	if in.reference != "" {
		np.RemittanceInfo = pgtype.Text{String: in.reference, Valid: true}
	}

	// ADR-002 step 1: the claim and the payment commit before anything
	// leaves the service.
	b, err := s.store.Begin(ctx, who.Identity, store.Claim{KeyRef: ref, Operation: OpCreateTransfer, RequestHash: hash}, &np)
	if err != nil {
		return nil, s.beginError(ctx, err)
	}
	switch b.Outcome {
	case store.Replay:
		return s.replay(ctx, b.Key)
	case store.InProgress:
		return s.takeOver(ctx, who, ref, hash, in.stepUp)
	}
	s.log.InfoContext(ctx, "transfer accepted", "payment_id", pid.String(), "caller", who.Service)
	return s.settle(ctx, who.Identity, ref, b.Payment, in.stepUp)
}

func (s *Service) beginError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, store.ErrIdempotencyKeyReused):
		return paymentserr.New(codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
			"the idempotency key was used for a different request")
	case errors.Is(err, store.ErrInvalid):
		// Validation above should have caught it; the constraint is logged.
		s.log.WarnContext(ctx, "payment refused by the database", "error", err.Error())
		return invalid("request", "refused by a database rule")
	}
	return s.internal(ctx, "begin", err)
}

// takeOver answers a retry that found its key in progress. If the attempt
// holding it is older than the lease (it crashed, or gave up waiting for
// another service), this call takes the key over and finishes the payment;
// otherwise the client is told to come back.
func (s *Service) takeOver(ctx context.Context, who Caller, ref store.KeyRef, hash []byte, su *stepUpIn) (*paymentsv1.CreateInternalTransferResponse, error) {
	k, err := s.store.Reclaim(ctx, who.Identity, ref, s.staleBefore())
	if errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
		// Still fresh, or it has just become final: look again.
		b, berr := s.store.Begin(ctx, who.Identity, store.Claim{KeyRef: ref, Operation: OpCreateTransfer, RequestHash: hash}, nil)
		if berr != nil {
			return nil, s.beginError(ctx, berr)
		}
		if b.Outcome == store.Replay {
			return s.replay(ctx, b.Key)
		}
		return nil, errKeyInProgress()
	}
	if err != nil {
		return nil, s.internal(ctx, "reclaim", err)
	}
	if !k.PaymentID.Valid {
		return nil, s.internal(ctx, "reclaim", errors.New("in-progress transfer key has no payment"))
	}
	p, err := s.store.GetPayment(ctx, who.Identity, k.PaymentID.Bytes)
	if err != nil {
		return nil, s.internal(ctx, "read reclaimed payment", err)
	}
	s.log.InfoContext(ctx, "transfer taken over", "payment_id", p.ID.String(), "caller", who.Service)
	return s.settle(ctx, who.Identity, ref, p, su)
}

// replay returns the answer stored on a final key: the response, marked
// replayed, or the stored error.
func (s *Service) replay(ctx context.Context, k store.IdempotencyKey) (*paymentsv1.CreateInternalTransferResponse, error) {
	var resp paymentsv1.CreateInternalTransferResponse
	if err := s.replayInto(ctx, k, &resp); err != nil {
		return nil, err
	}
	resp.Replayed = true
	return &resp, nil
}

// replayInto decodes the response stored on a final key into resp, or
// returns the stored error.
func (s *Service) replayInto(ctx context.Context, k store.IdempotencyKey, resp proto.Message) error {
	if !k.ResponseCode.Valid {
		return s.internal(ctx, "replay", errors.New("final key without a response"))
	}
	if k.ResponseCode.Int32 != 0 {
		var st spb.Status
		if err := proto.Unmarshal(k.ResponseBody, &st); err != nil {
			return s.internal(ctx, "replay error", err)
		}
		return status.ErrorProto(&st)
	}
	if err := proto.Unmarshal(k.ResponseBody, resp); err != nil {
		return s.internal(ctx, "replay response", err)
	}
	return nil
}

// refusal is a decision not to move the money: the reason code recorded on
// the payment and the error returned (and stored on the key).
type refusal struct {
	reason string
	code   codes.Code
	api    paymentsv1.ErrorReason
	msg    string
	md     map[string]string
}

// settle finishes a created internal payment whose key this call holds:
//
//  1. If the payment has no approval yet, decide: KYC, customer status,
//     accounts, the fraud rules (with su, the request's step-up answer, if
//     any; nil from recovery), then the limits, which the database checks
//     while it records the approval. A refusal rejects the payment and fails the key. Nothing
//     has reached the ledger, so deciding again after a crash is safe.
//  2. Post to the ledger with the payment's derived key. A payment with an
//     approval is never decided again: it is posted, and a retry after a
//     crash gets the ledger's stored answer for the same key.
//  3. Record the ledger transaction and complete the key, in one
//     transaction.
//
// A dependency that does not answer leaves the key in progress and the
// payment created; the client's retry after the lease, or RecoverStale,
// continues from the last committed step.
func (s *Service) settle(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment, su *stepUpIn) (*paymentsv1.CreateInternalTransferResponse, error) {
	if p.State != store.StateCreated {
		// The key is in progress but the payment is final: they are always
		// finished together, so this is a bug.
		return nil, s.internal(ctx, "settle", fmt.Errorf("payment %s is %s with its key in progress", p.ID, p.State))
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.callTimeout)
	defer cancel()

	// creditorCustomer is who owns the creditor account, as the ledger
	// says: the payment.settled event names them (store/events.go).
	var creditorCustomer uuid.UUID
	if _, err := s.store.GetApproval(ctx, id, p.ID); errors.Is(err, store.ErrNotFound) {
		ref2, cust, err := s.decide(ctx, id, p, su)
		if err != nil {
			return nil, err
		}
		if ref2 != nil {
			return nil, s.reject(ctx, id, ref, p, *ref2)
		}
		creditorCustomer = cust
	} else if err != nil {
		return nil, s.internal(ctx, "read approval", err)
	} else {
		// Decided by an earlier attempt: ask the ledger again. The account's
		// customer never changes.
		acc, err := s.ledger.GetAccount(ctx, id.Actor, p.CreditorAccountID.Bytes)
		if err != nil {
			return nil, s.dependencyError(ctx, p, "the ledger", err)
		}
		if creditorCustomer, err = uuid.Parse(acc.CustomerID); err != nil {
			return nil, s.internal(ctx, "creditor customer", fmt.Errorf("creditor account has no customer: %w", err))
		}
	}

	txnID, err := s.ledger.PostTransfer(ctx, id.Actor, ledgerclient.Transfer{
		PaymentID: p.ID, DebtorAccountID: p.DebtorAccountID.Bytes, CreditorAccountID: p.CreditorAccountID.Bytes,
		AmountMinor: p.AmountMinor, Currency: p.Currency,
	})
	if err != nil {
		if r := ledgerRefusal(err); r != nil {
			return nil, s.reject(ctx, id, ref, p, *r)
		}
		if transient(err) {
			s.log.WarnContext(ctx, "ledger did not answer; transfer left to retry", "payment_id", p.ID.String(),
				"error", safeError(err), "ledger_reason", ledgererr.Reason(err))
			return nil, errUnavailable("the ledger")
		}
		s.log.ErrorContext(ctx, "ledger refused a transfer unexpectedly; left to retry", "payment_id", p.ID.String(),
			"error", safeError(err), "ledger_reason", ledgererr.Reason(err))
		return nil, errInternal()
	}

	settled := toPayment(p)
	settled.State = paymentsv1.PaymentState_PAYMENT_STATE_SETTLED
	settled.LedgerTransactionId = txnID.String()
	settled.UpdatedAt = timestamppb.New(s.now())
	resp := &paymentsv1.CreateInternalTransferResponse{Payment: settled}
	body, err := proto.Marshal(resp)
	if err != nil {
		return nil, s.internal(ctx, "encode response", err)
	}
	_, err = s.store.TransitionPayment(ctx, id,
		store.Transition{ID: p.ID, FromState: store.StateCreated, ToState: store.StateSettled, LedgerTxnID: pgUUID(txnID),
			CreditorCustomerID: pgUUID(creditorCustomer)},
		&store.Finish{KeyRef: ref, Response: store.Response{Code: 0, Body: body}})
	if err != nil {
		return s.finishError(ctx, id, p, err)
	}
	s.log.InfoContext(ctx, "transfer settled", "payment_id", p.ID.String(), "ledger_txn_id", txnID.String())
	return resp, nil
}

// finishError handles a failure to record the final state. If another
// worker finished the payment first, its stored answer (response or error)
// is the answer.
func (s *Service) finishError(ctx context.Context, id db.Identity, p store.Payment, err error) (*paymentsv1.CreateInternalTransferResponse, error) {
	if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
		if k, kerr := s.store.KeyForPayment(ctx, id, p.ID); kerr == nil && k.State != store.KeyInProgress {
			return s.replay(ctx, k)
		}
	}
	return nil, s.internal(ctx, "record final state", err)
}

// decide checks the debtor and the accounts, runs the fraud rules and
// records the approval. It returns a refusal, or an error if a dependency
// failed (the payment stays created and undecided); otherwise the customer
// who owns the creditor account.
func (s *Service) decide(ctx context.Context, id db.Identity, p store.Payment, su *stepUpIn) (*refusal, uuid.UUID, error) {
	customerID := uuid.UUID(p.CustomerID.Bytes)
	kyc, err := s.customers.KycStatus(ctx, id.Actor, customerID)
	if err != nil {
		r, err := s.customersError(ctx, p, err)
		return r, uuid.Nil, err
	}
	if r := checkDebtor(kyc, p); r != nil {
		return r, uuid.Nil, nil
	}

	acc, err := s.ledger.GetAccount(ctx, id.Actor, p.CreditorAccountID.Bytes)
	if err != nil {
		if ledgererr.Reason(err) == ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND) {
			return accountNotFound("creditor"), uuid.Nil, nil
		}
		return nil, uuid.Nil, s.dependencyError(ctx, p, "the ledger", err)
	}
	if r := checkCreditor(acc, p); r != nil {
		return r, uuid.Nil, nil
	}
	creditorCustomer, err := uuid.Parse(acc.CustomerID)
	if err != nil {
		return accountNotFound("creditor"), uuid.Nil, nil
	}

	r, err := s.approve(ctx, id, p, nil, su)
	return r, creditorCustomer, err
}

// approve reads the debtor's limits, runs the fraud rules (fraudCheck) and
// records the approval, which the database grants only within the limits
// and only after an 'allow'. payee is an outbound payment's payee, nil for
// an internal transfer.
func (s *Service) approve(ctx context.Context, id db.Identity, p store.Payment, payee *store.Payee, su *stepUpIn) (*refusal, error) {
	lim, err := s.customers.Limits(ctx, id.Actor, uuid.UUID(p.CustomerID.Bytes))
	if err != nil {
		return s.customersError(ctx, p, err)
	}
	limits, ok := limitsIn(lim, p.Currency)
	if !ok {
		return &refusal{reason: "limit_not_configured", code: codes.FailedPrecondition,
			api: paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED, msg: "no limits are configured in this currency",
			md: map[string]string{"limit": "not_configured"}}, nil
	}
	// The single limit needs no history, so it is told before the fraud
	// rules run; the database checks it again with the others.
	if p.AmountMinor > limits.Single {
		return limitRefusal("single_payment"), nil
	}
	if r, err := s.fraudCheck(ctx, id, p, limits.Single, payee, su); r != nil || err != nil {
		return r, err
	}
	_, err = s.store.Approve(ctx, id, p.ID, limits)
	for _, l := range []struct {
		err  error
		name string
	}{{store.ErrSingleLimit, "single_payment"}, {store.ErrDailyLimit, "daily_outflow"}, {store.ErrMonthlyLimit, "monthly_outflow"}} {
		if errors.Is(err, l.err) {
			return limitRefusal(l.name), nil
		}
	}
	if err != nil {
		return nil, s.internal(ctx, "approve", err)
	}
	return nil, nil
}

// limitRefusal refuses a payment past the named limit (single_payment,
// daily_outflow, monthly_outflow).
func limitRefusal(name string) *refusal {
	return &refusal{reason: "limit_exceeded_" + strings.TrimSuffix(name, "_payment"), code: codes.FailedPrecondition,
		api: paymentsv1.ErrorReason_ERROR_REASON_LIMIT_EXCEEDED, msg: "the payment exceeds the " +
			strings.ReplaceAll(name, "_", " ") + " limit", md: map[string]string{"limit": name}}
}

func (s *Service) customersError(ctx context.Context, p store.Payment, err error) (*refusal, error) {
	if customerserr.Reason(err) == customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND) {
		return &refusal{reason: "customer_not_found", code: codes.NotFound,
			api: paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND, msg: "no such customer"}, nil
	}
	return nil, s.dependencyError(ctx, p, "the customers service", err)
}

func (s *Service) dependencyError(ctx context.Context, p store.Payment, who string, err error) error {
	if transient(err) {
		s.log.WarnContext(ctx, "dependency did not answer; transfer left to retry", "payment_id", p.ID.String(),
			"dependency", who, "error", safeError(err))
		return errUnavailable(who)
	}
	s.log.ErrorContext(ctx, "dependency refused a check; transfer left to retry", "payment_id", p.ID.String(),
		"dependency", who, "error", safeError(err))
	return errInternal()
}

// checkDebtor refuses a debtor who may not pay now, or a debtor account
// that is not theirs in the payment's currency.
func checkDebtor(k *customersv1.GetKycStatusResponse, p store.Payment) *refusal {
	fp := func(reason string, api paymentsv1.ErrorReason, msg string) *refusal {
		return &refusal{reason: reason, code: codes.FailedPrecondition, api: api, msg: msg}
	}
	switch {
	case k.GetCustomerStatus() == customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED:
		return fp("customer_closed", paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_CLOSED, "the customer is closed")
	case k.GetState() != customersv1.KycState_KYC_STATE_VERIFIED:
		return fp("kyc_not_verified", paymentsv1.ErrorReason_ERROR_REASON_KYC_NOT_VERIFIED, "the customer's KYC is not verified")
	case k.GetCustomerStatus() != customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE:
		return fp("customer_suspended", paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_SUSPENDED, "the customer is suspended")
	}
	debtor := uuid.UUID(p.DebtorAccountID.Bytes).String()
	for _, a := range k.GetAccounts() {
		if a.GetLedgerAccountId() == debtor {
			if a.GetCurrency() != p.Currency {
				return currencyMismatch()
			}
			return nil
		}
	}
	return accountNotFound("debtor")
}

// checkCreditor accepts only a customer account in the payment's currency
// that can take money in. Settlement, income and other bank accounts are
// never the creditor of a customer's transfer.
func checkCreditor(a ledgerclient.Account, p store.Payment) *refusal {
	switch {
	case a.Class != ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER || a.CustomerID == "":
		return accountNotFound("creditor")
	case a.Currency != p.Currency:
		return currencyMismatch()
	case a.Status == ledgerv1.AccountStatus_ACCOUNT_STATUS_CLOSED:
		return &refusal{reason: "account_not_active", code: codes.FailedPrecondition,
			api: paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE, msg: "the creditor account is closed",
			md: map[string]string{"account": "creditor"}}
	}
	return nil
}

func accountNotFound(which string) *refusal {
	return &refusal{reason: which + "_account_not_found", code: codes.NotFound,
		api: paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND, msg: "no such " + which + " account",
		md: map[string]string{"account": which}}
}

func currencyMismatch() *refusal {
	return &refusal{reason: "currency_mismatch", code: codes.InvalidArgument,
		api: paymentsv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH, msg: "the currency is not the accounts' currency"}
}

// limitsIn picks the customer's single, daily and monthly limits in
// currency; ok is false unless all three are there.
func limitsIn(r *customersv1.GetCustomerLimitsResponse, currency string) (store.Limits, bool) {
	var l store.Limits
	for _, x := range r.GetLimits() {
		if x.GetCurrency() != currency || x.GetAmountMinor() <= 0 {
			continue
		}
		switch x.GetKind() {
		case customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT:
			l.Single = x.GetAmountMinor()
		case customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW:
			l.Daily = x.GetAmountMinor()
		case customersv1.LimitKind_LIMIT_KIND_MONTHLY_OUTFLOW:
			l.Monthly = x.GetAmountMinor()
		}
	}
	return l, l.Single > 0 && l.Daily > 0 && l.Monthly > 0
}

// ledgerRefusal maps the ledger's refusals of the movement itself to a
// payment refusal; nil for anything else (unavailable, or a bug).
func ledgerRefusal(err error) *refusal {
	switch ledgererr.Reason(err) {
	case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS):
		return &refusal{reason: "insufficient_funds", code: codes.FailedPrecondition,
			api: paymentsv1.ErrorReason_ERROR_REASON_INSUFFICIENT_FUNDS, msg: "not enough available balance"}
	case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE):
		return &refusal{reason: "account_not_active", code: codes.FailedPrecondition,
			api: paymentsv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_ACTIVE, msg: "an account is frozen, blocked or closed"}
	case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_CURRENCY_MISMATCH):
		return currencyMismatch()
	case ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND):
		r := accountNotFound("ledger")
		r.reason, r.msg, r.md = "account_not_found", "no such account", nil
		return r
	}
	return nil
}

// reject records the refusal on the payment and the key, in one
// transaction, and returns the error the client gets now and on every
// retry with the key. The error names the payment.
func (s *Service) reject(ctx context.Context, id db.Identity, ref store.KeyRef, p store.Payment, r refusal) error {
	md := map[string]string{"payment_id": p.ID.String()}
	for k, v := range r.md {
		md[k] = v
	}
	st := paymentserr.Status(r.code, r.api, r.msg, md)
	body, err := proto.Marshal(st.Proto())
	if err != nil {
		return s.internal(ctx, "encode refusal", err)
	}
	_, err = s.store.TransitionPayment(ctx, id,
		store.Transition{ID: p.ID, FromState: store.StateCreated, ToState: store.StateRejected,
			Reason: pgtype.Text{String: r.reason, Valid: true}},
		&store.Finish{KeyRef: ref, Failed: true, Response: store.Response{Code: int32(r.code), Body: body}}) //nolint:gosec // gRPC codes are 0 to 16
	if err != nil {
		if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
			if k, kerr := s.store.KeyForPayment(ctx, id, p.ID); kerr == nil && k.State != store.KeyInProgress {
				if k.ResponseCode.Valid && k.ResponseCode.Int32 != 0 {
					return s.replayInto(ctx, k, &spb.Status{})
				}
				// Another worker finished it first; its answer is the
				// answer, but this call cannot return a response from here.
				return paymentserr.New(codes.Aborted, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_IN_PROGRESS,
					"the payment was finished by another attempt; retry to read its answer")
			}
		}
		return s.internal(ctx, "record refusal", err)
	}
	s.log.InfoContext(ctx, "payment rejected", "payment_id", p.ID.String(), "kind", string(p.Kind), "reason", r.reason)
	return st.Err()
}

func pgUUID(u uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: u, Valid: true} }
