package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// ChangeStore is the part of *store.Store maker-checker change requests use.
type ChangeStore interface {
	RequestChange(ctx context.Context, id db.Identity, p store.NewChange) (store.Change, error)
	ChangeByIdempotencyKey(ctx context.Context, id db.Identity, key string) (store.Change, error)
	GetChange(ctx context.Context, id db.Identity, changeID uuid.UUID) (store.Change, error)
	ListChanges(ctx context.Context, id db.Identity, f store.ChangeFilter) ([]store.Change, error)
	SetChangeLedgerChange(ctx context.Context, id db.Identity, changeID, ledgerChangeID uuid.UUID) error
	ApproveChange(ctx context.Context, id db.Identity, changeID uuid.UUID, verifiedTier string) (store.Change, bool, error)
	RejectChange(ctx context.Context, id db.Identity, changeID uuid.UUID, reason string) (store.Change, bool, error)
	ExpireChange(ctx context.Context, id db.Identity, changeID uuid.UUID) (store.Change, bool, error)
	ExpiredChanges(ctx context.Context, id db.Identity, limit int32) ([]uuid.UUID, error)
	CustomerLimits(ctx context.Context, id db.Identity, customerID uuid.UUID, tier string) ([]store.EffectiveLimit, error)
}

var _ ChangeStore = (*store.Store)(nil)

// DefaultChangeTTL is how long a change request waits for a checker.
const DefaultChangeTTL = 24 * time.Hour

// MaxChangeTTL is the longest the database accepts (change_expiry_window).
const MaxChangeTTL = 30 * 24 * time.Hour

// actorChangeExpiry is the job that expires stale requests.
const actorChangeExpiry = "system:change-expiry"

var (
	tierPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

func changeNotFound() error {
	return customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_NOT_FOUND, "no such change request")
}

func changeState() error {
	return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_STATE_NOT_ALLOWED,
		"the change request is not in a state that allows this")
}

func changeExpired() error {
	return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_EXPIRED,
		"the change request expired before it was decided; make a new request")
}

func changeNotAllowed() error {
	return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_NOT_ALLOWED,
		"the customer's state does not allow this change")
}

// changeError maps the store's errors for a change request. notFound is the
// error for ErrNotFound: the request, or (when requesting) the customer.
func (s *Service) changeError(what string, err error, notFound func() error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return notFound()
	case errors.Is(err, store.ErrChangeState):
		return changeState()
	case errors.Is(err, store.ErrChangeExpired):
		return changeExpired()
	case errors.Is(err, store.ErrChangeNotAllowed):
		return changeNotAllowed()
	case errors.Is(err, store.ErrSameMakerChecker):
		return sameMakerChecker()
	}
	return s.storeError(what, err)
}

func limitKindName(k customersv1.LimitKind) string {
	switch k {
	case customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT:
		return "single_payment"
	case customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW:
		return "daily_outflow"
	case customersv1.LimitKind_LIMIT_KIND_MONTHLY_OUTFLOW:
		return "monthly_outflow"
	case customersv1.LimitKind_LIMIT_KIND_MAX_BALANCE:
		return "max_balance"
	}
	return ""
}

