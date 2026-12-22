package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	customersstore "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
)

// Payments that arrive from another bank. The smoke is that bank: it submits
// the pacs.008 to the rail simulator's participant API with the "otherbank"
// certificate, the rail's second participant. From there everything is the
// platform: the rail settles and calls payments back; payments screens the
// payer, asks customers whose the IBAN is, posts through the ledger and
// publishes payment.settled.

const (
	mizanBIC     = "MIZNAEA0XXX"
	inboundPayer = "Smoke Sender" // the payer's name at the other bank
)

// inboundPayment is one payment from the other bank, for recon to find.
type inboundPayment struct {
	UETR      string `json:"uetr"`
	PaymentID string `json:"payment_id"`
	Minor     int64  `json:"minor"`
}

// ibanOf reads the customer's full IBAN. The payer needs it, and the customer
// would have given it to them; but no API shows a customer their own IBAN in
// full yet (every answer is masked), so it is read from the customers
// database, with the customers service's own login.
func ibanOf(ctx context.Context, cu *customer) (string, error) {
	dsn, err := os.ReadFile("/run/secrets/customers_database_url")
	if err != nil {
		return "", err
	}
	pool, err := db.Open(ctx, db.Config{DSN: strings.TrimSpace(string(dsn)), MaxConns: 2})
	if err != nil {
		return "", err
	}
	defer pool.Close()
	st, err := customersstore.New(pool)
	if err != nil {
		return "", err
	}
	accounts, err := st.Accounts(ctx, db.Identity{Service: "customers", Actor: "system:smoke"}, uuid.MustParse(cu.id))
	if err != nil {
		return "", err
	}
	for _, a := range accounts {
		if a.LedgerAccountID.String() == cu.account {
			return a.IBAN, nil
		}
	}
	return "", fmt.Errorf("%s has no IBAN for account %s", cu.name, cu.account)
}

// sendInbound has the other bank send minor to creditorIBAN over the rail.
// It returns the UETR and the payer's IBAN.
func sendInbound(ctx context.Context, creditorIBAN, reference string, minor int64) (uetr, payerIBAN string, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		return "", "", err
	}
	payer, err := iban.New("AE", "033", fmt.Sprintf("%016d", n.Int64()))
	if err != nil {
		return "", "", err
	}
	if uetr, err = iso20022.NewUETR(); err != nil {
		return "", "", err
	}
	id := strings.ReplaceAll(uetr, "-", "")
	body, err := iso20022.BuildCreditTransfer(iso20022.CreditTransfer{
		MessageID: "M" + id, CreatedAt: time.Now().UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG, EndToEndID: "E" + id, UETR: uetr,
		Amount:         iso20022.Amount{Minor: minor, Currency: "AED"},
		Debtor:         iso20022.Party{Name: inboundPayer, IBAN: payer.Electronic(), AgentBIC: otherBankBIC},
		Creditor:       iso20022.Party{Name: "Mizan Customer", IBAN: creditorIBAN, AgentBIC: mizanBIC},
		RemittanceInfo: reference,
	})
	if err != nil {
		return "", "", err
	}
	tc, err := mtls.ClientConfig(certs("otherbank"), "simulators")
	if err != nil {
		return "", "", err
	}
	cl, err := railclient.New("https://rail:8443", tc, 10*time.Second)
	if err != nil {
		return "", "", err
	}
	if o, err := cl.Submit(ctx, body); o != railclient.Accepted {
		return "", "", fmt.Errorf("the rail did not take the other bank's pacs.008: %s: %w", o, err)
	}
	return uetr, payer.Electronic(), nil
}

