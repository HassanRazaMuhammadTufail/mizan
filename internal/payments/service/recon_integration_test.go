package service

import (
	"context"
	"log/slog"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
)

// Never to be seen in a reconciliation response.
const (
	reconCounterpartyName = "Omar Reconsample"
	reconReference        = "Invoice 77 for Omar"
)

// reconRow is a payments row written as the superuser past the triggers
// (session_replication_role = replica), as the recon integration test does:
// the CHECK constraints still hold, so every row has a shape the service
// could have produced.
type reconRow struct {
	id                   uuid.UUID
	kind, state, uetr    string
	original             uuid.UUID
	amount               int64
	txn, hold            uuid.UUID
	withEvent            bool // a payment_events row to settled
	counterpartyIBAN     string
	creditorIBAN, reason string
}

func insertReconRow(ctx context.Context, t *testing.T, pdb paymentstest.DB, r reconRow) {
	t.Helper()
	nul := func(u uuid.UUID) any {
		if u == uuid.Nil {
			return nil
		}
		return u
	}
	str := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	cust, acct := uuid.New(), uuid.New()
	var customer, debtor, creditor, payee, cpIBAN, cpName, cpBIC, e2e, rrc, rail, remit, crIBAN, scr, scrList any
	switch r.kind {
	case "internal":
		customer, debtor, creditor, remit = cust, acct, uuid.New(), reconReference
	case "outbound":
		customer, debtor, payee = cust, acct, uuid.New()
		cpIBAN, cpName, cpBIC, e2e, remit = r.counterpartyIBAN, reconCounterpartyName, "FKRLAEA0XXX", "E2E"+r.uetr[:8], reconReference
		if r.state == "settled" || r.state == "returned" {
			rail = "ACSC"
		}
	case "inbound":
		cpIBAN, cpName, cpBIC, e2e, remit, crIBAN = r.counterpartyIBAN, reconCounterpartyName, "FKRLAEA0XXX", "E2E"+r.uetr[:8], reconReference, r.creditorIBAN
		if r.state == "settled" || r.state == "returned" {
			customer, creditor, scr, scrList = cust, acct, "clear", "test-list-1"
		}
	case "return":
		customer, creditor, rrc = cust, acct, "AC01"
	}
	err := pgx.BeginFunc(ctx, pdb.Super, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO payments.payments (id, kind, state, amount_minor, currency, customer_id, debtor_account_id,
			  creditor_account_id, payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic, uetr,
			  end_to_end_id, original_payment_id, return_reason_code, ledger_hold_id, ledger_txn_id, rail_status,
			  reason, remittance_info, creditor_iban, screening_status, screening_list_version, created_service, created_actor)
			VALUES ($1, $2, $3, $4, 'AED', $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23,
			  'payments', 'system:test')`,
			r.id, r.kind, r.state, r.amount, customer, debtor, creditor, payee, cpIBAN, cpName, cpBIC, str(r.uetr), e2e,
			nul(r.original), rrc, nul(r.hold), nul(r.txn), rail, str(r.reason), remit, crIBAN, scr, scrList); err != nil {
			return err
		}
		if r.withEvent {
			_, err := tx.Exec(ctx, `INSERT INTO payments.payment_events (payment_id, from_state, to_state, service, actor)
				VALUES ($1, 'created', 'settled', 'payments', 'system:test')`, r.id)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert %s payment: %v", r.kind, err)
	}
}

// nilLedger and nilCustomers satisfy New; the reconciliation read calls
// neither.
type (
	nilLedger    struct{ Ledger }
	nilCustomers struct{ Customers }
)

func reconAs(svc string) context.Context {
	// A client id too, so the api caller is refused by the RPC check and
	// not first for a missing header.
	return metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(ServiceHeader, svc, ActorHeader, "system:recon", ClientIDHeader, "recon-test"))
}

func TestIntegrationListPaymentsForReconciliation(t *testing.T) {
	pdb := paymentstest.New(t)
	ctx := context.Background()
	pst, err := store.New(pdb.App, store.WithCounterpartyKey(paymentstest.RefKey))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(Deps{Store: pst, Ledger: nilLedger{}, Customers: nilCustomers{}, Identity: MetadataIdentity{},
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	cpIBAN, err := iban.New("AE", "033", "0000000000004242")
	if err != nil {
		t.Fatal(err)
	}
	mizanIBAN, err := iban.New("AE", iban.MizanBankCode, "0000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	newUETR := func() string {
		u, err := iso20022.NewUETR()
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	row := func(kind, state string, amount int64) reconRow {
		r := reconRow{id: uuid.New(), kind: kind, state: state, amount: amount, counterpartyIBAN: cpIBAN.Electronic()}
		if kind == "outbound" || kind == "inbound" {
			r.uetr = newUETR()
		}
		if kind == "inbound" {
			r.creditorIBAN = mizanIBAN.Electronic()
		}
		if state == "settled" || state == "returned" {
			r.txn = uuid.New()
			if kind == "outbound" {
				r.hold = uuid.New()
			}
		}
		if kind == "inbound" && state == "rejected" {
			r.reason = "account_not_found"
		}
		return r
	}

	// Asked for by UETR: eight outbound and inbound payments. One outbound
	// was returned: its return (not asked for) must come too.
	var byUETR []reconRow
	for i := range 8 {
		k := "inbound"
		if i%2 == 0 {
			k = "outbound"
		}
		byUETR = append(byUETR, row(k, "settled", int64(1000+i)))
	}
	byUETR[0].state, byUETR[0].withEvent = "returned", true
	ret0 := row("return", "settled", 1000)
	ret0.original = byUETR[0].id
	// Asked for by id: a return whose original (not asked for) must come.
	orig1 := row("outbound", "returned", 2000)
	ret1 := row("return", "settled", 2000)
	ret1.original = orig1.id
	rejected := row("inbound", "rejected", 3000)
	// Never asked for, linked to nothing asked for: must not come.
	noise := []reconRow{row("outbound", "settled", 9), row("inbound", "settled", 9), row("internal", "settled", 9)}
	noiseRet := row("return", "settled", 9)
	noiseRet.original = noise[0].id
	noise[0].state = "returned"

	for _, r := range append(append(append([]reconRow{}, byUETR...), orig1, rejected), noise...) {
		insertReconRow(ctx, t, pdb, r)
	}
	for _, r := range []reconRow{ret0, ret1, noiseRet} {
		insertReconRow(ctx, t, pdb, r)
	}

	uetrs := []string{rejected.uetr, "00000000-0000-4000-8000-000000000000"} // one nobody has
	for _, r := range byUETR {
		uetrs = append(uetrs, r.uetr)
	}
	ids := []string{ret1.id.String(), "not-a-uuid", uuid.NewString()}
	want := map[string]bool{ret0.id.String(): true, orig1.id.String(): true, ret1.id.String(): true, rejected.id.String(): true}
	for _, r := range byUETR {
		want[r.id.String()] = true
	}

	// all reads every page at size, checking order and that no payment
	// comes twice.
	all := func(t *testing.T, size int32) []*paymentsv1.ReconPayment {
		t.Helper()
		var out []*paymentsv1.ReconPayment
		tok, pages := "", 0
		for {
			resp, err := svc.ListPaymentsForReconciliation(reconAs(Recon), &paymentsv1.ListPaymentsForReconciliationRequest{
				Uetrs: uetrs, PaymentIds: ids, PageSize: size, PageToken: tok})
			if err != nil {
				t.Fatal(err)
			}
			pages++
			if size > 0 && len(resp.GetPayments()) > int(size) {
				t.Fatalf("page of %d at size %d", len(resp.GetPayments()), size)
			}
			out = append(out, resp.GetPayments()...)
			if tok = resp.GetNextPageToken(); tok == "" {
				break
			}
			if pages > 50 {
				t.Fatal("pagination does not end")
			}
		}
		seen := map[string]bool{}
		for i, p := range out {
			if seen[p.GetId()] {
				t.Fatalf("payment %s returned twice", p.GetId())
			}
			seen[p.GetId()] = true
			if i > 0 && uuid.MustParse(out[i-1].GetId()).String() >= p.GetId() {
				t.Fatalf("not in id order at %d", i)
			}
		}
		return out
	}

	var one []*paymentsv1.ReconPayment
	t.Run("exactly the asked-for payments and their linkage, at every page size", func(t *testing.T) {
		for _, size := range []int32{0, 1, 2, 3, 5, 11, 12, 500} {
			got := all(t, size)
			ids := map[string]bool{}
			for _, p := range got {
				ids[p.GetId()] = true
			}
			if len(got) != len(want) || !maps.Equal(ids, want) {
				t.Fatalf("size %d: got %d payments, want %d", size, len(got), len(want))
			}
			if size == 0 {
				one = got
			}
		}
	})

	t.Run("fields are what matching needs", func(t *testing.T) {
		by := map[string]*paymentsv1.ReconPayment{}
		for _, p := range one {
			by[p.GetId()] = p
		}
		o := by[byUETR[0].id.String()]
		if o.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_OUTBOUND || o.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_RETURNED ||
			o.GetUetr() != byUETR[0].uetr || o.GetAmountMinor() != 1000 || o.GetCurrency() != "AED" ||
			o.GetLedgerHoldId() != byUETR[0].hold.String() || o.GetLedgerTransactionId() != byUETR[0].txn.String() ||
			o.GetEndToEndId() != "E2E"+byUETR[0].uetr[:8] || o.GetCreatedAt() == nil || o.GetSettledAt() == nil {
			t.Errorf("outbound %v", o)
		}
		r := by[ret0.id.String()]
		if r.GetKind() != paymentsv1.PaymentKind_PAYMENT_KIND_RETURN || r.GetOriginalPaymentId() != byUETR[0].id.String() || r.GetUetr() != "" {
			t.Errorf("return %v", r)
		}
		if by[rejected.id.String()].GetSettledAt() != nil || by[byUETR[1].id.String()].GetSettledAt() != nil {
			t.Error("settled_at without a settled event")
		}
	})

	t.Run("no personal data in the response", func(t *testing.T) {
		// The message itself: no field that could carry a name, IBAN,
		// customer, account, BIC or payer-written text.
		forbidden := regexp.MustCompile(`iban|name|customer|account|remittance|reference|counterparty|bic|payee|reason`)
		fields := (&paymentsv1.ReconPayment{}).ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			f := fields.Get(i)
			if forbidden.MatchString(string(f.Name())) {
				t.Errorf("ReconPayment has field %s", f.Name())
			}
			if f.Kind() == protoreflect.MessageKind && f.Message().FullName() != "google.protobuf.Timestamp" {
				t.Errorf("ReconPayment nests %s", f.Message().FullName())
			}
		}
		b, err := protojson.Marshal(&paymentsv1.ListPaymentsForReconciliationResponse{Payments: one})
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, v := range []string{cpIBAN.Electronic(), cpIBAN.Electronic()[len(cpIBAN.Electronic())-4:] + `"`, mizanIBAN.Electronic(),
			reconCounterpartyName, "Omar", reconReference, "FKRLAEA0XXX"} {
			if strings.Contains(s, v) {
				t.Errorf("response contains %q", v)
			}
		}
	})

	t.Run("refused for every caller but recon", func(t *testing.T) {
		for _, caller := range []string{API, Console, Prove, "staffapi", "payments", "eod", "statements", "aml", "customers", "ledger"} {
			_, err := svc.ListPaymentsForReconciliation(reconAs(caller), &paymentsv1.ListPaymentsForReconciliationRequest{Uetrs: uetrs})
			wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED)
		}
		p := PaymentsPolicy()
		for _, caller := range []string{API, Console, Prove, "staffapi", "payments", "eod"} {
			if p.Allows(paymentsv1.PaymentService_ListPaymentsForReconciliation_FullMethodName, caller) {
				t.Errorf("policy allows %s", caller)
			}
		}
	})

	t.Run("bounds", func(t *testing.T) {
		many := make([]string, MaxReconKeys+1)
		for i := range many {
			many[i] = uuid.NewString()
		}
		for _, req := range []*paymentsv1.ListPaymentsForReconciliationRequest{
			{Uetrs: many}, {PaymentIds: many}, {PageSize: MaxReconPageSize + 1}, {PageSize: -1}, {PageToken: "x"},
			{PageToken: "AAAAAAAAAAAAAAAAAAAAAA"}, // the nil uuid
		} {
			_, err := svc.ListPaymentsForReconciliation(reconAs(Recon), req)
			wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_INVALID_REQUEST)
		}
		resp, err := svc.ListPaymentsForReconciliation(reconAs(Recon), &paymentsv1.ListPaymentsForReconciliationRequest{})
		if err != nil || len(resp.GetPayments()) != 0 || resp.GetNextPageToken() != "" {
			t.Fatalf("no keys: %v %v", resp, err)
		}
	})
}
