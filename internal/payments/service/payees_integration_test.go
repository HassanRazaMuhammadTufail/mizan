package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
)

func (e *env) payeeIBAN(t *testing.T) string {
	t.Helper()
	ib, err := iban.New("AE", "033", fmt.Sprintf("%016d", 9_000_000+e.n.Add(1)))
	if err != nil {
		t.Fatal(err)
	}
	return ib.Electronic()
}

func addReq(key string, cid uuid.UUID, ib, name string) *paymentsv1.AddPayeeRequest {
	return &paymentsv1.AddPayeeRequest{IdempotencyKey: key, CustomerId: cid.String(), Iban: ib, Name: name, AgentBic: otherBIC}
}

func TestPayees(t *testing.T) {
	e := newOutboundEnv(t)
	ctx := context.Background()
	cid, acct := e.customer(t, true, 500_00)
	var ibans []string

	t.Run("add a clear payee: masked, screened, idempotent, paid", func(t *testing.T) {
		ib := e.payeeIBAN(t)
		ibans = append(ibans, ib)
		// Spaces in the IBAN and around the name are accepted.
		printed := ib[:4] + " " + ib[4:8] + " " + ib[8:]
		r, err := e.client.AddPayee(asCustomer(cid), addReq("payee-1", cid, printed, "  Omar   Payeename Sample "))
		if err != nil {
			t.Fatal(err)
		}
		p := r.GetPayee()
		if p.GetScreening() != paymentsv1.PayeeScreening_PAYEE_SCREENING_CLEAR || p.GetNameMasked() != "O*** P*** S***" ||
			p.GetIbanMasked() != ib[:4]+"****"+ib[len(ib)-4:] || p.GetAgentBic() != otherBIC || r.GetReplayed() ||
			!p.GetAvailableAt().AsTime().Equal(p.GetCreatedAt().AsTime()) {
			t.Fatalf("%v", r)
		}
		rr, err := e.client.AddPayee(asCustomer(cid), addReq("payee-1", cid, printed, "  Omar   Payeename Sample "))
		if err != nil || !rr.GetReplayed() || rr.GetPayee().GetId() != p.GetId() {
			t.Fatalf("replay %v %v", rr, err)
		}
		_, err = e.client.AddPayee(asCustomer(cid), addReq("payee-1", cid, ib, "Someone Else"))
		wantReason(t, err, codes.InvalidArgument, paymentsv1.ErrorReason_ERROR_REASON_IDEMPOTENCY_KEY_REUSED)
		_, err = e.client.AddPayee(asCustomer(cid), addReq("payee-1b", cid, ib, "Omar Payeename Sample"))
		wantReason(t, err, codes.AlreadyExists, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_ALREADY_EXISTS)
		if paymentserr.Info(err).GetMetadata()["payee_id"] != p.GetId() {
			t.Fatalf("metadata %v", paymentserr.Info(err).GetMetadata())
		}
		out, err := e.client.CreateOutboundPayment(asCustomer(cid), outReq("pay-new-payee", cid, acct, uuid.MustParse(p.GetId()), 10_00))
		if err != nil {
			t.Fatal(err)
		}
		e.waitState(t, out.GetPayment().GetId(), paymentsv1.PaymentState_PAYMENT_STATE_SETTLED)
	})

	t.Run("cooling-off: a new payee cannot be paid yet", func(t *testing.T) {
		e.svc.coolOff = time.Hour
		defer func() { e.svc.coolOff = 0 }()
		ib := e.payeeIBAN(t)
		r, err := e.client.AddPayee(asCustomer(cid), addReq("payee-cool", cid, ib, "Huda Coolingoff Sample"))
		if err != nil {
			t.Fatal(err)
		}
		if d := r.GetPayee().GetAvailableAt().AsTime().Sub(r.GetPayee().GetCreatedAt().AsTime()); d != time.Hour {
			t.Fatalf("available after %s", d)
		}
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("pay-cool", cid, acct, uuid.MustParse(r.GetPayee().GetId()), 10_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_COOLING_OFF)
		md := paymentserr.Info(err).GetMetadata()
		if md["payment_id"] == "" || md["available_at"] == "" {
			t.Fatalf("metadata %v", md)
		}
		if g := e.get(t, md["payment_id"]); g.GetState() != paymentsv1.PaymentState_PAYMENT_STATE_REJECTED ||
			g.GetRejectReason() != "payee_cooling_off" || g.GetLedgerHoldId() != "" {
			t.Fatalf("%v", g)
		}
	})

	t.Run("potential match: saved pending review, cannot be paid", func(t *testing.T) {
		r, err := e.client.AddPayee(asCustomer(cid), addReq("payee-pot", cid, e.payeeIBAN(t), potentialSender))
		if err != nil {
			t.Fatal(err)
		}
		if r.GetPayee().GetScreening() != paymentsv1.PayeeScreening_PAYEE_SCREENING_PENDING_REVIEW {
			t.Fatalf("%v", r)
		}
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("pay-pot", cid, acct, uuid.MustParse(r.GetPayee().GetId()), 10_00))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_SCREENED)
	})

	t.Run("match: refused without a reason, never listed, replayed", func(t *testing.T) {
		ib := e.payeeIBAN(t)
		ibans = append(ibans, ib)
		_, err := e.client.AddPayee(asCustomer(cid), addReq("payee-match", cid, ib, listedSender))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_REFUSED)
		if strings.Contains(err.Error(), "sanction") {
			t.Fatalf("the refusal says why: %v", err)
		}
		_, err = e.client.AddPayee(asCustomer(cid), addReq("payee-match", cid, ib, listedSender))
		wantReason(t, err, codes.FailedPrecondition, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_REFUSED)
		l, err := e.client.ListPayees(asCustomer(cid), &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range l.GetPayees() {
			if p.GetIbanMasked() == ib[:4]+"****"+ib[len(ib)-4:] {
				t.Fatal("a refused payee is listed")
			}
		}
		// Compliance keeps the record: screened confirmed_match, deleted.
		var st string
		var deleted bool
		if err := e.pdb.Super.QueryRow(ctx, `SELECT screening_status::text, deleted_at IS NOT NULL FROM payments.payees
			WHERE customer_id = $1 AND iban = $2`, cid, ib).Scan(&st, &deleted); err != nil || st != "confirmed_match" || !deleted {
			t.Fatalf("%s %v %v", st, deleted, err)
		}
	})

	t.Run("validation", func(t *testing.T) {
		mizan, _ := iban.New("AE", iban.MizanBankCode, "0000000000000042")
		good := e.payeeIBAN(t)
		bad := good[:len(good)-1] + string("0123456789"[(int(good[len(good)-1]-'0')+1)%10])
		for name, r := range map[string]*paymentsv1.AddPayeeRequest{
			"checksum":   addReq("v1", cid, bad, "A Name"),
			"not UAE":    addReq("v2", cid, "GB82WEST12345698765432", "A Name"),
			"Mizan IBAN": addReq("v3", cid, mizan.Electronic(), "A Name"),
			"no name":    addReq("v4", cid, good, "   "),
			"bad BIC":    {IdempotencyKey: "v5", CustomerId: cid.String(), Iban: good, Name: "A Name", AgentBic: "nope"},
			"no letters": addReq("v6", cid, good, "!!! ---"),
		} {
			if _, err := e.client.AddPayee(asCustomer(cid), r); paymentserr.Info(err).GetReason() != "INVALID_REQUEST" {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("another customer's payees are invisible; staff read", func(t *testing.T) {
		other, _ := e.customer(t, true, 0)
		mine, err := e.client.ListPayees(asCustomer(cid), &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
		if err != nil || len(mine.GetPayees()) < 3 {
			t.Fatalf("%v %v", mine, err)
		}
		theirs, err := e.client.ListPayees(asCustomer(other), &paymentsv1.ListPayeesRequest{CustomerId: other.String()})
		if err != nil || len(theirs.GetPayees()) != 0 {
			t.Fatalf("%v %v", theirs, err)
		}
		_, err = e.client.ListPayees(asCustomer(other), &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_MISMATCH)
		_, err = e.client.DeletePayee(asCustomer(other), &paymentsv1.DeletePayeeRequest{CustomerId: other.String(),
			PayeeId: mine.GetPayees()[0].GetId()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND)
		// The customer id as the actor is not a login subject (#123), and a
		// subject bound to nobody has no payees to add, list or delete.
		for _, actor := range []string{"customer:" + cid.String(), "customer:login-nobody"} {
			ctx := callAs(API, actor, "mobile-app")
			_, err = e.client.ListPayees(ctx, &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
			wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
			_, err = e.client.AddPayee(ctx, addReq("payee-unbound", cid, e.payeeIBAN(t), "A Name"))
			wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
			_, err = e.client.DeletePayee(ctx, &paymentsv1.DeletePayeeRequest{CustomerId: cid.String(), PayeeId: mine.GetPayees()[0].GetId()})
			wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_CUSTOMER_NOT_FOUND)
		}
		staff, err := e.client.ListPayees(callAs(Console, "user:staff1", ""), &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
		if err != nil || len(staff.GetPayees()) != len(mine.GetPayees()) {
			t.Fatalf("%v %v", staff, err)
		}
		_, err = e.client.AddPayee(callAs(Console, "user:staff1", ""), addReq("staff-add", cid, e.payeeIBAN(t), "A Name"))
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED)
		_, err = e.client.DeletePayee(callAs(Console, "user:staff1", ""), &paymentsv1.DeletePayeeRequest{CustomerId: cid.String(),
			PayeeId: mine.GetPayees()[0].GetId()})
		wantReason(t, err, codes.PermissionDenied, paymentsv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED)
	})

	t.Run("delete: gone from the list, idempotent, cannot be paid", func(t *testing.T) {
		r, err := e.client.AddPayee(asCustomer(cid), addReq("payee-del", cid, e.payeeIBAN(t), "Saeed Deleteme Sample"))
		if err != nil {
			t.Fatal(err)
		}
		pid := r.GetPayee().GetId()
		for i := 0; i < 2; i++ {
			d, err := e.client.DeletePayee(asCustomer(cid), &paymentsv1.DeletePayeeRequest{CustomerId: cid.String(), PayeeId: pid})
			if err != nil || d.GetPayee().GetId() != pid {
				t.Fatalf("delete %d: %v %v", i, d, err)
			}
		}
		l, _ := e.client.ListPayees(asCustomer(cid), &paymentsv1.ListPayeesRequest{CustomerId: cid.String()})
		for _, p := range l.GetPayees() {
			if p.GetId() == pid {
				t.Fatal("deleted payee listed")
			}
		}
		_, err = e.client.CreateOutboundPayment(asCustomer(cid), outReq("pay-deleted", cid, acct, uuid.MustParse(pid), 10_00))
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND)
		_, err = e.client.DeletePayee(asCustomer(cid), &paymentsv1.DeletePayeeRequest{CustomerId: cid.String(), PayeeId: uuid.NewString()})
		wantReason(t, err, codes.NotFound, paymentsv1.ErrorReason_ERROR_REASON_PAYEE_NOT_FOUND)
	})

	t.Run("no names or IBANs in the logs", func(t *testing.T) {
		logs := e.logs.String()
		if !strings.Contains(logs, "payee added") {
			t.Fatal("no payee logs captured")
		}
		for _, secret := range append(ibans, "Payeename", "Coolingoff", "Deleteme", "Tarvekh", "Belqadir") {
			if strings.Contains(logs, secret) {
				t.Errorf("logs contain %q", secret)
			}
		}
	})
}
