package processing

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// ErrCardExists means the card number already belongs to a card.
var ErrCardExists = errors.New("processing: card already issued")

// Issue tokenises a card number and records the card for a customer's
// ledger account. Card issuance has no API yet (an operator or onboarding
// flow would call this); tests and the harness use it directly.
func (e *Engine) Issue(ctx context.Context, pan iso8583.PAN, expiry iso8583.Expiry, customerID, accountID uuid.UUID) (tokens.Token, error) {
	r, err := e.vault.Tokenize(ctx, pan, expiry)
	if err != nil {
		return "", err
	}
	_, err = e.st.Q.InsertCard(ctx, sqlcgen.InsertCardParams{Token: string(r.Token), CustomerID: customerID,
		AccountID: accountID, Currency: "AED", Expiry: expiry.Reveal()})
	if err := store.Err(err); errors.Is(err, store.ErrNotFound) {
		return r.Token, ErrCardExists
	} else if err != nil {
		return "", err
	}
	e.log.Info("card issued", "token", string(r.Token), "customer", customerID.String())
	return r.Token, nil
}

// SetCardStatus blocks, closes or reactivates a card.
func (e *Engine) SetCardStatus(ctx context.Context, tok tokens.Token, status string) error {
	n, err := e.st.Q.SetCardStatus(ctx, sqlcgen.SetCardStatusParams{Token: string(tok), Status: status})
	if err != nil {
		return store.Err(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}
