package service

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
)

// Domain is the ErrorInfo domain on every error the AML service returns.
const Domain = "aml.mizan"

// newError builds a status error with an ErrorInfo detail. msg and md must
// not contain personal data.
func newError(code codes.Code, reason amlv1.ErrorReason, msg string, md map[string]string) error {
	st := status.New(code, msg)
	if withInfo, err := st.WithDetails(&errdetails.ErrorInfo{Reason: ReasonName(reason), Domain: Domain, Metadata: md}); err == nil {
		st = withInfo
	}
	return st.Err()
}

// ReasonName is the wire form of a reason: the enum name minus its prefix.
func ReasonName(r amlv1.ErrorReason) string {
	return strings.TrimPrefix(r.String(), "ERROR_REASON_")
}

// Reason returns the AML ErrorInfo reason of err, or "" if it has none.
func Reason(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return ""
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == Domain {
			return info.GetReason()
		}
	}
	return ""
}

func invalid(field, msg string) error {
	return newError(codes.InvalidArgument, amlv1.ErrorReason_ERROR_REASON_INVALID_REQUEST, msg, map[string]string{"field": field})
}

func errInternal() error {
	return newError(codes.Internal, amlv1.ErrorReason_ERROR_REASON_INTERNAL, "internal error", nil)
}
