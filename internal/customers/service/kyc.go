package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// The account every verified customer gets (design note, "Onboarding and
// KYC"): one AED current account.
const (
	AccountCurrency = "AED"
	AccountProduct  = "current"
	// VerifiedTier is the tier KYC verification gives. Premium needs
	// enhanced due diligence, which nothing automatic grants.
	VerifiedTier = "standard"
)

// maxDocumentYears bounds how far ahead a document may expire.
const maxDocumentYears = 20

// dubai is UAE time. The UAE has no daylight saving, so a fixed zone is
// exact and needs no tz database.
var dubai = time.FixedZone("Asia/Dubai", 4*60*60)

// KycStore is the part of *store.Store the KYC, account and limits RPCs use.
type KycStore interface {
	InsertKyc(ctx context.Context, id db.Identity, p store.NewKyc) (store.KycRecord, error)
	KycByIdempotencyKey(ctx context.Context, id db.Identity, key string) (store.KycRecord, error)
	LatestKyc(ctx context.Context, id db.Identity, customerID uuid.UUID) (store.KycRecord, error)
	Decide(ctx context.Context, id db.Identity, d store.Decision) (store.Decided, error)
	ListExpiredKyc(ctx context.Context, id db.Identity, now time.Time, limit int32) ([]store.ExpiredKyc, error)
	ExpireKyc(ctx context.Context, id db.Identity, recordID uuid.UUID) (bool, error)
	ListUnlinked(ctx context.Context, id db.Identity, currency, product string, limit int32) ([]store.Unlinked, error)
	NextAccountNumber(ctx context.Context, id db.Identity) (int64, error)
	LinkAccount(ctx context.Context, id db.Identity, a store.NewAccount) (bool, error)
	Accounts(ctx context.Context, id db.Identity, customerID uuid.UUID) ([]store.Account, error)
	TierLimits(ctx context.Context, id db.Identity, tier string) ([]store.TierLimit, error)
}

var _ KycStore = (*store.Store)(nil)

// Ledger is the customers service's view of the ledger. Opening an account
// is idempotent per customer and currency: a repeat returns the same
// account. The rest is sanctions screening (docs/design/customers.md):
// Restrict blocks or freezes at once, RequestUnblock asks to lift a block
// and ApproveChange is the second person's approval of that.
type Ledger interface {
	OpenCustomerAccount(ctx context.Context, customerID uuid.UUID, currency, product string) (uuid.UUID, error)
	Status(ctx context.Context, accountID uuid.UUID) (ledgerclient.AccountStatus, error)
	Restrict(ctx context.Context, accountID uuid.UUID, to ledgerclient.AccountStatus, actor string) error
	RequestUnblock(ctx context.Context, accountID uuid.UUID, actor string) (uuid.UUID, error)
	ApproveChange(ctx context.Context, changeID uuid.UUID, actor string) error
}

var _ Ledger = (*ledgerclient.Client)(nil)

// System actors for the steps the service takes itself.
const (
	actorVerifier = "system:kyc-verifier"
	actorOnboard  = "system:kyc-onboarding"
	actorExpiry   = "system:kyc-expiry"
)

func (s *Service) system(actor string) db.Identity {
	return db.Identity{Service: s.sysSvc, Actor: actor}
}

