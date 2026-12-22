package service

import (
	"context"

	"google.golang.org/grpc/codes"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

// ResolveAccount implements customersv1.CustomerServiceServer: the customer
// account a Mizan IBAN belongs to, for crediting an inbound payment
// (docs/design/customers.md, "Account by IBAN"). Payments only (policy), and
// no customer actor. The read and its audit row (ids and the outcome) commit
// together before anything is returned, an unknown IBAN included. The IBAN
// asked about is never logged, audited or put in an error. Each answer
// counts in AccountResolutionMetrics.
func (s *Service) ResolveAccount(ctx context.Context, req *customersv1.ResolveAccountRequest) (*customersv1.ResolveAccountResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := notCustomer(id); err != nil {
		return nil, err
	}
	ib, err := iban.Parse(req.GetIban())
	if err != nil {
		return nil, invalid("iban", "is not a valid IBAN")
	}
	r, err := s.pii.ResolveAccount(ctx, id, ib.Electronic())
	if err != nil {
		return nil, s.storeError("resolve account", err)
	}
	if !r.Found {
		s.log.WarnContext(ctx, "account not resolved: no customer account has the IBAN")
		s.accountMetrics.add(AccountNotFound)
		return nil, customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND,
			"no customer account has this IBAN")
	}
	s.log.InfoContext(ctx, "account resolved", "customer_id", r.CustomerID.String(),
		"ledger_account_id", r.Account.LedgerAccountID.String())
	s.accountMetrics.add(AccountResolved)
	return &customersv1.ResolveAccountResponse{
		CustomerId:     r.CustomerID.String(),
		Account:        toAccounts([]store.Account{r.Account})[0],
		CustomerStatus: customerStatus(r.CustomerStatus),
	}, nil
}
