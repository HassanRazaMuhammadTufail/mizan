package service

import (
	"context"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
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

// MetadataIdentity reads the calling service from the x-mizan-service
// metadata header and the actor from x-mizan-actor. Task P1.10 replaces it
// with an implementation that takes the service from the name in the
// caller's mTLS client certificate, so a caller can no longer name itself;
// the actor keeps coming from x-mizan-actor (ADR-007, ledger API decision 5).
type MetadataIdentity struct{}

// Identity implements IdentityFromContext.
func (MetadataIdentity) Identity(ctx context.Context) (db.Identity, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	svc, ok := single(md, ServiceHeader)
	if !ok || !servicePattern.MatchString(svc) {
		return db.Identity{}, identityError("calling service is missing or malformed")
	}
	actor, ok := single(md, ActorHeader)
	if !ok || !actorPattern.MatchString(actor) {
		return db.Identity{}, identityError("actor is missing or malformed")
	}
	return db.Identity{Service: svc, Actor: actor}, nil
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
