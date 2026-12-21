package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/fraud"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The pre-payment fraud decision (P3.8, docs/design/payments.md "Fraud
// rules (P3.8)"). It runs in the decision step of internal transfers and
// outbound payments, after every other check and before the limit
// approval, so before any ledger posting or hold:
//
//	allow    proceed to the approval
//	step_up  reject fraud_step_up_required (a passed step-up answers it)
//	review   reject fraud_review (there is no under-review state yet)
//	block    reject fraud_blocked
//	error    never allow: UNAVAILABLE while an input does not answer (the
//	         payment stays created for a retry), else reject fraud_check_failed
//
// The decision is recorded (store.RecordFraudDecision) before it is acted
// on, and the first one recorded is the payment's decision: a retry or
// recovery reads it back. The database approves no payment without an
// 'allow' (migration 00005).

// DefaultStepUpTTL is how long after a step-up refusal its confirmation is
// accepted.
const DefaultStepUpTTL = 10 * time.Minute

// Payment reasons recorded for fraud refusals.
const (
	reasonFraudStepUp        = "fraud_step_up_required"
	reasonFraudReview        = "fraud_review"
	reasonFraudBlocked       = "fraud_blocked"
	reasonFraudStepUpInvalid = "fraud_step_up_invalid"
	reasonFraudCheckFailed   = "fraud_check_failed"
)

// stepUpIn is a validated StepUpConfirmation.
type stepUpIn struct {
	paymentID   uuid.UUID
	challengeID string
	response    string
}

func validateStepUp(su *paymentsv1.StepUpConfirmation) (*stepUpIn, error) {
	if su == nil {
		return nil, nil
	}
	id, err := parseID("step_up.payment_id", su.GetPaymentId())
	if err != nil {
		return nil, err
	}
	token := func(s string, maxLen int) bool {
		return s != "" && len(s) <= maxLen && strings.IndexFunc(s, func(r rune) bool {
			return r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
		}) < 0
	}
	if !token(su.GetChallengeId(), 128) {
		return nil, invalid("step_up.challenge_id", "must be 1 to 128 of A-Z a-z 0-9 _ -")
	}
	if !token(su.GetResponse(), 64) {
		return nil, invalid("step_up.response", "must be 1 to 64 of A-Z a-z 0-9 _ -")
	}
	return &stepUpIn{paymentID: id, challengeID: su.GetChallengeId(), response: su.GetResponse()}, nil
}

// ---------------------------------------------------------------------------
// History over payments' own tables
// ---------------------------------------------------------------------------

// FraudHistory implements fraud.History over the payments database. The
// store calls need the caller's identity, which the History interface does
// not carry: the service puts it in the context it passes to Decide, and a
// call without one is an error (so the rules fail closed).
type FraudHistory struct {
	store Store
	max   int32
}

var _ fraud.History = (*FraudHistory)(nil)

// NewFraudHistory returns the history for an engine whose config has
// maxHistory: it reads one row more, so an overflow is an error, not a
// silent truncation.
func NewFraudHistory(st Store, maxHistory int) *FraudHistory {
	if maxHistory < 0 || maxHistory > math.MaxInt32-1 {
		maxHistory = math.MaxInt32 - 1
	}
	return &FraudHistory{store: st, max: int32(maxHistory)} //nolint:gosec // bounded above
}

type historyIdentityKey struct{}

func withHistoryIdentity(ctx context.Context, id db.Identity) context.Context {
	return context.WithValue(ctx, historyIdentityKey{}, id)
}

var errNoHistoryIdentity = errors.New("payments: fraud history read without an identity")

func historyArgs(ctx context.Context, customerID string) (db.Identity, uuid.UUID, error) {
	id, ok := ctx.Value(historyIdentityKey{}).(db.Identity)
	if !ok {
		return id, uuid.Nil, errNoHistoryIdentity
	}
	cid, err := uuid.Parse(customerID)
	if err != nil {
		return id, uuid.Nil, fmt.Errorf("payments: fraud history: customer id: %w", err)
	}
	return id, cid, nil
}