// receive has the other bank pay cu over the rail and checks what Mizan did
// with it: the customer sees a settled inbound payment, the ledger credited
// their account on day, and payment.settled reached Kafka without the
// payer's IBAN.
func receive(ctx context.Context, c clients, cu *customer, minor int64, day string) (*paymentsv1.Payment, error) {
	to, err := ibanOf(ctx, cu)
	if err != nil {
		return nil, err
	}
	masked, err := iban.Parse(to)
	if err != nil {
		return nil, err
	}
	step("rail pacs.008 (as otherbank, %s): %s AED -> %s, %s", otherBankBIC, aed(minor), masked.Masked(), cu.name)
	uetr, payerIBAN, err := sendInbound(ctx, to, "Smoke inbound", minor)
	if err != nil {
		return nil, err
	}
	var p *paymentsv1.Payment
	err = poll(ctx, 45*time.Second, 300*time.Millisecond, func() (bool, string, error) {
		r, err := c.payments.ListPayments(asCustomer(ctx, cu), &paymentsv1.ListPaymentsRequest{CustomerId: cu.id})
		if err != nil {
			return false, "", fmt.Errorf("ListPayments: %w", err)
		}
		for _, x := range r.GetPayments() {
			if x.GetUetr() == uetr {
				p = x
			}
		}
		return p.GetState() == paymentsv1.PaymentState_PAYMENT_STATE_SETTLED,
			fmt.Sprintf("%s has no settled payment with uetr %s (inbound payments stored but not credited? docker compose logs payments)", cu.name, uetr), nil
	})
	if err != nil {
		return nil, err
	}
	outf("payment %s (as %s sees it) kind=%s state=%s uetr=%s from=%s %s at %s ledger txn=%s\n", p.GetId(), cu.name, p.GetKind(), p.GetState(),
		uetr, p.GetCounterpartyNameMasked(), p.GetCounterpartyIbanMasked(), p.GetCounterpartyAgentBic(), p.GetLedgerTransactionId())
	if p.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_INBOUND || p.GetAmountMinor() != minor || p.GetCurrency() != "AED" {
		return nil, fmt.Errorf("payment %s is %s %s %s, want INBOUND %s AED", p.GetId(), p.GetKind(), aed(p.GetAmountMinor()), p.GetCurrency(), aed(minor))
	}

	// The ledger's own record of the credit.
	es, err := c.ledger.ListEntries(actor(ctx, "x-mizan-actor", "system:smoke"),
		&ledgerv1.ListEntriesRequest{AccountId: cu.account, PageSize: 500})
	if err != nil {
		return nil, fmt.Errorf("ListEntries: %w", err)
	}
	credits := 0
	for _, it := range es.GetItems() {
		if it.GetExternalRef() != p.GetId() {
			continue
		}
		credits++
		outf("ledger: %s %s %s effective date %s\n", it.GetCode(), trimSide(it.GetEntry().GetSide()), aed(it.GetEntry().GetAmountMinor()),
			fmtDate(it.GetEffectiveDate()))
		if it.GetTransactionId() != p.GetLedgerTransactionId() || it.GetCode() != "payment_in" ||
			it.GetEntry().GetSide() != ledgerv1.EntrySide_ENTRY_SIDE_CREDIT || it.GetEntry().GetAmountMinor() != minor {
			return nil, fmt.Errorf("payment %s: the ledger entry is not its credit of %s", p.GetId(), aed(minor))
		}
		if got := fmtDate(it.GetEffectiveDate()); got != day {
			return nil, fmt.Errorf("payment %s is dated %s, not %s: the ledger closed the day under the run; run it again", p.GetId(), got, day)
		}
	}
	if credits != 1 {
		return nil, fmt.Errorf("payment %s credited %s %d times, want once", p.GetId(), cu.name, credits)
	}
	return p, settledEvent(ctx, p, cu, payerIBAN, to)
}

// settledEvent reads payments' topic from its start, with the AML service's
// certificate (a consumer of the topic) but no consumer group, so it does not
// disturb AML, and checks the payment's one payment.settled event.
func settledEvent(ctx context.Context, p *paymentsv1.Payment, cu *customer, ibans ...string) error {
	tc, err := mtls.ClientConfig(certs("aml"), "kafka")
	if err != nil {
		return err
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers("kafka:9092"), kgo.DialTLSConfig(tc), kgo.ConsumeTopics(store.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return err
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		fs := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("no payment.settled event for payment %s on %s", p.GetId(), store.Topic)
		}
		if errs := fs.Errors(); len(errs) > 0 {
			return fmt.Errorf("kafka %s: %w", store.Topic, errs[0].Err)
		}
		for _, rec := range fs.Records() {
			if string(rec.Key) != p.GetId() {
				continue
			}
			var env eventsv1.Envelope
			if err := proto.Unmarshal(rec.Value, &env); err != nil {
				return fmt.Errorf("event envelope: %w", err)
			}
			var ev eventsv1.PaymentSettled
			if err := env.GetPayload().UnmarshalTo(&ev); err != nil {
				return fmt.Errorf("event payload: %w", err)
			}
			outf("kafka %s: %s event %s, %s %s, creditor account %s, debtor at another bank (keyed reference)\n", store.Topic, env.GetEventType(), env.GetEventId(),
				aed(ev.GetAmountMinor()), ev.GetCurrency(), ev.GetCreditor().GetAccountId())
			if env.GetEventType() != store.TypePaymentSettled || ev.GetPaymentId() != p.GetId() || ev.GetAmountMinor() != p.GetAmountMinor() ||
				ev.GetCreditor().GetCustomerId() != cu.id || ev.GetCreditor().GetAccountId() != cu.account ||
				ev.GetDebtor().GetExternalRef() == "" || ev.GetDebtor().GetCustomerId() != "" {
				return fmt.Errorf("payment %s: the event does not say what was credited: %v", p.GetId(), &ev)
			}
			for _, s := range append(ibans, inboundPayer) {
				if bytes.Contains(rec.Value, []byte(s)) {
					return fmt.Errorf("payment %s: the event carries an IBAN or the payer's name", p.GetId())
				}
			}
			return nil
		}
	}
}