// validateChange checks a request and turns it into what the store records
// (without the id, TTL and hash). Contact values are normalised as at
// creation. Invalid fields are named, never echoed.
func validateChange(req *customersv1.RequestCustomerChangeRequest) (store.NewChange, error) {
	var p store.NewChange
	if !idempotencyKeyPattern.MatchString(req.GetIdempotencyKey()) {
		return p, invalid("idempotency_key", "1 to 128 of A-Z a-z 0-9 _ . : -")
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return p, err
	}
	if !reasonPattern.MatchString(req.GetReasonCode()) {
		return p, invalid("reason_code", "a code: a-z 0-9 _ starting with a letter, at most 64")
	}
	p.CustomerID, p.IdempotencyKey, p.ReasonCode = cid, req.GetIdempotencyKey(), req.GetReasonCode()
	switch ch := req.GetChange().(type) {
	case *customersv1.RequestCustomerChangeRequest_LimitOverride:
		lo := ch.LimitOverride
		p.Kind = store.KindLimitOverride
		if p.LimitKind = limitKindName(lo.GetKind()); p.LimitKind == "" {
			return p, invalid("limit_override.kind", "a limit kind")
		}
		if p.LimitCurrency = lo.GetCurrency(); !currencyPattern.MatchString(p.LimitCurrency) {
			return p, invalid("limit_override.currency", "ISO 4217 code, upper case")
		}
		if !lo.GetRemove() {
			if lo.GetAmountMinor() < 0 {
				return p, invalid("limit_override.amount_minor", "0 or more")
			}
			v := lo.GetAmountMinor()
			p.LimitAmount = &v
		}
	case *customersv1.RequestCustomerChangeRequest_TierChange:
		p.Kind = store.KindTierChange
		if p.NewTier = ch.TierChange.GetNewTier(); !tierPattern.MatchString(p.NewTier) {
			return p, invalid("tier_change.new_tier", "a tier code")
		}
	case *customersv1.RequestCustomerChangeRequest_FreezeLift:
		p.Kind = store.KindFreezeLift
	case *customersv1.RequestCustomerChangeRequest_EddClear:
		p.Kind = store.KindEDDClear
	case *customersv1.RequestCustomerChangeRequest_ContactChange:
		p.Kind = store.KindContactChange
		p.NewMobile = ch.ContactChange.GetMobile()
		p.NewEmail = strings.ToLower(strings.TrimSpace(ch.ContactChange.GetEmail()))
		if p.NewMobile == "" && p.NewEmail == "" {
			return p, invalid("contact_change", "a new mobile, email or both")
		}
		if p.NewMobile != "" && !mobilePattern.MatchString(p.NewMobile) {
			return p, invalid("contact_change.mobile", "E.164, for example +971501234567")
		}
		if p.NewEmail != "" && (len(p.NewEmail) > 254 || !emailPattern.MatchString(p.NewEmail)) {
			return p, invalid("contact_change.email", "an email address")
		}
	default:
		return p, invalid("change", "exactly one change")
	}
	return p, nil
}

// changeHash tells a replay from a reused key: SHA-256 of the request's
// deterministic encoding without the key. It covers new contact details, so
// it is stored where the reporting roles cannot read it.
func changeHash(req *customersv1.RequestCustomerChangeRequest) ([]byte, error) {
	c, ok := proto.Clone(req).(*customersv1.RequestCustomerChangeRequest)
	if !ok {
		return nil, fmt.Errorf("clone request")
	}
	c.IdempotencyKey = ""
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// RequestCustomerChange implements customersv1.CustomerServiceServer: the
// maker's request. See the design note ("Maker-checker change requests").
func (s *Service) RequestCustomerChange(ctx context.Context, req *customersv1.RequestCustomerChangeRequest) (*customersv1.RequestCustomerChangeResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	p, err := validateChange(req)
	if err != nil {
		return nil, err
	}
	hash, err := changeHash(req)
	if err != nil {
		return nil, s.internal("change hash", err)
	}
	if resp, done, err := s.replayChange(ctx, id, p.IdempotencyKey, hash); done {
		return resp, err
	}
	if p.ID, err = s.newID(); err != nil {
		return nil, s.internal("generate id", err)
	}
	p.TTL, p.RequestHash = s.changeTTL, hash
	c, err := s.changes.RequestChange(ctx, id, p)
	if errors.Is(err, store.ErrIdempotencyKeyExists) {
		// A concurrent request with the same key won the race.
		if resp, done, err := s.replayChange(ctx, id, p.IdempotencyKey, hash); done {
			return resp, err
		}
		return nil, s.internal("idempotency key vanished", err)
	}
	if err != nil {
		return nil, s.changeError("request change", err, customerNotFound)
	}
	s.log.InfoContext(ctx, "customer change requested", "change_id", c.ID.String(), "customer_id", c.CustomerID.String(),
		"kind", c.Kind, "fields", c.ContactFields())
	if c, err = s.requestLift(ctx, id, c); err != nil {
		return nil, err
	}
	return &customersv1.RequestCustomerChangeResponse{Change: toCustomerChange(c)}, nil
}

// replayChange answers a request whose key the caller used before: the same
// request by the same person returns the stored one (finishing a freeze
// lift's ledger step), anything else is IDEMPOTENCY_KEY_REUSED. done is false
// when the key is new.
func (s *Service) replayChange(ctx context.Context, id db.Identity, key string, hash []byte) (*customersv1.RequestCustomerChangeResponse, bool, error) {
	c, err := s.changes.ChangeByIdempotencyKey(ctx, id, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, s.storeError("change idempotency lookup", err)
	}
	if !hmac.Equal(hash, c.RequestHash) || c.RequestedBy != id.Actor {
		return nil, true, customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
			"idempotency key was used for a different request")
	}
	if c, err = s.requestLift(ctx, id, c); err != nil {
		return nil, true, err
	}
	return &customersv1.RequestCustomerChangeResponse{Change: toCustomerChange(c), Replayed: true}, true, nil
}

