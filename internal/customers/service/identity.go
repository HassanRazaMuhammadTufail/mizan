package service

import (
	"context"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken"
)

// Metadata keys a caller sets. The same as the ledger's.
const (
	ServiceHeader = "x-mizan-service"
	ActorHeader   = "x-mizan-actor"
)

// The shapes customers.current_service() and customers.audit() accept, so a
// malformed identity is refused before a transaction is opened.
var (
	servicePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	actorPattern   = regexp.MustCompile(`^(user|customer|system):[A-Za-z0-9_.-]{1,64}$`)
)

// IdentityFromContext says which service and which person or job is making
// a call. Handlers ask it first and refuse the call with UNAUTHENTICATED
// (IDENTITY_MISSING) when it fails.
type IdentityFromContext interface {
	Identity(ctx context.Context) (db.Identity, error)
}

// CertIdentity is the production identity, as in the ledger: the service is
// the name in the caller's verified mTLS client certificate, the actor comes
// from x-mizan-actor. An x-mizan-service header, if present, must name the
// certificate's service.
//
// A customer actor is never taken on a certificate's word: whoever sends
// customer:<sub> must also send that customer's token (Kong forwards the
// one it checked; payments forwards the one of the request it serves), and
// the token's subject must be sub. On the customer plane (the onboarding
// certificate, which Kong presents) the actor must be such a customer actor.
// Staff and job actors of other services need no token (docs/design/
// customers.md "Customer actors").
type CertIdentity struct {
	// CustomerTokens verifies customer tokens. Nil refuses every customer
	// actor and every onboarding call.
	CustomerTokens *usertoken.Verifier
}

// Identity implements IdentityFromContext.
func (c CertIdentity) Identity(ctx context.Context) (db.Identity, error) {
	svc, err := CertService(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if claimed := md.Get(ServiceHeader); len(claimed) > 0 {
		if len(claimed) != 1 || claimed[0] != svc {
			return db.Identity{}, identityError("x-mizan-service does not match the client certificate")
		}
	}
	actor, err := actorFrom(md)
	if err != nil {
		return db.Identity{}, err
	}
	if err := customerActorRule(c.CustomerTokens, svc, md, actor); err != nil {
		return db.Identity{}, err
	}
	return db.Identity{Service: svc, Actor: actor}, nil
}

// customerActorRule refuses a customer actor without a valid token naming
// it, and an onboarding call that is not such a customer actor
// (usertoken.Verifier.CheckActor). The refusal says why in a few words
// (expired, signature...), never a claim value.
func customerActorRule(v *usertoken.Verifier, svc string, md metadata.MD, actor string) error {
	if err := v.CheckActor(md, actor, svc == Onboarding); err != nil {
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
func (m MetadataIdentity) Identity(ctx context.Context) (db.Identity, error) {
	svc, err := MetadataService(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	actor, err := actorFrom(md)
	if err != nil {
		return db.Identity{}, err
	}
	if m.CustomerTokens != nil {
		if err := customerActorRule(m.CustomerTokens, svc, md, actor); err != nil {
			return db.Identity{}, err
		}
	}
	return db.Identity{Service: svc, Actor: actor}, nil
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

func actorFrom(md metadata.MD) (string, error) {
	actor, ok := single(md, ActorHeader)
	if !ok || !actorPattern.MatchString(actor) {
		return "", identityError("actor is missing or malformed")
	}
	return actor, nil
}

func single(md metadata.MD, key string) (string, bool) {
	v := md.Get(key)
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

func identityError(msg string) error {
	return customerserr.New(codes.Unauthenticated, customersv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING, msg)
}
