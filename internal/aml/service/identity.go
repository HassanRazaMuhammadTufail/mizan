package service

import (
	"context"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Metadata keys a caller sets, as for the other services.
const (
	ServiceHeader = "x-mizan-service"
	ActorHeader   = "x-mizan-actor"
)

var (
	servicePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	actorPattern   = regexp.MustCompile(`^(user|customer|system):[A-Za-z0-9_.-]{1,64}$`)
	staffPattern   = regexp.MustCompile(`^user:[A-Za-z0-9_.-]{1,64}$`)
)

// IdentityFromContext says who is calling.
type IdentityFromContext interface {
	Identity(ctx context.Context) (db.Identity, error)
}

// CertIdentity is the production identity: the service from the verified
// mTLS client certificate, the actor from the header that service asserts.
type CertIdentity struct{}

// Identity implements IdentityFromContext.
func (CertIdentity) Identity(ctx context.Context) (db.Identity, error) {
	svc, err := CertService(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if claimed := md.Get(ServiceHeader); len(claimed) > 0 && (len(claimed) != 1 || claimed[0] != svc) {
		return db.Identity{}, identityError("x-mizan-service does not match the client certificate")
	}
	return identityFrom(svc, md)
}

// CertService returns the calling service's name from its verified client
// certificate: the CallerFunc used under mTLS.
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
type MetadataIdentity struct{}

// Identity implements IdentityFromContext.
func (MetadataIdentity) Identity(ctx context.Context) (db.Identity, error) {
	svc, err := MetadataService(ctx)
	if err != nil {
		return db.Identity{}, err
	}
	md, _ := metadata.FromIncomingContext(ctx)
	return identityFrom(svc, md)
}

// MetadataService returns the service named by the x-mizan-service header.
func MetadataService(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	v := md.Get(ServiceHeader)
	if len(v) != 1 || !servicePattern.MatchString(v[0]) {
		return "", identityError("calling service is missing or malformed")
	}
	return v[0], nil
}

func identityFrom(svc string, md metadata.MD) (db.Identity, error) {
	v := md.Get(ActorHeader)
	if len(v) != 1 || !actorPattern.MatchString(v[0]) {
		return db.Identity{}, identityError("actor is missing or malformed")
	}
	return db.Identity{Service: svc, Actor: v[0]}, nil
}

// staff refuses every actor but a member of staff: a customer must never
// reach an alert, and no job reviews one.
func staff(id db.Identity) error {
	if !strings.HasPrefix(id.Actor, "user:") || !staffPattern.MatchString(id.Actor) {
		return newError(codes.PermissionDenied, amlv1.ErrorReason_ERROR_REASON_STAFF_ONLY, "only staff may review alerts", nil)
	}
	return nil
}

func identityError(msg string) error {
	return newError(codes.Unauthenticated, amlv1.ErrorReason_ERROR_REASON_IDENTITY_MISSING, msg, nil)
}
