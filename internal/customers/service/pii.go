package service

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
)

// RevealCustomerPii's daily allowance per person (docs/design/customers.md,
// "PII protection"). Fifty full records a day is several times what a KYC or
// sanctions reviewer needs; the cap is there to stop a bulk export through
// the console, not to ration real work.
const (
	DefaultRevealDailyCap = 50
	MaxRevealDailyCap     = 1000
)

// caseRefPattern is the shape of a reveal's case or ticket reference.
var caseRefPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// revealPurposes maps the contract's purposes to the codes the audit log
// records.
var revealPurposes = map[customersv1.RevealPurpose]string{
	customersv1.RevealPurpose_REVEAL_PURPOSE_KYC_REVIEW:         "kyc_review",
	customersv1.RevealPurpose_REVEAL_PURPOSE_SANCTIONS_REVIEW:   "sanctions_review",
	customersv1.RevealPurpose_REVEAL_PURPOSE_CUSTOMER_SUPPORT:   "customer_support",
	customersv1.RevealPurpose_REVEAL_PURPOSE_REGULATORY_REQUEST: "regulatory_request",
}

// actorRetention is the job that anonymises closed customers' contacts.
const actorRetention = "system:retention"

// RevealCustomerPii implements customersv1.CustomerServiceServer: a person's
// audited, capped read of one customer's full personal data. The audit row
// (purpose, case reference, actor) commits before the Emirates ID is
// decrypted, so every reveal is on record even if the reply never arrives.
func (s *Service) RevealCustomerPii(ctx context.Context, req *customersv1.RevealCustomerPiiRequest) (*customersv1.RevealCustomerPiiResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	purpose, ok := revealPurposes[req.GetPurpose()]
	if !ok {
		return nil, invalid("purpose", "a REVEAL_PURPOSE value")
	}
	if !caseRefPattern.MatchString(req.GetCaseRef()) {
		return nil, invalid("case_ref", "1 to 64 of A-Z a-z 0-9 _ . : -")
	}
	n := s.now().In(dubai)
	since := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, dubai)

	row, left, err := s.pii.RevealCustomer(ctx, id, store.Reveal{CustomerID: cid, Purpose: purpose, CaseRef: req.GetCaseRef(),
		Since: since, Cap: s.revealCap})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, customerNotFound()
	case errors.Is(err, store.ErrRevealCapReached):
		s.log.WarnContext(ctx, "pii reveal refused: daily allowance used", "customer_id", cid.String(), "actor", id.Actor)
		return nil, customerserr.New(codes.ResourceExhausted, customersv1.ErrorReason_ERROR_REASON_PII_REVEAL_LIMIT_REACHED,
			"today's allowance of personal data reveals is used")
	case err != nil:
		return nil, s.storeError("reveal customer", err)
	}
	plain, err := s.sealer.Open(ctx, emiratesIDContext(cid), row.EmiratesIDEnvelope)
	if err != nil {
		return nil, s.keyError("open", err)
	}
	eid := string(plain)
	if len(eid) == 15 {
		eid = eid[:3] + "-" + eid[3:7] + "-" + eid[7:14] + "-" + eid[14:]
	}
	s.log.InfoContext(ctx, "customer pii revealed", "customer_id", cid.String(), "actor", id.Actor,
		"purpose", purpose, "case_ref", req.GetCaseRef())
	y, m, d := row.DateOfBirth.Date()
	return &customersv1.RevealCustomerPiiResponse{
		Pii: &customersv1.CustomerPii{
			CustomerId:        cid.String(),
			FullName:          row.FullName,
			DateOfBirth:       &date.Date{Year: int32(y), Month: int32(m), Day: int32(d)}, //nolint:gosec // calendar fields
			Nationality:       row.Nationality,
			Mobile:            row.Mobile,
			Email:             row.Email,
			EmiratesId:        eid,
			ContactAnonymised: row.ContactAnonymisedAt.Valid,
		},
		RevealsRemainingToday: int32(left), //nolint:gosec // at most MaxRevealDailyCap
	}, nil
}

// AnonymiseClosedCustomer replaces a closed customer's mobile and email
// with placeholders, as the retention job (system:retention), with an audit
// row. It is for a retention job to call; no RPC exposes it. A customer who
// is not closed is refused (CHANGE_NOT_ALLOWED); repeating it is a no-op.
// Name, date of birth, nationality and the Emirates ID are kept: they are
// the KYC record, held for five years after the relationship ends
// (docs/design/customers.md, "Retention").
func (s *Service) AnonymiseClosedCustomer(ctx context.Context, customerID uuid.UUID) error {
	err := s.pii.AnonymiseContact(ctx, s.system(actorRetention), customerID)
	if errors.Is(err, store.ErrNotFound) {
		return customerNotFound()
	}
	if err != nil {
		return s.storeError("anonymise contact", err)
	}
	s.log.InfoContext(ctx, "customer contact anonymised", "customer_id", customerID.String())
	return nil
}
