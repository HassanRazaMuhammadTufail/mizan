// Package service is the customers service's gRPC API
// (proto/mizan/customers/v1, docs/design/customers.md). Every RPC in the
// contract works end to end. A customer actor may act only on the customer
// bound to their identity subject (scope.go).
//
// Personal data is handled here and in the store only. It is never logged,
// never put in an error message or audit detail, and leaves the service
// masked except through RevealCustomerPii (audited). The Emirates ID number
// is encrypted (envelope) before it reaches the store and indexed with a
// keyed HMAC (blind index) for duplicate checks.
package service

import (
	"context"
	"crypto/hmac"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// Store is the part of *store.Store the service uses.
type Store interface {
	IndexVersionsInUse(ctx context.Context, id db.Identity) ([]int32, error)
	CustomerIDByIdempotencyKey(ctx context.Context, id db.Identity, key string) (uuid.UUID, error)
	CreateCustomer(ctx context.Context, id db.Identity, p store.NewCustomer, dupIndexes []envelope.Index) (store.Created, error)
	GetCustomer(ctx context.Context, id db.Identity, customerID uuid.UUID) (store.Customer, error)
	CustomerIDBySubject(ctx context.Context, id db.Identity, subject string) (uuid.UUID, error)
}

// PiiStore is the part of *store.Store that reveals and anonymises personal
// data (P2.8).
type PiiStore interface {
	RevealCustomer(ctx context.Context, id db.Identity, r store.Reveal) (store.CustomerPii, int, error)
	AnonymiseContact(ctx context.Context, id db.Identity, customerID uuid.UUID) error
	// PaymentOriginator reads a payment's originator and audits the read
	// (issue #128).
	PaymentOriginator(ctx context.Context, id db.Identity, r store.OriginatorRead) (store.Originator, error)
	// AuditOriginatorRefusal records a refusal decided before any read.
	AuditOriginatorRefusal(ctx context.Context, id db.Identity, r store.OriginatorRead, outcome string) error
	// ResolveAccount finds the account with an IBAN and audits the read.
	ResolveAccount(ctx context.Context, id db.Identity, iban string) (store.ResolvedAccount, error)
}

var _ PiiStore = (*store.Store)(nil)

var _ Store = (*store.Store)(nil)

// Sealer encrypts and decrypts personal data; *envelope.Cipher implements it.
type Sealer interface {
	Seal(ctx context.Context, c envelope.Context, plaintext []byte) ([]byte, error)
	Open(ctx context.Context, c envelope.Context, env []byte) ([]byte, error)
}

var _ Sealer = (*envelope.Cipher)(nil)

// emiratesIDContext binds a customer's Emirates ID envelope to its row.
func emiratesIDContext(customerID uuid.UUID) envelope.Context {
	return envelope.Context{Table: "customers.customers", Column: "emirates_id_envelope", RecordID: customerID.String()}
}

// Service implements customersv1.CustomerServiceServer.
type Service struct {
	customersv1.UnimplementedCustomerServiceServer

	store    Store
	kyc      KycStore
	screen   ScreeningStore
	changes  ChangeStore
	pii      PiiStore
	lists    *Lists
	ledger   Ledger
	verifier IDVerifier
	sysSvc   string
	sealer   Sealer
	hasher   envelope.Hasher
	identity IdentityFromContext
	log      *slog.Logger
	now      func() time.Time
	newID    func() (uuid.UUID, error)

	changeTTL time.Duration
	revealCap int

	originatorMetrics *OriginatorMetrics
	accountMetrics    *AccountResolutionMetrics
}

// Deps are what New needs.
type Deps struct {
	Store Store
	Kyc   KycStore // KYC, accounts and limits; *store.Store
	// Screening records screening results and decisions; *store.Store.
	Screening ScreeningStore
	// Changes records maker-checker change requests; *store.Store.
	Changes ChangeStore
	// Pii reveals (audited, capped) and anonymises personal data;
	// *store.Store.
	Pii PiiStore
	// RevealDailyCap is how many RevealCustomerPii calls one person may make
	// per day (Asia/Dubai). Default DefaultRevealDailyCap; 1 to MaxRevealDailyCap.
	RevealDailyCap int
	// ChangeTTL is how long a change request waits for a checker before it
	// expires. Default DefaultChangeTTL; at most MaxChangeTTL.
	ChangeTTL time.Duration
	// Lists are the loaded sanctions and PEP lists (LoadLists). Required:
	// a customer service that cannot screen must not start.
	Lists    *Lists
	Ledger   Ledger     // opens customer accounts; *ledgerclient.Client
	Verifier IDVerifier // the ID document check; only a mock exists
	// SystemService is the service name recorded for steps the service
	// takes itself (the KYC decision, expiry, finishing an account
	// opening). Default "customers".
	SystemService string
	Sealer        Sealer          // encrypts Emirates ID numbers
	Hasher        envelope.Hasher // computes their blind index
	Identity      IdentityFromContext
	Logger        *slog.Logger
	// OriginatorMetrics counts GetPaymentOriginator outcomes. Default: a
	// new, unpublished set (cmd/customers publishes it).
	OriginatorMetrics *OriginatorMetrics
	// AccountResolutionMetrics counts ResolveAccount outcomes. Default: a
	// new, unpublished set (cmd/customers publishes it).
	AccountResolutionMetrics *AccountResolutionMetrics
}

// New returns the customers service.
func New(d Deps) (*Service, error) {
	if d.Store == nil || d.Kyc == nil || d.Screening == nil || d.Changes == nil || d.Pii == nil || d.Lists == nil || d.Ledger == nil || d.Verifier == nil ||
		d.Sealer == nil || d.Hasher == nil || d.Identity == nil {
		return nil, errors.New("customers service: store, kyc store, screening store, change store, pii store, lists, ledger, verifier, sealer, hasher and identity are required")
	}
	if d.RevealDailyCap == 0 {
		d.RevealDailyCap = DefaultRevealDailyCap
	}
	if d.RevealDailyCap < 1 || d.RevealDailyCap > MaxRevealDailyCap {
		return nil, errors.New("customers service: RevealDailyCap must be between 1 and 1000")
	}
	if d.ChangeTTL == 0 {
		d.ChangeTTL = DefaultChangeTTL
	}
	if d.ChangeTTL < time.Second || d.ChangeTTL > MaxChangeTTL {
		return nil, errors.New("customers service: ChangeTTL must be between 1s and 30 days")
	}
	if d.SystemService == "" {
		d.SystemService = "customers"
	}
	if !servicePattern.MatchString(d.SystemService) {
		return nil, errors.New("customers service: SystemService is not a valid service name")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.OriginatorMetrics == nil {
		d.OriginatorMetrics = NewOriginatorMetrics()
	}
	if d.AccountResolutionMetrics == nil {
		d.AccountResolutionMetrics = NewAccountResolutionMetrics()
	}
	return &Service{originatorMetrics: d.OriginatorMetrics, accountMetrics: d.AccountResolutionMetrics, store: d.Store, kyc: d.Kyc, screen: d.Screening, changes: d.Changes, pii: d.Pii, revealCap: d.RevealDailyCap, changeTTL: d.ChangeTTL, lists: d.Lists, ledger: d.Ledger, verifier: d.Verifier, sysSvc: d.SystemService,
		sealer: d.Sealer, hasher: d.Hasher, identity: d.Identity,
		log: d.Logger, now: time.Now, newID: uuid.NewV7}, nil
}

// CreateCustomer implements customersv1.CustomerServiceServer.
func (s *Service) CreateCustomer(ctx context.Context, req *customersv1.CreateCustomerRequest) (*customersv1.CreateCustomerResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := onboardingActor(id); err != nil {
		return nil, err
	}
	in, err := validateCreate(req, s.now())
	if err != nil {
		return nil, err
	}
	if err := validateScreenable(in.fullName); err != nil {
		return nil, err
	}

	// A replay is answered before anything is encrypted or written.
	if resp, done, err := s.replay(ctx, id, req, in.emiratesID); done {
		return resp, err
	}
	// A customer actor creates their own record, once: it is bound to their
	// identity subject (see scope.go).
	subject, isCustomer := customerSubject(id.Actor)
	if isCustomer {
		_, err := s.store.CustomerIDBySubject(ctx, id, subject)
		switch {
		case err == nil:
			return nil, alreadyOnboarded()
		case !errors.Is(err, store.ErrNotFound):
			return nil, s.storeError("customer by subject", err)
		}
	}

	latest, err := envelope.EmiratesIDIndex(ctx, s.hasher, in.emiratesID)
	if err != nil {
		return nil, s.keyError("blind index", err)
	}
	// While an index key rotation is being backfilled, the same number may
	// be indexed under an older version: check every version in use.
	versions, err := s.store.IndexVersionsInUse(ctx, id)
	if err != nil {
		return nil, s.storeError("index versions", err)
	}
	dup := []envelope.Index{latest}
	for _, v := range versions {
		if int(v) == latest.KeyVersion {
			continue
		}
		ix, err := envelope.EmiratesIDIndexAt(ctx, s.hasher, in.emiratesID, int(v))
		if err != nil {
			return nil, s.keyError("blind index", err)
		}
		dup = append(dup, ix)
	}

	hash, err := requestHash(req, latest.MAC)
	if err != nil {
		return nil, s.internal("request hash", err)
	}
	cid, err := s.newID()
	if err != nil {
		return nil, s.internal("generate id", err)
	}
	sealed, err := s.sealer.Seal(ctx, emiratesIDContext(cid), []byte(in.emiratesID))
	if err != nil {
		return nil, s.keyError("seal", err)
	}

	_, err = s.store.CreateCustomer(ctx, id, store.NewCustomer{
		ID:                     cid,
		FullName:               in.fullName,
		DateOfBirth:            in.dateOfBirth,
		Nationality:            in.nationality,
		Mobile:                 in.mobile,
		Email:                  in.email,
		EmiratesIDEnvelope:     sealed,
		EmiratesIDIndexVersion: int32(latest.KeyVersion), //nolint:gosec // transit key versions are small positive integers
		EmiratesIDIndexMac:     latest.MAC,
		CreateIdempotencyKey:   req.GetIdempotencyKey(),
		CreateRequestHash:      hash,
		IdentitySubject:        pgtype.Text{String: subject, Valid: isCustomer},
	}, dup)
	switch {
	case errors.Is(err, store.ErrIdempotencyKeyExists), errors.Is(err, store.ErrDuplicateEmiratesID), errors.Is(err, store.ErrSubjectBound):
		// A concurrent request with the same key may have won the race, and
		// then also holds this number: answer it as a replay if it is one.
		if resp, done, err := s.replay(ctx, id, req, in.emiratesID); done {
			return resp, err
		}
		if errors.Is(err, store.ErrIdempotencyKeyExists) {
			return nil, s.internal("idempotency key vanished", err)
		}
		if errors.Is(err, store.ErrSubjectBound) {
			return nil, alreadyOnboarded()
		}
		if isCustomer {
			// A customer is not told that the number is registered (#169):
			// staff see why in the log, which never carries the number.
			s.log.WarnContext(ctx, "onboarding refused", "cause", "duplicate_emirates_id", "actor", id.Actor, "caller", id.Service)
			return nil, cannotOnboard()
		}
		return nil, customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_DUPLICATE_EMIRATES_ID,
			"another customer has this Emirates ID number")
	case err != nil:
		return nil, s.storeError("create customer", err)
	}

	s.log.InfoContext(ctx, "customer created", "customer_id", cid.String(), "caller", id.Service)

	// Screen before answering. If this fails the customer exists, unscreened
	// and pending, and the caller's retry with the same key finishes it (the
	// replay path screens too, as does SubmitKyc and the sweep).
	c, err := s.store.GetCustomer(ctx, id, cid)
	if err != nil {
		return nil, s.storeError("read created customer", err)
	}
	if c, err = s.ensureScreened(ctx, id, c); err != nil {
		return nil, err
	}
	return &customersv1.CreateCustomerResponse{Customer: toCustomer(c, id.Service)}, nil
}

// replay looks for a customer the caller already created with this key.
// done is false when there is none. Otherwise the same request returns that
// customer, marked replayed, and a different one is IDEMPOTENCY_KEY_REUSED.
// The stored hash covers the Emirates ID number's blind index under the key
// version the customer was indexed with, so it is recomputed under that
// version.
func (s *Service) replay(ctx context.Context, id db.Identity, req *customersv1.CreateCustomerRequest, emiratesID string) (*customersv1.CreateCustomerResponse, bool, error) {
	cid, err := s.store.CustomerIDByIdempotencyKey(ctx, id, req.GetIdempotencyKey())
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, s.storeError("idempotency lookup", err)
	}
	c, err := s.store.GetCustomer(ctx, id, cid)
	if err != nil {
		return nil, true, s.storeError("read replayed customer", err)
	}
	// Keys are per calling service, so many customers' keys share one space
	// through onboarding. A customer actor replays only a customer bound to
	// their own subject; anyone else's is a reused key, and nothing about
	// that customer is returned or compared.
	if sub, ok := customerSubject(id.Actor); ok && (!c.IdentitySubject.Valid || c.IdentitySubject.String != sub) {
		return nil, true, customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
			"idempotency key was used for a different request")
	}
	ix, err := envelope.EmiratesIDIndexAt(ctx, s.hasher, emiratesID, int(c.EmiratesIDIndexVersion))
	if err != nil {
		return nil, true, s.keyError("blind index", err)
	}
	hash, err := requestHash(req, ix.MAC)
	if err != nil {
		return nil, true, s.internal("request hash", err)
	}
	if !hmac.Equal(hash, c.CreateRequestHash) {
		return nil, true, customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED,
			"idempotency key was used for a different request")
	}
	if c, err = s.ensureScreened(ctx, id, c); err != nil {
		return nil, true, err
	}
	return &customersv1.CreateCustomerResponse{Customer: toCustomer(c, id.Service), Replayed: true}, true, nil
}

