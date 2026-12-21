package service

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/codes"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
)

// GetPaymentOriginator implements customersv1.CustomerServiceServer: the
// originator information of one outbound payment (FATF Recommendation 16;
// docs/design/customers.md, "Payment originator"). Payments only (policy).
// The read and its audit row (ids and the outcome) commit together before
// anything is returned, refusals included; the name and IBAN are never
// logged. A customer actor may only name their own customer, decided
// before anything about the named customer is read, and audited as a refusal.
// Each answer counts in OriginatorMetrics, disclosed or refused (issue #169).
func (s *Service) GetPaymentOriginator(ctx context.Context, req *customersv1.GetPaymentOriginatorRequest) (*customersv1.GetPaymentOriginatorResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID("customer_id", req.GetCustomerId())
	if err != nil {
		return nil, err
	}
	aid, err := parseID("ledger_account_id", req.GetLedgerAccountId())
	if err != nil {
		return nil, err
	}
	pid, err := parseID("payment_id", req.GetPaymentId())
	if err != nil {
		return nil, err
	}
	owned, err := s.ownsCustomer(ctx, id, cid)
	if err != nil {
		return nil, err
	}
	if !owned {
		// Audited like any other refusal (ids and the outcome only), and
		// answered exactly as for a customer that does not exist.
		if err := s.pii.AuditOriginatorRefusal(ctx, id, store.OriginatorRead{CustomerID: cid, AccountID: aid, PaymentID: pid, Now: s.now()}, store.OriginatorActorMismatch); err != nil {
			return nil, s.storeError("payment originator refusal", err)
		}
		s.log.WarnContext(ctx, "payment originator refused", "customer_id", cid.String(), "ledger_account_id", aid.String(),
			"payment_id", pid.String(), "cause", store.OriginatorActorMismatch)
		s.originatorMetrics.add(OriginatorReadRefused)
		return nil, customerNotFound()
	}
	o, err := s.pii.PaymentOriginator(ctx, id, store.OriginatorRead{CustomerID: cid, AccountID: aid, PaymentID: pid, Now: s.now()})
	if err != nil {
		return nil, s.storeError("payment originator", err)
	}
	if o.Outcome != store.OriginatorDisclosed {
		s.log.WarnContext(ctx, "payment originator refused", "customer_id", cid.String(), "ledger_account_id", aid.String(),
			"payment_id", pid.String(), "cause", o.Outcome)
		s.originatorMetrics.add(OriginatorReadRefused)
		return nil, originatorRefusal(o.Outcome)
	}
	s.log.InfoContext(ctx, "payment originator disclosed", "customer_id", cid.String(), "ledger_account_id", aid.String(),
		"payment_id", pid.String())
	s.originatorMetrics.add(OriginatorReadDisclosed)
	return &customersv1.GetPaymentOriginatorResponse{
		FullName:          o.FullName,
		Iban:              o.IBAN,
		CustomerReference: strings.ReplaceAll(cid.String(), "-", ""),
	}, nil
}

func originatorRefusal(outcome string) error {
	switch outcome {
	case store.OriginatorCustomerNotFound:
		return customerNotFound()
	case store.OriginatorAccountNotFound:
		return customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND,
			"no such account for this customer")
	case store.OriginatorKycNotVerified, store.OriginatorCustomerPending, store.OriginatorCustomerSuspended,
		store.OriginatorCustomerFrozen, store.OriginatorCustomerClosed:
		return customerserr.WithMetadata(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_ORIGINATOR_NOT_ALLOWED,
			"the customer may not originate a payment now: "+outcome, map[string]string{"cause": outcome})
	}
	return errors.New("customers service: unknown originator outcome " + outcome)
}