// today is the current date in the UAE, as UTC midnight.
func (s *Service) today() time.Time {
	n := s.now().In(dubai)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

// SubmitKyc implements customersv1.CustomerServiceServer. See the proto for
// the contract and docs/design/customers.md ("Verification, step by step")
// for the order of steps and what a crash between them leaves behind.
func (s *Service) SubmitKyc(ctx context.Context, req *customersv1.SubmitKycRequest) (*customersv1.SubmitKycResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := onboardingActor(id); err != nil {
		return nil, err
	}
	if !idempotencyKeyPattern.MatchString(req.GetIdempotencyKey()) {
		return nil, invalid("idempotency_key", "1 to 128 of A-Z a-z 0-9 _ . : -")
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	// Before the idempotency lookup: a replay must not reach another
	// customer's record either.
	if err := s.ownCustomer(ctx, id, cid); err != nil {
		return nil, err
	}
	if req.GetMethod() != customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK {
		return nil, invalid("method", "must be KYC_METHOD_EMIRATES_ID_MOCK")
	}
	docDate, err := toDate(req.GetDocumentExpiresOn())
	if err != nil {
		return nil, invalid("document_expires_on", "a valid date")
	}
	if docDate.Year() < 1900 || docDate.After(s.today().AddDate(maxDocumentYears, 0, 0)) {
		return nil, invalid("document_expires_on", fmt.Sprintf("must be within %d years", maxDocumentYears))
	}
	hash := kycRequestHash(cid, docDate)

	// A replay is answered from the stored record, and finishes whatever the
	// first attempt left undone.
	rec, err := s.kyc.KycByIdempotencyKey(ctx, id, req.GetIdempotencyKey())
	switch {
	case err == nil:
		return s.replayKyc(ctx, rec, hash)
	case !errors.Is(err, store.ErrNotFound):
		return nil, s.storeError("kyc idempotency lookup", err)
	}

	c, err := s.store.GetCustomer(ctx, id, cid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, customerNotFound()
	}
	if err != nil {
		return nil, s.storeError("get customer", err)
	}
	if c.Status == "closed" {
		return nil, customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_STATUS_TRANSITION_NOT_ALLOWED,
			"customer is closed")
	}
	// A customer never screened (creation crashed before it) is screened
	// now, before any KYC record exists: a match suspends them, and the
	// verification below will not activate a suspended customer.
	if _, err := s.ensureScreened(ctx, id, c); err != nil {
		return nil, err
	}

	recID, err := s.newID()
	if err != nil {
		return nil, s.internal("generate id", err)
	}
	rec, err = s.kyc.InsertKyc(ctx, id, store.NewKyc{ID: recID, CustomerID: cid, DocumentExpiresOn: docDate,
		IdempotencyKey: req.GetIdempotencyKey(), RequestHash: hash})
	if errors.Is(err, store.ErrIdempotencyKeyExists) {
		// A concurrent request with this key won the race: answer as a replay.
		if rec, err = s.kyc.KycByIdempotencyKey(ctx, id, req.GetIdempotencyKey()); err != nil {
			return nil, s.storeError("kyc idempotency lookup", err)
		}
		return s.replayKyc(ctx, rec, hash)
	}
	if err != nil {
		return nil, s.storeError("insert kyc", err)
	}
	s.log.InfoContext(ctx, "kyc submitted", "customer_id", cid.String(), "kyc_record_id", rec.ID.String(), "caller", id.Service)
	return s.progress(ctx, rec, false)
}

func (s *Service) replayKyc(ctx context.Context, rec store.KycRecord, hash []byte) (*customersv1.SubmitKycResponse, error) {
	if !hmac.Equal(hash, rec.RequestHash) {
		return nil, customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
			"idempotency key was used for a different request")
	}
	return s.progress(ctx, rec, true)
}

// kycRequestHash tells a replay from a reused key: SHA-256 over the fields
// that make up the request. None is personal data.
func kycRequestHash(customerID uuid.UUID, docDate time.Time) []byte {
	sum := sha256.Sum256([]byte("kyc-submit-v1|" + customerID.String() + "|" + store.MethodEmiratesIDMock + "|" + docDate.Format("2006-01-02")))
	return sum[:]
}

// progress takes a record as far as it can go: decide it if pending, then,
// if verified and the customer is active, make sure the ledger account is
// open and linked. Every step is safe to repeat, which is what makes a
// retry (or the reconciler) the recovery for a crash anywhere in here.
func (s *Service) progress(ctx context.Context, rec store.KycRecord, replayed bool) (*customersv1.SubmitKycResponse, error) {
	if rec.State == "pending" {
		res, err := s.verifier.Verify(ctx, IDCheck{RecordID: rec.ID, CustomerID: rec.CustomerID,
			DocumentExpiresOn: rec.DocumentExpiresOn, Today: s.today()})
		if err != nil {
			s.log.ErrorContext(ctx, "id verifier failed", "kyc_record_id", rec.ID.String(), "error", err.Error())
			return nil, customerserr.New(codes.Unavailable, customersv1.ErrorReason_ERROR_REASON_ID_VERIFIER_UNAVAILABLE,
				"ID check unavailable; retry with the same idempotency key")
		}
		d := store.Decision{RecordID: rec.ID, Verified: res.Verified, RejectionReason: res.RejectionReason,
			DecidedBy: actorVerifier, Tier: VerifiedTier}
		if res.Verified {
			d.ExpiresAt = documentLapse(rec.DocumentExpiresOn)
		} else if !reasonPattern.MatchString(res.RejectionReason) {
			s.log.Error("id verifier returned an invalid rejection reason code", "kyc_record_id", rec.ID.String())
			return nil, errInternal()
		}
		decided, err := s.kyc.Decide(ctx, s.system(actorVerifier), d)
		if err != nil {
			return nil, s.storeError("decide kyc", err)
		}
		rec = decided.Record
		s.log.InfoContext(ctx, "kyc decided", "customer_id", rec.CustomerID.String(),
			"kyc_record_id", rec.ID.String(), "state", rec.State)
	}
	var accounts []store.Account
	if rec.State == "verified" {
		var err error
		if accounts, err = s.ensureAccount(ctx, rec.CustomerID); err != nil {
			return nil, err
		}
	}
	return &customersv1.SubmitKycResponse{Record: toKycRecord(rec), Replayed: replayed, Accounts: toAccounts(accounts)}, nil
}