// GetCustomer implements customersv1.CustomerServiceServer. Personal data
// comes back masked; this read is not audited (RevealCustomerPii is).
func (s *Service) GetCustomer(ctx context.Context, req *customersv1.GetCustomerRequest) (*customersv1.GetCustomerResponse, error) {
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
	return &customersv1.GetCustomerResponse{Customer: toCustomer(c, id.Service)}, nil
}

// toCustomer is the masked view of a customer for a caller. Screening status
// and the enhanced due diligence flag go to staff only: showing a customer-
// facing caller that someone is a potential sanctions match or a PEP would
// tip them off (ADR-007). Status is shown to everyone (a suspended customer
// is told "under review", not why).
func toCustomer(c store.Customer, caller string) *customersv1.Customer {
	out := &customersv1.Customer{
		Id:             c.ID.String(),
		Status:         customerStatus(string(c.Status)),
		Tier:           c.Tier,
		FullNameMasked: maskName(c.FullName),
		MobileMasked:   maskMobile(c.Mobile),
		EmailMasked:    maskEmail(c.Email),
		Nationality:    c.Nationality,
		KycState:       kycState(c.KycState),
		CreatedAt:      timestamppb.New(c.CreatedAt.Time),
		UpdatedAt:      timestamppb.New(c.UpdatedAt.Time),
	}
	if isStaff(caller) {
		out.ScreeningStatus = screeningStatus(string(c.ScreeningStatus))
		out.EnhancedDueDiligence = c.EnhancedDueDiligence
	}
	return out
}