// Since implements fraud.History.
func (h *FraudHistory) Since(ctx context.Context, customerID string, since, before time.Time) ([]fraud.Activity, error) {
	id, cid, err := historyArgs(ctx, customerID)
	if err != nil {
		return nil, err
	}
	rows, err := h.store.ListFraudActivity(ctx, id, cid, since, before, h.max+1)
	if err != nil {
		return nil, err
	}
	out := make([]fraud.Activity, len(rows))
	for i, r := range rows {
		out[i] = fraud.Activity{At: r.At, AmountMinor: r.AmountMinor, Outbound: r.Outbound}
		if r.PayeeID != uuid.Nil {
			out[i].PayeeID, out[i].PayeeCreatedAt = r.PayeeID.String(), r.PayeeCreatedAt
		}
	}
	return out, nil
}

// LastBefore implements fraud.History.
func (h *FraudHistory) LastBefore(ctx context.Context, customerID string, t time.Time) (time.Time, bool, error) {
	id, cid, err := historyArgs(ctx, customerID)
	if err != nil {
		return time.Time{}, false, err
	}
	return h.store.LastFraudActivity(ctx, id, cid, t)
}

// ---------------------------------------------------------------------------
// The decision step
// ---------------------------------------------------------------------------

// fraudCheck decides p, or reads the decision recorded for it, and returns
// the refusal the decision asks for (nil to proceed), or an error if an
// input did not answer (the payment stays created). payee is the payee of
// an outbound payment, nil for an internal transfer; single is the debtor's
// single-payment limit in the payment's currency.
func (s *Service) fraudCheck(ctx context.Context, id db.Identity, p store.Payment, single int64, payee *store.Payee, su *stepUpIn) (*refusal, error) {
	d, err := s.store.GetFraudDecision(ctx, id, p.ID)
	if err == nil {
		return s.fraudRefusal(ctx, id, p, d)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, s.internal(ctx, "read fraud decision", err)
	}

	var stepUpFor uuid.UUID
	if su != nil {
		ok, err := s.verifyStepUp(ctx, id, p, su)
		if err != nil {
			return nil, err
		}
		if !ok {
			s.log.InfoContext(ctx, "step-up confirmation refused", "payment_id", p.ID.String())
			return stepUpInvalid(), nil
		}
		stepUpFor = su.paymentID
	}

	pc, r, err := s.fraudContext(ctx, id, p, single, payee)
	if r != nil || err != nil {
		return r, err
	}
	pc.StepUpPassed = stepUpFor != uuid.Nil
	dec, err := s.fraud.Decide(withHistoryIdentity(ctx, id), pc)
	if err != nil {
		return s.fraudError(ctx, p, err)
	}
	nd, err := newFraudDecision(p.ID, dec, stepUpFor)
	if err != nil {
		return nil, s.internal(ctx, "encode fraud decision", err)
	}
	rec, err := s.store.RecordFraudDecision(ctx, id, nd)
	switch {
	case errors.Is(err, store.ErrStepUpSpent), stepUpFor != uuid.Nil && errors.Is(err, store.ErrFraudRule):
		// Spent by another payment between the check and the insert, or
		// the refused payment no longer qualifies.
		s.log.InfoContext(ctx, "step-up confirmation refused", "payment_id", p.ID.String())
		return stepUpInvalid(), nil
	case err != nil:
		return nil, s.internal(ctx, "record fraud decision", err)
	}
	// Codes and the fingerprint only: no amounts, no ids but the payment's,
	// no detail. If another attempt recorded first, this is its decision.
	s.log.InfoContext(ctx, "fraud decision", "payment_id", p.ID.String(), "outcome", rec.Outcome,
		"codes", strings.Join(rec.ReasonCodes, ","), "escalated", rec.Escalated,
		"config_version", rec.ConfigVersion, "step_up_passed", rec.StepUpPaymentID.Valid)
	return s.fraudRefusal(ctx, id, p, rec)
}

