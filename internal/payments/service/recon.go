package service

import (
	"context"
	"encoding/base64"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
)

// Bounds of ListPaymentsForReconciliation.
const (
	MaxReconKeys        = 500
	defaultReconPage    = 200
	MaxReconPageSize    = 500
	reconPageTokenBytes = 16
)

// ListPaymentsForReconciliation implements paymentsv1.PaymentServiceServer:
// reconciliation's read of payments (docs/design/reconciliation.md). The
// policy lets only recon call it; the handler checks again, so a policy
// mistake cannot open a cross-customer read to anyone else.
func (s *Service) ListPaymentsForReconciliation(ctx context.Context, req *paymentsv1.ListPaymentsForReconciliationRequest) (*paymentsv1.ListPaymentsForReconciliationResponse, error) {
	who, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if who.Service != Recon {
		return nil, paymentserr.WithMetadata(codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
			"only reconciliation may list payments for reconciliation", map[string]string{"service": who.Service})
	}
	if len(req.GetUetrs()) > MaxReconKeys {
		return nil, invalid("uetrs", "at most 500")
	}
	if len(req.GetPaymentIds()) > MaxReconKeys {
		return nil, invalid("payment_ids", "at most 500")
	}
	size := req.GetPageSize()
	switch {
	case size < 0 || size > MaxReconPageSize:
		return nil, invalid("page_size", "must be 0 to 500")
	case size == 0:
		size = defaultReconPage
	}
	after, err := decodeReconPageToken(req.GetPageToken())
	if err != nil {
		return nil, err
	}
	// A ledger external_ref that is not a uuid cannot name a payment; it is
	// skipped, not refused, so one odd posting does not stop a day's match.
	ids := make([]uuid.UUID, 0, len(req.GetPaymentIds()))
	for _, v := range req.GetPaymentIds() {
		if u, err := uuid.Parse(v); err == nil {
			ids = append(ids, u)
		}
	}
	ps, err := s.store.ListPaymentsForReconciliation(ctx, who.Identity, req.GetUetrs(), ids, after, size+1)
	if err != nil {
		return nil, s.internal(ctx, "list payments for reconciliation", err)
	}
	resp := &paymentsv1.ListPaymentsForReconciliationResponse{}
	if len(ps) > int(size) {
		ps = ps[:size]
		last := ps[len(ps)-1].ID
		resp.NextPageToken = base64.RawURLEncoding.EncodeToString(last[:])
	}
	for _, p := range ps {
		resp.Payments = append(resp.Payments, toReconPayment(p))
	}
	return resp, nil
}

// The page token is opaque to clients: base64url of the last id returned.
func decodeReconPageToken(tok string) (uuid.UUID, error) {
	if tok == "" {
		return uuid.Nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || len(b) != reconPageTokenBytes {
		return uuid.Nil, invalid("page_token", "is not a token from a previous response")
	}
	u, err := uuid.FromBytes(b)
	if err != nil || u == uuid.Nil {
		return uuid.Nil, invalid("page_token", "is not a token from a previous response")
	}
	return u, nil
}

func toReconPayment(p store.ReconPayment) *paymentsv1.ReconPayment {
	out := &paymentsv1.ReconPayment{
		Id:                          p.ID.String(),
		Kind:                        paymentKind(p.Kind),
		State:                       paymentState(p.State),
		AmountMinor:                 p.AmountMinor,
		Currency:                    p.Currency,
		Uetr:                        p.Uetr.String,
		EndToEndId:                  p.EndToEndID.String,
		OriginalPaymentId:           uuidString(p.OriginalPaymentID),
		LedgerHoldId:                uuidString(p.LedgerHoldID),
		LedgerTransactionId:         uuidString(p.LedgerTxnID),
		LedgerVoidId:                uuidString(p.LedgerVoidID),
		LedgerSuspenseTransactionId: uuidString(p.LedgerSuspenseTxnID),
		CreatedAt:                   timestamp(p.CreatedAt),
		SettledAt:                   timestamp(p.SettledAt),
	}
	return out
}

func timestamp(t pgtype.Timestamptz) *timestamppb.Timestamp {
	if !t.Valid {
		return nil
	}
	return timestamppb.New(t.Time)
}
