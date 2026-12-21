// Package synthsrc adapts internal/synth transactions to rules.Event. Names
// are not copied: the rules never see them.
package synthsrc

import (
	"fmt"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/synth"
)

// Events converts the dataset's transactions, in their (time) order. Accounts
// and payees supply the account IBAN and the payee creation time.
func Events(ds *synth.Dataset) ([]rules.Event, error) {
	ibans := make(map[string]string, len(ds.Accounts))
	for _, a := range ds.Accounts {
		ibans[a.ID] = a.IBAN
	}
	created := make(map[string]time.Time, len(ds.Payees))
	for _, p := range ds.Payees {
		t, err := time.Parse(time.RFC3339, p.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("payee %s: %w", p.ID, err)
		}
		created[p.ID] = t
	}
	out := make([]rules.Event, 0, len(ds.Transactions))
	for _, t := range ds.Transactions {
		ts, err := time.Parse(time.RFC3339, t.Timestamp)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", t.ID, err)
		}
		ev := rules.Event{
			ID: t.ID, CustomerID: t.CustomerID, AccountIBAN: ibans[t.AccountID], TS: ts, AmountMinor: t.AmountMinor,
			CounterpartyIBAN: t.CounterpartyIBAN, PayeeID: t.PayeeID, PayeeCreatedAt: created[t.PayeeID],
		}
		switch t.Direction {
		case "in":
			ev.Direction = rules.In
		case "out":
			ev.Direction = rules.Out
		default:
			return nil, fmt.Errorf("transaction %s: direction %q", t.ID, t.Direction)
		}
		switch t.Channel {
		case "wps":
			ev.Channel = rules.ChannelPayroll
		case "card":
			ev.Channel = rules.ChannelCard
		default:
			ev.Channel = rules.ChannelTransfer
		}
		out = append(out, ev)
	}
	return out, nil
}
