// Package paymentserr builds the gRPC statuses the payments API promises
// (proto/mizan/payments/v1): every error carries a google.rpc.ErrorInfo with
// domain "payments.mizan" and a paymentsv1.ErrorReason name as its reason,
// so callers branch on the reason and never on message text. Messages and
// metadata never carry IBANs, names or reference text.
package paymentserr

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
)

// Domain is the ErrorInfo domain on every error the payments service returns.
const Domain = "payments.mizan"

// New builds a status error with an ErrorInfo detail. msg must not contain
// personal data.
func New(code codes.Code, reason paymentsv1.ErrorReason, msg string) error {
	return WithMetadata(code, reason, msg, nil)
}

// WithMetadata is New with ErrorInfo metadata, such as the name of an
// invalid field or the payment refused. Metadata must not contain personal
// data.
func WithMetadata(code codes.Code, reason paymentsv1.ErrorReason, msg string, md map[string]string) error {
	return Status(code, reason, msg, md).Err()
}

// Status is WithMetadata as a *status.Status, for storing as the answer to
// an idempotency key.
func Status(code codes.Code, reason paymentsv1.ErrorReason, msg string, md map[string]string) *status.Status {
	st := status.New(code, msg)
	withInfo, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   ReasonName(reason),
		Domain:   Domain,
		Metadata: md,
	})
	if err != nil {
		return st
	}
	return withInfo
}

// ReasonName is the wire form of a reason: the enum name minus its prefix.
func ReasonName(r paymentsv1.ErrorReason) string {
	return strings.TrimPrefix(r.String(), "ERROR_REASON_")
}

// Reason returns the payments ErrorInfo reason of err, or "" if it has none.
func Reason(err error) string {
	info := Info(err)
	if info == nil {
		return ""
	}
	return info.GetReason()
}

// Info returns the payments ErrorInfo of err, or nil if it has none.
func Info(err error) *errdetails.ErrorInfo {
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == Domain {
			return info
		}
	}
	return nil
}