func customerStatus(s string) customersv1.CustomerStatus {
	switch s {
	case "pending":
		return customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING
	case "active":
		return customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE
	case "suspended":
		return customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED
	case "closed":
		return customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED
	}
	return customersv1.CustomerStatus_CUSTOMER_STATUS_UNSPECIFIED
}

func screeningStatus(s string) customersv1.ScreeningStatus {
	switch s {
	case "not_screened":
		return customersv1.ScreeningStatus_SCREENING_STATUS_NOT_SCREENED
	case "clear":
		return customersv1.ScreeningStatus_SCREENING_STATUS_CLEAR
	case "potential_match":
		return customersv1.ScreeningStatus_SCREENING_STATUS_POTENTIAL_MATCH
	case "confirmed_match":
		return customersv1.ScreeningStatus_SCREENING_STATUS_CONFIRMED_MATCH
	}
	return customersv1.ScreeningStatus_SCREENING_STATUS_UNSPECIFIED
}

func kycState(s string) customersv1.KycState {
	switch s {
	case "":
		return customersv1.KycState_KYC_STATE_NOT_SUBMITTED
	case "pending":
		return customersv1.KycState_KYC_STATE_PENDING
	case "verified":
		return customersv1.KycState_KYC_STATE_VERIFIED
	case "rejected":
		return customersv1.KycState_KYC_STATE_REJECTED
	case "expired":
		return customersv1.KycState_KYC_STATE_EXPIRED
	}
	return customersv1.KycState_KYC_STATE_UNSPECIFIED
}

