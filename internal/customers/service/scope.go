package service

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// Customer actors (issue #123, docs/design/customers.md "Customer actors").
//
// Kong forwards a customer's calls with x-mizan-actor customer:<sub>, where
// sub is the subject of the customer's token: the identity provider's id for
// the person, which exists before their customer record does. CreateCustomer
// binds the new customer to that subject (one customer per subject); every
// other call by a customer actor may name only the bound customer. Anything
// else is CUSTOMER_NOT_FOUND, exactly as for a customer id that does not
// exist, and is decided before anything about the named customer is read.
// Staff (user:) and job (system:) actors are not scoped this way: the
// policy table and person() govern them.

const customerActorPrefix = "customer:"

// customerSubject returns the identity subject of a customer actor.
func customerSubject(actor string) (string, bool) {
	return strings.CutPrefix(actor, customerActorPrefix)
}

// ownCustomer refuses a customer actor any customer but their own. It reads
// only the id bound to the actor's subject, never the named customer, so
// another customer's record and an unknown id get the same answer from the
// same work.
func (s *Service) ownCustomer(ctx context.Context, id db.Identity, cid uuid.UUID) error {
	owned, err := s.ownsCustomer(ctx, id, cid)
	if err != nil {
		return err
	}
	if !owned {
		return customerNotFound()
	}
	return nil
}

// ownsCustomer is ownCustomer's decision: false when a customer actor names
// a customer that is not theirs (or has none yet), an error only when the
// binding could not be read.
func (s *Service) ownsCustomer(ctx context.Context, id db.Identity, cid uuid.UUID) (bool, error) {
	sub, ok := customerSubject(id.Actor)
	if !ok {
		return true, nil
	}
	own, err := s.store.CustomerIDBySubject(ctx, id, sub)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	case err != nil:
		return false, s.storeError("customer by subject", err)
	}
	return own == cid, nil
}

// onboardingActor refuses a call from the onboarding service that does not
// carry a customer actor (issue #169): onboarding only ever speaks for the
// signed-in customer, so a user:, system: or other actor from it would skip
// ownCustomer. Decided before anything is read. Staff and job services are
// not affected.
func onboardingActor(id db.Identity) error {
	if id.Service != Onboarding {
		return nil
	}
	if _, ok := customerSubject(id.Actor); ok {
		return nil
	}
	return customerserr.New(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
		"the onboarding service may only act for a customer actor")
}

// notCustomer refuses a customer actor an RPC that is for staff or jobs
// only, whatever service relays it.
func notCustomer(id db.Identity) error {
	if _, ok := customerSubject(id.Actor); ok {
		return customerserr.New(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
			"a customer actor may not call this RPC")
	}
	return nil
}

// ResolveCustomerActor implements customersv1.CustomerServiceServer: the
// customer bound to the calling customer actor's subject. It is the only
// place a login subject becomes a customer id; payments (and anything else
// acting for a customer) asks here rather than reading the actor as an id
// (issue #123, decision 51). The request is empty: the subject resolved is
// the call's own actor, so no caller can ask about another subject.
func (s *Service) ResolveCustomerActor(ctx context.Context, _ *customersv1.ResolveCustomerActorRequest) (*customersv1.ResolveCustomerActorResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := onboardingActor(id); err != nil {
		return nil, err
	}
	sub, ok := customerSubject(id.Actor)
	if !ok {
		return nil, invalid("x-mizan-actor", "must be a customer actor")
	}
	own, err := s.store.CustomerIDBySubject(ctx, id, sub)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, customerNotFound()
	case err != nil:
		return nil, s.storeError("customer by subject", err)
	}
	return &customersv1.ResolveCustomerActorResponse{CustomerId: own.String()}, nil
}
