package service

import (
	"context"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
)

// AnyService in a Policy row allows every caller whose service the
// CallerFunc establishes (under mTLS, any certificate from the CA).
const AnyService = "*"

// Console is the operations console backend (staff, actor user:<id>).
const Console = "console"

// StaffAPI is the staff API (P6.3), the console's backend: it verifies the
// person's token and role, then calls as itself with actor user:<id>.
const StaffAPI = "staffapi"

// Policy maps a full gRPC method name to the services that may call it.
// Deny by default.
type Policy map[string][]string

// Allows reports whether service may call method.
func (p Policy) Allows(method, service string) bool {
	row, ok := p[method]
	return ok && (slices.Contains(row, AnyService) || slices.Contains(row, service))
}

// AmlPolicy says only the console calls the alert and STR RPCs (ADR-007: suspicious
// activity is invisible to every customer API, so api has nothing here).
//
//	RPC                      console, staffapi
//	ListAlerts, GetAlert        x
//	Assign, Close, Escalate     x
//	DraftStr, GetStr, ListStrs  x
//	Approve/Reject/Withdraw/
//	ExportStr                   x
//	GetTriageDraft              x
//	grpc.health.v1.Health/*  any client with a verified certificate
//	gRPC reflection          the same (only with GRPC_REFLECTION=true)
//
// Within an allowed RPC the actor must be staff (user:), STAFF_ONLY
// otherwise. TestPolicyCoversEveryRPC fails until a new RPC has a row.
func AmlPolicy() Policy {
	return Policy{
		amlv1.AmlService_ListAlerts_FullMethodName:     {Console, StaffAPI},
		amlv1.AmlService_GetAlert_FullMethodName:       {Console, StaffAPI},
		amlv1.AmlService_AssignAlert_FullMethodName:    {Console, StaffAPI},
		amlv1.AmlService_CloseAlert_FullMethodName:     {Console, StaffAPI},
		amlv1.AmlService_EscalateAlert_FullMethodName:  {Console, StaffAPI},
		amlv1.AmlService_DraftStr_FullMethodName:       {Console, StaffAPI},
		amlv1.AmlService_GetStr_FullMethodName:         {Console, StaffAPI},
		amlv1.AmlService_ListStrs_FullMethodName:       {Console, StaffAPI},
		amlv1.AmlService_ApproveStr_FullMethodName:     {Console, StaffAPI},
		amlv1.AmlService_RejectStr_FullMethodName:      {Console, StaffAPI},
		amlv1.AmlService_WithdrawStr_FullMethodName:    {Console, StaffAPI},
		amlv1.AmlService_ExportStr_FullMethodName:      {Console, StaffAPI},
		amlv1.AmlService_GetTriageDraft_FullMethodName: {Console, StaffAPI},

		healthpb.Health_Check_FullMethodName: {AnyService},
		healthpb.Health_List_FullMethodName:  {AnyService},
		healthpb.Health_Watch_FullMethodName: {AnyService},

		reflectionv1.ServerReflection_ServerReflectionInfo_FullMethodName: {AnyService},
		"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo":  {AnyService},
	}
}

// CallerFunc returns the calling service's name, or an UNAUTHENTICATED
// error: CertService (mTLS) or MetadataService (tests).
type CallerFunc func(ctx context.Context) (string, error)

// AuthorizeUnary refuses a unary call the policy does not allow.
func AuthorizeUnary(p Policy, caller CallerFunc) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authorize(ctx, p, caller, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// AuthorizeStream is AuthorizeUnary for streaming calls.
func AuthorizeStream(p Policy, caller CallerFunc) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authorize(ss.Context(), p, caller, info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

func authorize(ctx context.Context, p Policy, caller CallerFunc, method string) error {
	svc, err := caller(ctx)
	if err != nil {
		return err
	}
	if p.Allows(method, svc) {
		return nil
	}
	return newError(codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
		"service "+svc+" may not call "+method, map[string]string{"service": svc, "method": method})
}
