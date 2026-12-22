package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
)

// AccountLookup asks the customers service whose account an IBAN is;
// *customersclient.Client.
type AccountLookup interface {
	ResolveAccount(ctx context.Context, actor, iban string) (*customersv1.ResolveAccountResponse, error)
}

// NewAccountResolver resolves accounts through the customers service.
//
// Not finding the account sends the money back (pacs.004 AC01), which cannot
// be undone, so only customers' own answer counts as that: NOT_FOUND with
// reason ACCOUNT_NOT_FOUND. Everything else (customers down or slow, an older
// customers without the RPC, a refusal, a NOT_FOUND from something in
// between, an answer that makes no sense) is an error: the payment stays
// stored and recovery asks again.
func NewAccountResolver(l AccountLookup) AccountResolver { return customersResolver{lookup: l} }

type customersResolver struct{ lookup AccountLookup }

var errBadResolution = errors.New("payments: customers' account answer is incomplete")

func (c customersResolver) ResolveAccount(ctx context.Context, actor, iban string) (ResolvedAccount, error) {
	r, err := c.lookup.ResolveAccount(ctx, actor, iban)
	if err != nil {
		if status.Code(err) == codes.NotFound &&
			customerserr.Reason(err) == customerserr.ReasonName(customersv1.ErrorReason_ERROR_REASON_ACCOUNT_NOT_FOUND) {
			return ResolvedAccount{}, ErrAccountNotFound
		}
		return ResolvedAccount{}, err
	}
	out := ResolvedAccount{Currency: r.GetAccount().GetCurrency()}
	var cerr, aerr error
	out.CustomerID, cerr = uuid.Parse(r.GetCustomerId())
	out.AccountID, aerr = uuid.Parse(r.GetAccount().GetLedgerAccountId())
	if cerr != nil || aerr != nil || out.CustomerID == uuid.Nil || out.AccountID == uuid.Nil || out.Currency == "" {
		return ResolvedAccount{}, errBadResolution
	}
	switch r.GetCustomerStatus() {
	case customersv1.CustomerStatus_CUSTOMER_STATUS_CLOSED:
		out.CustomerClosed = true
	case customersv1.CustomerStatus_CUSTOMER_STATUS_PENDING, customersv1.CustomerStatus_CUSTOMER_STATUS_ACTIVE,
		customersv1.CustomerStatus_CUSTOMER_STATUS_SUSPENDED:
	default:
		// A status this build does not know could be one that must not be
		// credited.
		return ResolvedAccount{}, errBadResolution
	}
	return out, nil
}