// requestLift makes a pending freeze lift's ledger request: the ledger is
// asked, as the maker, to make the frozen account active, and holds that
// until a different person approves it. ApproveCustomerChange approves it as
// the checker, so one human approval satisfies both maker-checker rules with
// the same two people. Nothing is asked when no account is restricted, or
// when the request is already made; only the maker makes it.
func (s *Service) requestLift(ctx context.Context, id db.Identity, c store.Change) (store.Change, error) {
	if c.Kind != store.KindFreezeLift || c.State != store.ChangePending || c.LedgerChangeID != uuid.Nil ||
		c.RequestedBy != id.Actor || c.Expired {
		return c, nil
	}
	acct, restricted, err := s.restrictedAccount(ctx, id, c.CustomerID)
	if err != nil || !restricted {
		return c, err
	}
	change, err := s.ledger.RequestUnblock(ctx, acct, id.Actor)
	if err != nil {
		return c, s.ledgerError("request unfreeze", err)
	}
	if change == uuid.Nil {
		return c, nil
	}
	if err := s.changes.SetChangeLedgerChange(ctx, id, c.ID, change); err != nil {
		return c, s.changeError("record ledger change", err, changeNotFound)
	}
	s.log.InfoContext(ctx, "freeze lift requested in the ledger", "change_id", c.ID.String(), "customer_id", c.CustomerID.String())
	out, err := s.changes.GetChange(ctx, id, c.ID)
	if err != nil {
		return c, s.changeError("get change", err, changeNotFound)
	}
	return out, nil
}

// restrictedAccount is the customer's ledger account that is debit-blocked
// or frozen, if any (one at most is supported: decision 27).
func (s *Service) restrictedAccount(ctx context.Context, id db.Identity, customerID uuid.UUID) (uuid.UUID, bool, error) {
	accounts, err := s.kyc.Accounts(ctx, id, customerID)
	if err != nil {
		return uuid.Nil, false, s.storeError("list accounts", err)
	}
	ids := make([]uuid.UUID, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.LedgerAccountID)
	}
	return s.pendingAccount(ctx, ids)
}

