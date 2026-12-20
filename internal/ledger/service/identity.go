package service

import (
	"context"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Metadata keys a caller sets.
const (
	ServiceHeader = "x-mizan-service"
	ActorHeader   = "x-mizan-actor"
)

// The same shapes the database accepts in ledger.current_identity(), so a
// malformed identity is refused before a transaction is opened.
var (
	servicePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	actorPattern   = regexp.MustCompile(`^(user|customer|system):[A-Za-z0-9_.-]{1,64}$`)
)

// IdentityFromContext says which service and which person or job is making a
// call. Every handler asks it first and refuses the call with UNAUTHENTICATED
// (reason IDENTITY_MISSING) when it fails. Handlers depend only on this
// interface, so the source of the identity can change without touching them.
type IdentityFromContext interface {
	Identity(ctx context.Context) (db.Identity, error)
}

// CertIdentity is the identity used in production (ADR-007, ledger API
// decision 5). The service is the name in the caller's verified mTLS client
// certificate (see package mtls for which name), never anything the request
// says. The actor comes from the x-mizan-actor header, which the
// authenticated caller asserts.
//
// A request may still carry x-mizan-service, as callers written against
// MetadataIdentity do; it must then name the certificate's service, once.
// Any other value is refused with UNAUTHENTICATED, so a caller cannot claim
// to be another service, and a mismatch shows up instead of being ignored.
type CertIdentity struct{}

// Identity implements IdentityFromContext.
func (CertIdentity) Identity(ctx context.Context) (db.Identity, error) {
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
	return db.Identity{Service: svc, Actor: actor}, nil
}

// CertService returns the calling service's name from its verified client
// certificate, or UNAUTHENTICATED (IDENTITY_MISSING) when the connection has
// none. It is the CallerFunc the authorisation interceptor uses under mTLS.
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

// MetadataIdentity reads the calling service from the x-mizan-service
// metadata header and the actor from x-mizan-actor. Anyone can write any
// header, so it is for tests and for cmd/ledger with
// GRPC_INSECURE_FOR_TESTS=true only; production uses CertIdentity.
type MetadataIdentity struct{}

// Identity implements IdentityFromContext.
func (MetadataIdentity) Identity(ctx context.Context) (db.Identity, error) {
	svc, err := MetadataService(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	actor, err := actorFrom(md)
	if err != nil {
		return db.Identity{}, err
	}
	return db.Identity{Service: svc, Actor: actor}, nil
}

// MetadataService returns the service named by the x-mizan-service header.
// It is the CallerFunc that goes with MetadataIdentity.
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

// single returns the header's value when it is given exactly once.
func single(md metadata.MD, key string) (string, bool) {
	v := md.Get(key)
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

func identityError(msg string) error {
	return ledgererr.New(codes.Unauthenticated, ledgerv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING, msg)
}