// fraudContext builds what the rules see from payments' own data: the
// payment row, the debtor's ledger account (opening time as tenure,
// available balance), the single limit already read, and for an outbound
// payment its payee and whether it was paid before. There is no session
// signal yet (device, country): the api gateway does not forward one.
func (s *Service) fraudContext(ctx context.Context, id db.Identity, p store.Payment, single int64, payee *store.Payee) (fraud.PaymentContext, *refusal, error) {
	pc := fraud.PaymentContext{
		PaymentID: p.ID.String(), CustomerID: uuid.UUID(p.CustomerID.Bytes).String(), Kind: fraud.Internal,
		Channel: fraud.ChannelAPI, At: p.CreatedAt.Time, AmountMinor: p.AmountMinor, Currency: p.Currency,
		SingleLimitMinor: single,
	}
	if id.Service == API {
		pc.Channel = fraud.ChannelApp
	}
	acc, err := s.ledger.GetAccount(ctx, id.Actor, p.DebtorAccountID.Bytes)
	if err != nil {
		if ledgererr.Reason(err) == ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND) {
			return pc, accountNotFound("debtor"), nil
		}
		return pc, nil, s.dependencyError(ctx, p, "the ledger", err)
	}
	pc.CustomerSince = acc.CreatedAt
	if acc.AvailableMinor > 0 {
		pc.BalanceMinor = acc.AvailableMinor
	}
	if payee != nil {
		paid, err := s.store.PayeePaidBefore(ctx, id, payee.ID, p.ID)
		if err != nil {
			return pc, nil, s.internal(ctx, "read payee use", err)
		}
		pc.Kind = fraud.Outbound
		pc.Payee = &fraud.Payee{ID: payee.ID.String(), CreatedAt: payee.CreatedAt.Time,
			AvailableAt: payee.CreatedAt.Time.Add(s.coolOff), FirstUse: !paid}
	}
	return pc, nil, nil
}

// fraudError answers a decision the rules could not make. Never an allow:
// inputs that did not answer (the history read, a deadline) leave the
// payment created for a retry or recovery; a context the rules refuse, or
// more history than they accept, is refused.
func (s *Service) fraudError(ctx context.Context, p store.Payment, err error) (*refusal, error) {
	if errors.Is(err, fraud.ErrInvalidContext) || errors.Is(err, fraud.ErrHistoryTooLarge) {
		s.log.ErrorContext(ctx, "fraud rules could not judge a payment; refused", "payment_id", p.ID.String(),
			"error", safeError(err))
		return &refusal{reason: reasonFraudCheckFailed, code: codes.Internal,
			api: paymentsv1.ErrorReason_ERROR_REASON_FRAUD_CHECK_FAILED, msg: "the payment could not be checked"}, nil
	}
	s.log.WarnContext(ctx, "fraud rules did not answer; payment left to retry", "payment_id", p.ID.String(),
		"error", safeError(err))
	return nil, errUnavailable("the fraud rules")
}

type fraudReasonJSON struct {
	Rule      string `json:"rule"`
	Code      string `json:"code"`
	Outcome   string `json:"outcome"`
	Satisfied bool   `json:"satisfied,omitempty"`
	Detail    string `json:"detail"`
}

func newFraudDecision(paymentID uuid.UUID, d fraud.Decision, stepUpFor uuid.UUID) (store.NewFraudDecision, error) {
	rs := make([]fraudReasonJSON, len(d.Reasons))
	for i, r := range d.Reasons {
		rs[i] = fraudReasonJSON{Rule: r.Rule, Code: r.Code, Outcome: r.Outcome.String(), Satisfied: r.Satisfied, Detail: r.Detail}
	}
	b, err := json.Marshal(rs)
	if err != nil {
		return store.NewFraudDecision{}, err
	}
	return store.NewFraudDecision{PaymentID: paymentID, Outcome: d.Outcome.String(), ReasonCodes: d.Codes(),
		Reasons: b, Escalated: d.Escalated, ConfigVersion: d.ConfigVersion, StepUpPaymentID: stepUpFor}, nil
}

