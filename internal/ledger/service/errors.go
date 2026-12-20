package service

import (
	"context"
	"errors"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/store"
)

const reasonInvalidRequest = ledgerv1.ErrorReason_ERROR_REASON_INVALID_REQUEST

// dayClosingRetry is the delay suggested to callers while the day closes.
const dayClosingRetry = time.Second

// invalid is INVALID_ARGUMENT with reason INVALID_REQUEST. The ErrorInfo
// names the field in its metadata and a BadRequest detail describes it.
func invalid(field, desc string) error {
	st := status.New(codes.InvalidArgument, field+": "+desc)
	withDetails, err := st.WithDetails(
		&errdetails.ErrorInfo{
			Reason:   ledgererr.ReasonName(reasonInvalidRequest),
			Domain:   ledgererr.Domain,
			Metadata: map[string]string{"field": field},
		},
		&errdetails.BadRequest{FieldViolations: []*errdetails.BadRequest_FieldViolation{
			{Field: field, Description: desc},
		}},
	)
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func fail(code codes.Code, reason ledgerv1.ErrorReason, msg string) error {
	return ledgererr.New(code, reason, msg)
}

func errInternal() error {
	return fail(codes.Internal, ledgerv1.ErrorReason_ERROR_REASON_INTERNAL, "internal error")
}

// toStatus turns whatever a store call returned into the status the API
// promises. notFound is the answer for store.ErrNotFound, which means
// different things to different calls. Errors that are already statuses
// (ledgererr's mapping of database rules) pass through; anything else is
// logged and becomes INTERNAL without its text.
func (s *Service) toStatus(ctx context.Context, err error, notFound error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrNotFound) && notFound != nil {
		return notFound
	}
	if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return status.FromContextError(ctxErr).Err()
	}
	if st, ok := status.FromError(err); ok {
		if ledgererr.Reason(err) == ledgererr.ReasonName(ledgerv1.ErrorReason_ERROR_REASON_DAY_CLOSING) {
			return withRetry(st)
		}
		if st.Code() == codes.Internal {
			s.log.ErrorContext(ctx, "ledger invariant or database failure", "error", st.Message())
			return errInternal()
		}
		return err
	}
	s.log.ErrorContext(ctx, "unexpected error", "error", err.Error())
	return errInternal()
}

// withRetry adds a RetryInfo to a DAY_CLOSING status: nothing was written,
// so the caller retries with the same idempotency key.
func withRetry(st *status.Status) error {
	withDelay, err := st.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(dayClosingRetry)})
	if err != nil {
		return st.Err()
	}
	return withDelay.Err()
}

func isReason(err error, r ledgerv1.ErrorReason) bool {
	return ledgererr.Reason(err) == ledgererr.ReasonName(r)
}