// documentLapse is when a verified record lapses: the end of the document's
// expiry date in UAE time.
func documentLapse(docDate time.Time) time.Time {
	return time.Date(docDate.Year(), docDate.Month(), docDate.Day()+1, 0, 0, 0, 0, dubai)
}

// ensureAccount opens the customer's ledger account and links it, unless
// they have no account to open (not active) or it is already linked. The
// order is the recovery design:
//
//  1. the verified record and the active customer are already committed,
//     which is the durable intent to open the account;
//  2. the ledger call is idempotent by account code (derived from the
//     customer id), so repeating it returns the same account;
//  3. the link is written last, and is a no-op if one exists.
//
// A crash after 2 and before 3 leaves an account nobody links to; the next
// call returns the same account from step 2 and links it.
func (s *Service) ensureAccount(ctx context.Context, customerID uuid.UUID) ([]store.Account, error) {
	sys := s.system(actorOnboard)
	c, err := s.store.GetCustomer(ctx, sys, customerID)
	if err != nil {
		return nil, s.storeError("get customer", err)
	}
	have, err := s.kyc.Accounts(ctx, sys, customerID)
	if err != nil {
		return nil, s.storeError("list accounts", err)
	}
	if c.Status != "active" {
		// Suspended by a screening result: no account until it is cleared.
		return have, nil
	}
	for _, a := range have {
		if a.Currency == AccountCurrency && a.ProductCode == AccountProduct {
			return have, nil
		}
	}
	ledgerID, err := s.ledger.OpenCustomerAccount(ctx, customerID, AccountCurrency, AccountProduct)
	if err != nil {
		s.log.ErrorContext(ctx, "open ledger account failed", "customer_id", customerID.String(), "error", err.Error())
		if code := status.Code(err); code == codes.Unavailable || code == codes.DeadlineExceeded || code == codes.Canceled {
			return nil, customerserr.New(codes.Unavailable, customersv1.ErrorReason_ERROR_REASON_LEDGER_UNAVAILABLE,
				"ledger unavailable; retry with the same idempotency key")
		}
		return nil, errInternal()
	}
	n, err := s.kyc.NextAccountNumber(ctx, sys)
	if err != nil {
		return nil, s.storeError("next account number", err)
	}
	ib, err := iban.New("AE", iban.MizanBankCode, fmt.Sprintf("%016d", n))
	if err != nil {
		return nil, s.internal("build iban", err)
	}
	if _, err := s.kyc.LinkAccount(ctx, sys, store.NewAccount{LedgerAccountID: ledgerID, CustomerID: customerID,
		IBAN: ib.Electronic(), Currency: AccountCurrency, ProductCode: AccountProduct}); err != nil {
		return nil, s.storeError("link account", err)
	}
	out, err := s.kyc.Accounts(ctx, sys, customerID)
	if err != nil {
		return nil, s.storeError("list accounts", err)
	}
	s.log.InfoContext(ctx, "customer account linked", "customer_id", customerID.String(), "ledger_account_id", ledgerID.String())
	return out, nil
}