// ApproveCustomerChange implements customersv1.CustomerServiceServer: the
// checker's approval.
func (s *Service) ApproveCustomerChange(ctx context.Context, req *customersv1.ApproveCustomerChangeRequest) (*customersv1.ApproveCustomerChangeResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	changeID, err := parseID("change_id", req.GetChangeId())
	if err != nil {
		return nil, err
	}
	c, err := s.changes.GetChange(ctx, id, changeID)
	if err != nil {
		return nil, s.changeError("get change", err, changeNotFound)
	}
	switch c.State {
	case store.ChangeApproved:
		return &customersv1.ApproveCustomerChangeResponse{Change: toCustomerChange(c)}, nil
	case store.ChangePending:
	default:
		return nil, changeState()
	}
	if c.RequestedBy == id.Actor {
		return nil, sameMakerChecker()
	}
	if c.Expired {
		s.expireOne(ctx, changeID)
		return nil, changeExpired()
	}
	if c.Kind == store.KindFreezeLift {
		if err := s.approveLiftInLedger(ctx, id, c); err != nil {
			return nil, err
		}
	}
	done, changed, err := s.changes.ApproveChange(ctx, id, changeID, VerifiedTier)
	if err != nil {
		if errors.Is(err, store.ErrChangeExpired) || customerserr.Reason(err) == "CHANGE_REQUEST_EXPIRED" {
			s.expireOne(ctx, changeID)
		}
		return nil, s.changeError("approve change", err, changeNotFound)
	}
	if changed {
		s.log.InfoContext(ctx, "customer change approved", "change_id", changeID.String(), "customer_id", done.CustomerID.String(),
			"kind", done.Kind, "fields", done.ContactFields())
	}
	if done, err = s.changes.GetChange(ctx, id, changeID); err != nil {
		return nil, s.changeError("get change", err, changeNotFound)
	}
	return &customersv1.ApproveCustomerChangeResponse{Change: toCustomerChange(done)}, nil
}

// approveLiftInLedger approves the ledger's unfreeze as the checker. The
// ledger checks for itself that the checker is not the maker and is a
// person. If the account is already active (an earlier approval whose
// customers step did not commit, or a concurrent one) there is nothing to do.
func (s *Service) approveLiftInLedger(ctx context.Context, id db.Identity, c store.Change) error {
	acct, restricted, err := s.restrictedAccount(ctx, id, c.CustomerID)
	if err != nil || !restricted {
		return err
	}
	if c.LedgerChangeID == uuid.Nil {
		return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CHANGE_REQUEST_STATE_NOT_ALLOWED,
			"the ledger request is not made yet; the maker repeats the request")
	}
	if err := s.ledger.ApproveChange(ctx, c.LedgerChangeID, id.Actor); err != nil {
		if st, serr := s.ledger.Status(ctx, acct); serr == nil && st == ledgerclient.StatusActive {
			return nil
		}
		return s.ledgerError("approve unfreeze", err)
	}
	return nil
}

// RejectCustomerChange implements customersv1.CustomerServiceServer: the
// checker's refusal.
func (s *Service) RejectCustomerChange(ctx context.Context, req *customersv1.RejectCustomerChangeRequest) (*customersv1.RejectCustomerChangeResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	changeID, err := parseID("change_id", req.GetChangeId())
	if err != nil {
		return nil, err
	}
	if !reasonPattern.MatchString(req.GetReasonCode()) {
		return nil, invalid("reason_code", "a code: a-z 0-9 _ starting with a letter, at most 64")
	}
	c, err := s.changes.GetChange(ctx, id, changeID)
	if err != nil {
		return nil, s.changeError("get change", err, changeNotFound)
	}
	switch c.State {
	case store.ChangeRejected:
		return &customersv1.RejectCustomerChangeResponse{Change: toCustomerChange(c)}, nil
	case store.ChangePending:
	default:
		return nil, changeState()
	}
	if c.RequestedBy == id.Actor {
		return nil, sameMakerChecker()
	}
	if c.Expired {
		s.expireOne(ctx, changeID)
		return nil, changeExpired()
	}
	done, changed, err := s.changes.RejectChange(ctx, id, changeID, req.GetReasonCode())
	if err != nil {
		return nil, s.changeError("reject change", err, changeNotFound)
	}
	if changed {
		s.log.InfoContext(ctx, "customer change rejected", "change_id", changeID.String(), "customer_id", done.CustomerID.String(), "kind", done.Kind)
		s.reassertFreeze(ctx, done)
	}
	return &customersv1.RejectCustomerChangeResponse{Change: toCustomerChange(done)}, nil
}