// fraudRefusal maps a recorded decision to the refusal it asks for; nil
// for allow. An outcome it does not know is refused (fail closed).
func (s *Service) fraudRefusal(ctx context.Context, id db.Identity, p store.Payment, d store.FraudDecision) (*refusal, error) {
	fp := func(reason string, api paymentsv1.ErrorReason, msg string) *refusal {
		return &refusal{reason: reason, code: codes.FailedPrecondition, api: api, msg: msg}
	}
	switch d.Outcome {
	case store.FraudAllow:
		return nil, nil
	case store.FraudStepUp:
		r := fp(reasonFraudStepUp, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_REQUIRED,
			"confirm this payment with the extra authentication, then send it again with step_up")
		if s.stepUp != nil {
			b, err := s.stepUpBinding(ctx, id, p)
			if err != nil {
				return nil, err
			}
			ch, err := s.stepUp.Challenge(ctx, uuid.UUID(p.CustomerID.Bytes).String(), b)
			if err != nil {
				return nil, s.internal(ctx, "step-up challenge", err)
			}
			r.md = map[string]string{"challenge_id": ch}
		}
		return r, nil
	case store.FraudReview:
		return fp(reasonFraudReview, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_REVIEW,
			"the payment is held for review; contact the bank"), nil
	case store.FraudBlock:
		return fp(reasonFraudBlocked, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_BLOCKED,
			"the payment cannot be made"), nil
	}
	s.log.ErrorContext(ctx, "unknown fraud outcome recorded; refused", "payment_id", p.ID.String(), "outcome", d.Outcome)
	return fp(reasonFraudBlocked, paymentsv1.ErrorReason_ERROR_REASON_FRAUD_BLOCKED, "the payment cannot be made"), nil
}

func stepUpInvalid() *refusal {
	return &refusal{reason: reasonFraudStepUpInvalid, code: codes.FailedPrecondition,
		api: paymentsv1.ErrorReason_ERROR_REASON_FRAUD_STEP_UP_INVALID,
		msg: "the step-up confirmation does not answer a step-up of this payment, is wrong or expired, or was used"}
}

// stepUpBinding is what a step-up challenge is bound to: the refused
// payment, the API client and idempotency key it was sent with, its amount
// and currency, its debtor account and its creditor account or payee. The
// customer is bound separately by the verifier.
func (s *Service) stepUpBinding(ctx context.Context, id db.Identity, p store.Payment) (string, error) {
	k, err := s.store.KeyForPayment(ctx, id, p.ID)
	if err != nil {
		return "", s.internal(ctx, "read payment key", err)
	}
	return bindingOf(p, k), nil
}

func bindingOf(p store.Payment, k store.IdempotencyKey) string {
	return fmt.Sprintf("v1|%s|%s|%s|%d|%s|%s|%s|%s|%s|%s", p.ID, p.Kind, k.Service, p.AmountMinor, p.Currency,
		uuid.UUID(p.DebtorAccountID.Bytes), uuid.UUID(p.CreditorAccountID.Bytes), uuid.UUID(p.PayeeID.Bytes),
		k.ClientID, k.Key)
}

// verifyStepUp reports whether su answers a step-up refusal of the same
// payment: the refused payment is the same customer's, of the same kind,
// amount, currency, debtor, creditor and payee, rejected for step-up no more
// than the TTL before p was created, sent by the same service and API
// client, and the verifier accepts the answer for its binding. Spending it
// once is the database's (fraud_decisions.step_up_payment_id is unique).
func (s *Service) verifyStepUp(ctx context.Context, id db.Identity, p store.Payment, su *stepUpIn) (bool, error) {
	if s.stepUp == nil || su.paymentID == p.ID {
		return false, nil
	}
	p0, err := s.store.GetPayment(ctx, id, su.paymentID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, s.internal(ctx, "read step-up payment", err)
	}
	age := p.CreatedAt.Time.Sub(p0.CreatedAt.Time)
	if p0.CustomerID != p.CustomerID || p0.Kind != p.Kind || p0.State != store.StateRejected ||
		p0.Reason.String != reasonFraudStepUp || p0.AmountMinor != p.AmountMinor || p0.Currency != p.Currency ||
		p0.DebtorAccountID != p.DebtorAccountID || p0.CreditorAccountID != p.CreditorAccountID ||
		p0.PayeeID != p.PayeeID || age < 0 || age > s.stepUpTTL {
		return false, nil
	}
	k0, err := s.store.KeyForPayment(ctx, id, p0.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, s.internal(ctx, "read step-up key", err)
	}
	k, err := s.store.KeyForPayment(ctx, id, p.ID)
	if err != nil {
		return false, s.internal(ctx, "read payment key", err)
	}
	if k.Service != k0.Service || k.ClientID != k0.ClientID {
		return false, nil
	}
	ok, err := s.stepUp.Verify(ctx, uuid.UUID(p.CustomerID.Bytes).String(), bindingOf(p0, k0), su.challengeID, su.response)
	if err != nil {
		return false, s.internal(ctx, "verify step-up", err)
	}
	return ok, nil
}