// GetKycStatus implements customersv1.CustomerServiceServer.
func (s *Service) GetKycStatus(ctx context.Context, req *customersv1.GetKycStatusRequest) (*customersv1.GetKycStatusResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := onboardingActor(id); err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	if err := s.ownCustomer(ctx, id, cid); err != nil {
		return nil, err
	}
	c, err := s.store.GetCustomer(ctx, id, cid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, customerNotFound()
	}
	if err != nil {
		return nil, s.storeError("get customer", err)
	}
	resp := &customersv1.GetKycStatusResponse{State: customersv1.KycState_KYC_STATE_NOT_SUBMITTED,
		CustomerStatus: customerStatus(string(c.Status))}
	rec, err := s.kyc.LatestKyc(ctx, id, cid)
	switch {
	case err == nil:
		// A verified record past its expiry is answered as expired, before the
		// expiry job stores it: payments refuses money movement on this
		// answer, as the originator read does on the same date.
		rec.State = rec.EffectiveState(s.now())
		resp.State, resp.Latest = kycState(rec.State), toKycRecord(rec)
	case !errors.Is(err, store.ErrNotFound):
		return nil, s.storeError("latest kyc", err)
	}
	accounts, err := s.kyc.Accounts(ctx, id, cid)
	if err != nil {
		return nil, s.storeError("list accounts", err)
	}
	resp.Accounts = toAccounts(accounts)
	return resp, nil
}

// GetCustomerLimits implements customersv1.CustomerServiceServer: the limits
// of the customer's tier, each replaced by the customer's override where an
// approved change request set one. They apply whatever the customer's status; whether
// a suspended customer may pay at all is the caller's check
// (GetKycStatus.customer_status).
func (s *Service) GetCustomerLimits(ctx context.Context, req *customersv1.GetCustomerLimitsRequest) (*customersv1.GetCustomerLimitsResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := onboardingActor(id); err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	if err := s.ownCustomer(ctx, id, cid); err != nil {
		return nil, err
	}
	c, err := s.store.GetCustomer(ctx, id, cid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, customerNotFound()
	}
	if err != nil {
		return nil, s.storeError("get customer", err)
	}
	ls, err := s.changes.CustomerLimits(ctx, id, cid, c.Tier)
	if err != nil {
		return nil, s.storeError("customer limits", err)
	}
	resp := &customersv1.GetCustomerLimitsResponse{Tier: c.Tier}
	for _, l := range ls {
		resp.Limits = append(resp.Limits, &customersv1.Limit{Kind: limitKind(l.Kind), Currency: l.Currency, AmountMinor: l.AmountMinor,
			Overridden: l.Overridden, TierAmountMinor: l.TierAmount})
	}
	return resp, nil
}

func limitKind(k string) customersv1.LimitKind {
	switch k {
	case "single_payment":
		return customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT
	case "daily_outflow":
		return customersv1.LimitKind_LIMIT_KIND_DAILY_OUTFLOW
	case "monthly_outflow":
		return customersv1.LimitKind_LIMIT_KIND_MONTHLY_OUTFLOW
	case "max_balance":
		return customersv1.LimitKind_LIMIT_KIND_MAX_BALANCE
	}
	return customersv1.LimitKind_LIMIT_KIND_UNSPECIFIED
}

func toKycRecord(r store.KycRecord) *customersv1.KycRecord {
	out := &customersv1.KycRecord{
		Id: r.ID.String(), CustomerId: r.CustomerID.String(),
		Method: customersv1.KycMethod_KYC_METHOD_EMIRATES_ID_MOCK, State: kycState(r.State),
		SubmittedAt: timestamppb.New(r.SubmittedAt), RejectionReason: r.RejectionReason,
	}
	if !r.DocumentExpiresOn.IsZero() {
		y, m, d := r.DocumentExpiresOn.Date()
		out.DocumentExpiresOn = &date.Date{Year: int32(y), Month: int32(m), Day: int32(d)} //nolint:gosec // calendar fields
	}
	if !r.DecidedAt.IsZero() {
		out.DecidedAt = timestamppb.New(r.DecidedAt)
	}
	if !r.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(r.ExpiresAt)
	}
	return out
}

func toAccounts(as []store.Account) []*customersv1.CustomerAccount {
	var out []*customersv1.CustomerAccount
	for _, a := range as {
		masked := ""
		if ib, err := iban.Parse(a.IBAN); err == nil {
			masked = ib.Masked()
		}
		out = append(out, &customersv1.CustomerAccount{LedgerAccountId: a.LedgerAccountID.String(),
			IbanMasked: masked, Currency: a.Currency, ProductCode: a.ProductCode})
	}
	return out
}