// reassertFreeze freezes again the account of a freeze lift that did not
// happen (rejected or expired), in case the ledger had already unfrozen it.
// Restrict is idempotent; if this fails the screening sweep does it, since
// the store marked the case unsynced.
func (s *Service) reassertFreeze(ctx context.Context, c store.Change) {
	if c.Kind != store.KindFreezeLift {
		return
	}
	if err := s.syncCase(ctx, c.CaseID, c.CustomerID, store.CaseConfirmed, actorScreening); err != nil {
		s.log.ErrorContext(ctx, "re-asserting a freeze failed; the sweep will retry", "change_id", c.ID.String(),
			"case_id", c.CaseID.String(), "error", err.Error())
	}
}

// expireOne expires a request found past its expiry while someone tried to
// decide it. Failures are logged; the sweep expires it later.
func (s *Service) expireOne(ctx context.Context, changeID uuid.UUID) {
	c, changed, err := s.changes.ExpireChange(ctx, s.system(actorChangeExpiry), changeID)
	if err != nil {
		s.log.ErrorContext(ctx, "expire change request failed", "change_id", changeID.String(), "error", err.Error())
		return
	}
	if changed {
		s.log.InfoContext(ctx, "customer change expired", "change_id", changeID.String(), "customer_id", c.CustomerID.String(), "kind", c.Kind)
		s.reassertFreeze(ctx, c)
	}
}

// ExpireChangeRequests expires every pending request past its expiry, and
// returns how many. Safe to repeat and to run from several workers.
func (s *Service) ExpireChangeRequests(ctx context.Context) (int, error) {
	sys := s.system(actorChangeExpiry)
	ids, err := s.changes.ExpiredChanges(ctx, sys, maintenanceBatch)
	if err != nil {
		return 0, s.storeError("list expired change requests", err)
	}
	var errs []error
	done := 0
	for _, cid := range ids {
		c, changed, err := s.changes.ExpireChange(ctx, sys, cid)
		if err != nil {
			s.log.ErrorContext(ctx, "expire change request failed", "change_id", cid.String(), "error", err.Error())
			errs = append(errs, err)
			continue
		}
		if changed {
			done++
			s.log.InfoContext(ctx, "customer change expired", "change_id", cid.String(), "customer_id", c.CustomerID.String(), "kind", c.Kind)
			s.reassertFreeze(ctx, c)
		}
	}
	return done, errors.Join(errs...)
}

// ListCustomerChanges implements customersv1.CustomerServiceServer.
func (s *Service) ListCustomerChanges(ctx context.Context, req *customersv1.ListCustomerChangesRequest) (*customersv1.ListCustomerChangesResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := notCustomer(id); err != nil {
		return nil, err
	}
	f := store.ChangeFilter{Limit: req.GetPageSize()}
	if f.Limit < 0 || f.Limit > 100 {
		return nil, invalid("page_size", "1 to 100")
	}
	if f.Limit == 0 {
		f.Limit = 50
	}
	if req.GetCustomerId() != "" {
		if f.CustomerID, err = parseID("customer_id", req.GetCustomerId()); err != nil {
			return nil, err
		}
	}
	if req.GetState() != customersv1.ChangeState_CHANGE_STATE_UNSPECIFIED {
		if f.State = changeStateName(req.GetState()); f.State == "" {
			return nil, invalid("state", "a change state")
		}
	}
	cs, err := s.changes.ListChanges(ctx, id, f)
	if err != nil {
		return nil, s.storeError("list changes", err)
	}
	resp := &customersv1.ListCustomerChangesResponse{}
	for _, c := range cs {
		resp.Changes = append(resp.Changes, toCustomerChange(c))
	}
	return resp, nil
}