// ---------------------------------------------------------------------------
// Errors. Logged with what failed, never with request data.
// ---------------------------------------------------------------------------

func customerNotFound() error {
	return customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND, "no such customer")
}

func alreadyOnboarded() error {
	return customerserr.New(codes.AlreadyExists, customersv1.ErrorReason_ERROR_REASON_CUSTOMER_ALREADY_ONBOARDED,
		"this identity already has a customer record")
}

// cannotOnboard is a customer actor's refusal when onboarding cannot go
// ahead with the details given. It does not say why.
func cannotOnboard() error {
	return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_CANNOT_ONBOARD,
		"onboarding cannot be completed with these details; contact support")
}

func errInternal() error {
	return customerserr.New(codes.Internal, customersv1.ErrorReason_ERROR_REASON_INTERNAL, "internal error")
}

func (s *Service) internal(what string, err error) error {
	s.log.Error("internal error", "op", what, "error", err.Error())
	return errInternal()
}

// storeError passes on statuses the store already mapped and turns the
// rest into INTERNAL. Postgres errors are logged by SQLSTATE and constraint
// only: their messages and details can quote a row.
func (s *Service) storeError(what string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if pe, ok := db.AsPgError(err); ok {
		s.log.Error("store error", "op", what, "sqlstate", pe.Code, "constraint", pe.Constraint)
		return errInternal()
	}
	return s.internal(what, err)
}

// keyError is a failure of the key service (OpenBao) or of the envelope.
func (s *Service) keyError(what string, err error) error {
	if errors.Is(err, envelope.ErrEmiratesID) {
		return invalid("emirates_id", envelope.ErrEmiratesID.Error())
	}
	s.log.Error("key service error", "op", what, "error", err.Error())
	return customerserr.New(codes.Unavailable, customersv1.ErrorReason_ERROR_REASON_KEY_SERVICE_UNAVAILABLE,
		"key service unavailable; retry with the same idempotency key")
}
