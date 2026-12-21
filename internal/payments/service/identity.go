package service

import (
	"context"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
)

// Metadata keys a caller sets. Service and actor are the same as the
// ledger's and the customers service's.
const (
	ServiceHeader  = "x-mizan-service"
	ActorHeader    = "x-mizan-actor"
	ClientIDHeader = "x-mizan-client-id"
)

// The shapes payments.current_service(), current_actor() and
// idempotency_keys.client_id accept, so a malformed identity is refused
// before a transaction is opened.
var (
	servicePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	actorPattern    = regexp.MustCompile(`^(user|customer|system):[A-Za-z0-9_.-]{1,64}$`)
	clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
)

// Caller is who is making a call: the service and actor (recorded in the
// database) and the API client idempotency keys are scoped to.
type Caller struct {
	db.Identity
	// ClientID is the Kong consumer the api service forwards in
	// x-mizan-client-id; for every other service, its own name.
	ClientID string
}

// isCustomer reports whether the actor is a customer ("customer:<subject>").
// The subject is the customer's login subject, not a customer id: only the
// customers service maps one to the other (Service.customerOf, issue #123),
// so nothing here reads it.
func (c Caller) isCustomer() bool {
	return strings.HasPrefix(c.Actor, "customer:")
}

// IdentityFromContext says who is calling. Handlers ask it first and refuse
// the call with UNAUTHENTICATED (IDENTITY_MISSING) when it fails.
type IdentityFromContext interface {
	Identity(ctx context.Context) (Caller, error)
}

// CertIdentity is the production identity: the service is the name in the
// caller's verified mTLS client certificate, the actor and API client come
// from headers the authenticated service asserts. An x-mizan-service
// header, if present, must name the certificate's service.
//
// A customer actor is never taken on a certificate's word: whoever sends
// customer:<sub> must also send that customer's token, and the token's
// subject must be sub. On the customer plane (the api certificate, which
// Kong presents) the actor must be such a customer actor. Staff and job
// actors of other services need no token (docs/design/payments.md
// "Customer actors").
type CertIdentity struct {
	// CustomerTokens verifies customer tokens. Nil refuses every customer
	// actor and every api call.
	CustomerTokens *usertoken.Verifier
}

// Identity implements IdentityFromContext.
func (ci CertIdentity) Identity(ctx context.Context) (Caller, error) {
	svc, err := CertService(ctx)
	if err != nil {
		return Caller{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if claimed := md.Get(ServiceHeader); len(claimed) > 0 {
		if len(claimed) != 1 || claimed[0] != svc {
			return Caller{}, identityError("x-mizan-service does not match the client certificate")
		}
	}
	c, err := callerFrom(svc, md)
	if err != nil {
		return Caller{}, err
	}
	if err := customerActorRule(ci.CustomerTokens, svc, md, c.Actor); err != nil {
		return Caller{}, err
	}
	return c, nil
}

// customerActorRule refuses a customer actor without a valid token naming
// it, and an api call that is not such a customer actor
// (usertoken.Verifier.CheckActor). The refusal says why in a few words
// (expired, signature...), never a claim value.
func customerActorRule(v *usertoken.Verifier, svc string, md metadata.MD, actor string) error {
	if err := v.CheckActor(md, actor, svc == API); err != nil {
		return identityError("customer token refused: " + usertoken.RefusalReason(err))
	}
	return nil
}

// CertService returns the calling service's name from its verified client
// certificate. It is the CallerFunc used under mTLS.
func CertService(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", identityError("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", identityError("connection is not mutual TLS")
	}
	svc, err := mtls.PeerName(info.State)
	if err != nil || !servicePattern.MatchString(svc) {
		return "", identityError("client certificate does not name a service")
	}
	return svc, nil
}

// MetadataIdentity reads the service from x-mizan-service. Anyone can write
// any header: tests and GRPC_INSECURE_FOR_TESTS only.
type MetadataIdentity struct {
	// CustomerTokens, if set, applies CertIdentity's customer-actor rule,
	// so tests can run it end to end. Nil checks no token.
	CustomerTokens *usertoken.Verifier
}

// Identity implements IdentityFromContext.
func (m MetadataIdentity) Identity(ctx context.Context) (Caller, error) {
	svc, err := MetadataService(ctx)
	if err != nil {
		return Caller{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	c, err := callerFrom(svc, md)
	if err != nil {
		return Caller{}, err
	}
	if m.CustomerTokens != nil {
		if err := customerActorRule(m.CustomerTokens, svc, md, c.Actor); err != nil {
			return Caller{}, err
		}
	}
	return c, nil
}

// MetadataService returns the service named by the x-mizan-service header.
func MetadataService(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	svc, ok := single(md, ServiceHeader)
	if !ok || !servicePattern.MatchString(svc) {
		return "", identityError("calling service is missing or malformed")
	}
	return svc, nil
}

// callerFrom reads the actor and, for the customer-facing api service, the
// API client. Other services' keys are scoped to the service itself.
func callerFrom(svc string, md metadata.MD) (Caller, error) {
	actor, ok := single(md, ActorHeader)
	if !ok || !actorPattern.MatchString(actor) {
		return Caller{}, identityError("actor is missing or malformed")
	}
	c := Caller{Identity: db.Identity{Service: svc, Actor: actor}, ClientID: svc}
	if svc == API {
		id, ok := single(md, ClientIDHeader)
		if !ok || !clientIDPattern.MatchString(id) {
			return Caller{}, identityError("x-mizan-client-id is missing or malformed")
		}
		c.ClientID = id
	}
	return c, nil
}

func single(md metadata.MD, key string) (string, bool) {
	v := md.Get(key)
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

func identityError(msg string) error {
	return paymentserr.New(codes.Unauthenticated, paymentsv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING, msg)
}