func changeStateName(s customersv1.ChangeState) string {
	switch s {
	case customersv1.ChangeState_CHANGE_STATE_PENDING:
		return store.ChangePending
	case customersv1.ChangeState_CHANGE_STATE_APPROVED:
		return store.ChangeApproved
	case customersv1.ChangeState_CHANGE_STATE_REJECTED:
		return store.ChangeRejected
	case customersv1.ChangeState_CHANGE_STATE_EXPIRED:
		return store.ChangeExpired
	}
	return ""
}

func changeStateProto(s string) customersv1.ChangeState {
	switch s {
	case store.ChangePending:
		return customersv1.ChangeState_CHANGE_STATE_PENDING
	case store.ChangeApproved:
		return customersv1.ChangeState_CHANGE_STATE_APPROVED
	case store.ChangeRejected:
		return customersv1.ChangeState_CHANGE_STATE_REJECTED
	case store.ChangeExpired:
		return customersv1.ChangeState_CHANGE_STATE_EXPIRED
	}
	return customersv1.ChangeState_CHANGE_STATE_UNSPECIFIED
}

func changeKindProto(k string) customersv1.ChangeKind {
	switch k {
	case store.KindLimitOverride:
		return customersv1.ChangeKind_CHANGE_KIND_LIMIT_OVERRIDE
	case store.KindTierChange:
		return customersv1.ChangeKind_CHANGE_KIND_TIER_CHANGE
	case store.KindFreezeLift:
		return customersv1.ChangeKind_CHANGE_KIND_FREEZE_LIFT
	case store.KindEDDClear:
		return customersv1.ChangeKind_CHANGE_KIND_EDD_CLEAR
	case store.KindContactChange:
		return customersv1.ChangeKind_CHANGE_KIND_CONTACT_CHANGE
	}
	return customersv1.ChangeKind_CHANGE_KIND_UNSPECIFIED
}

// toCustomerChange is a change request as staff see it: contact details
// masked as in Customer.
func toCustomerChange(c store.Change) *customersv1.CustomerChange {
	out := &customersv1.CustomerChange{
		Id: c.ID.String(), CustomerId: c.CustomerID.String(), Kind: changeKindProto(c.Kind), State: changeStateProto(c.State),
		ReasonCode: c.ReasonCode, RequestedBy: c.RequestedBy, RequestedAt: timestamppb.New(c.RequestedAt),
		ExpiresAt: timestamppb.New(c.ExpiresAt), DecidedBy: c.DecidedBy, DecisionReason: c.DecisionReason,
		LedgerChangeRequested: c.LedgerChangeID != uuid.Nil,
	}
	if !c.DecidedAt.IsZero() {
		out.DecidedAt = timestamppb.New(c.DecidedAt)
	}
	switch c.Kind {
	case store.KindLimitOverride:
		lo := &customersv1.LimitOverride{Kind: limitKind(c.LimitKind), Currency: c.LimitCurrency, Remove: c.LimitAmount == nil}
		if c.LimitAmount != nil {
			lo.AmountMinor = *c.LimitAmount
		}
		out.Change = &customersv1.CustomerChange_LimitOverride{LimitOverride: lo}
	case store.KindTierChange:
		out.Change = &customersv1.CustomerChange_TierChange{TierChange: &customersv1.TierChange{NewTier: c.NewTier}}
	case store.KindFreezeLift:
		out.Change = &customersv1.CustomerChange_FreezeLift{FreezeLift: &customersv1.FreezeLift{}}
		out.ScreeningCaseId = c.CaseID.String()
	case store.KindEDDClear:
		out.Change = &customersv1.CustomerChange_EddClear{EddClear: &customersv1.EddClear{}}
	case store.KindContactChange:
		cc := &customersv1.ContactChange{}
		if c.NewMobile != "" {
			cc.Mobile = maskMobile(c.NewMobile)
		}
		if c.NewEmail != "" {
			cc.Email = maskEmail(c.NewEmail)
		}
		out.Change = &customersv1.CustomerChange_ContactChange{ContactChange: cc}
	}
	return out
}