// fund has the other bank pay each customer over the rail, in name order, and
// remembers the payments for recon.
func fund(ctx context.Context, c clients, st *State, funding map[*customer]int64) error {
	for _, cu := range sortedByName(funding) {
		p, err := receive(ctx, c, cu, funding[cu], st.BusinessDate)
		if err != nil {
			return err
		}
		st.Inbound = append(st.Inbound, inboundPayment{UETR: p.GetUetr(), PaymentID: p.GetId(), Minor: p.GetAmountMinor()})
		st.PaymentIDs = append(st.PaymentIDs, p.GetId())
		st.LedgerTxns = append(st.LedgerTxns, p.GetLedgerTransactionId())
	}
	return nil
}

// sortedByName orders the funded customers by name, so the payments are sent
// in the same order every run.
func sortedByName(m map[*customer]int64) []*customer {
	out := make([]*customer, 0, len(m))
	for cu := range m {
		out = append(out, cu)
	}
	slices.SortFunc(out, func(a, b *customer) int { return strings.Compare(a.name, b.name) })
	return out
}

// unknownIBAN has the other bank pay an IBAN with Mizan's bank code that no
// account has: payments must send the money back (pacs.004 AC01) and post
// nothing.
func unknownIBAN(ctx context.Context, c clients, st *State, settlement string) error {
	const minor = 12_345
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return err
	}
	// Customers' account numbers come from a sequence, far below this.
	to, err := iban.New("AE", iban.MizanBankCode, fmt.Sprintf("9999999999%06d", n.Int64()))
	if err != nil {
		return err
	}
	step("rail pacs.008 (as otherbank): %s AED -> %s, an IBAN no account has", aed(minor), to.Masked())
	uetr, _, err := sendInbound(ctx, to.Electronic(), "Smoke unknown", minor)
	if err != nil {
		return err
	}
	var t *rail.TransferView
	err = poll(ctx, 45*time.Second, 300*time.Millisecond, func() (bool, string, error) {
		var views []rail.TransferView
		if err := call(ctx, http.MethodGet, railControl+"/transfers", nil, &views); err != nil {
			return false, "", err
		}
		for i := range views {
			if views[i].UETR == uetr {
				t = &views[i]
			}
		}
		return t != nil && t.Returned != 0, "the rail has no return of " + uetr, nil
	})
	if err != nil {
		return err
	}
	outf("rail: transfer %s settled, then returned by Mizan: pacs.004 %s, %s AED\n", uetr, t.ReturnReason, aed(t.Returned))
	if t.ReturnReason != "AC01" || t.Returned != minor {
		return fmt.Errorf("unknown IBAN: returned %s with %s, want %s with AC01", aed(t.Returned), t.ReturnReason, aed(minor))
	}

	// Payments' record, as reconciliation may read it: rejected, no ledger id.
	conn, err := dial("recon", "payments:9090", "payments")
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	r, err := paymentsv1.NewPaymentServiceClient(conn).ListPaymentsForReconciliation(actor(ctx, "x-mizan-actor", "system:smoke"),
		&paymentsv1.ListPaymentsForReconciliationRequest{Uetrs: []string{uetr}})
	if err != nil {
		return fmt.Errorf("ListPaymentsForReconciliation: %w", err)
	}
	if len(r.GetPayments()) != 1 {
		return fmt.Errorf("unknown IBAN: payments has %d records of %s, want 1", len(r.GetPayments()), uetr)
	}
	p := r.GetPayments()[0]
	outf("payment %s kind=%s state=%s ledger txn=%q suspense txn=%q\n", p.GetId(), p.GetKind(), p.GetState(),
		p.GetLedgerTransactionId(), p.GetLedgerSuspenseTransactionId())
	if p.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED || p.GetLedgerTransactionId() != "" || p.GetLedgerSuspenseTransactionId() != "" {
		return errors.New("unknown IBAN: the payment is not rejected without a posting")
	}
	// And the ledger's: any posting would be on the rail settlement account,
	// newest first.
	es, err := c.ledger.ListEntries(actor(ctx, "x-mizan-actor", "system:smoke"),
		&ledgerv1.ListEntriesRequest{AccountId: settlement, PageSize: 500})
	if err != nil {
		return fmt.Errorf("ListEntries: %w", err)
	}
	for _, it := range es.GetItems() {
		if it.GetExternalRef() == p.GetId() {
			return fmt.Errorf("unknown IBAN: the ledger posted %s for payment %s", it.GetTransactionId(), p.GetId())
		}
	}
	outf("ledger: nothing posted for it on the rail settlement account\n")
	st.Returned = inboundPayment{UETR: uetr, PaymentID: p.GetId(), Minor: minor}
	st.PaymentIDs = append(st.PaymentIDs, p.GetId())
	return nil
}
