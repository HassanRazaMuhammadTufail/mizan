package service

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	customerssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	customersstore "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls/mtlstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// tlsCustomers is a customers service as cmd/customers serves it (mutual
// TLS, the caller from its certificate, the policy table) over the
// environment's customers database, which can be stopped and started again on
// the same address.
type tlsCustomers struct {
	ca   *mtlstest.CA
	svc  *customerssvc.Service
	log  *slog.Logger
	addr string
	srv  *customerssvc.Server
	logs *syncBuffer
}

func newTLSCustomers(t *testing.T, e *env) *tlsCustomers {
	t.Helper()
	c := &tlsCustomers{ca: e.rail.ca, addr: "127.0.0.1:0", logs: &syncBuffer{}}
	c.log = logging.New(c.logs, "customers", slog.LevelDebug)
	st, err := customersstore.New(e.cdb.App)
	if err != nil {
		t.Fatal(err)
	}
	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(customerstest.RepoRoot(t), "internal", "screening", "testdata")
	lists, err := customerssvc.LoadLists(customerssvc.ListFiles{UN: filepath.Join(dir, "un_list.xml"),
		PEP: filepath.Join(dir, "pep.csv")}, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	// ResolveAccount asks neither the ledger nor the ID verifier.
	if c.svc, err = customerssvc.New(customerssvc.Deps{Store: st, Kyc: st, Screening: st, Changes: st, Pii: st, Lists: lists,
		Ledger: unusedLedger{}, Verifier: customerssvc.MockIDVerifier{}, Sealer: ciph, Hasher: keys,
		Identity: customerssvc.CertIdentity{CustomerTokens: testIDP.Verifier(testIssuer)}, Logger: c.log}); err != nil {
		t.Fatal(err)
	}
	c.start(t)
	t.Cleanup(c.stop)
	return c
}

type unusedLedger struct{ customerssvc.Ledger }

func (c *tlsCustomers) start(t *testing.T) {
	t.Helper()
	scfg, err := mtls.ServerConfig(c.ca.Issue("customers"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", c.addr)
	if err != nil {
		t.Fatal(err)
	}
	c.addr = ln.Addr().String()
	c.srv = customerssvc.NewGRPCServer(c.svc, customerssvc.ServerOptions{Credentials: credentials.NewTLS(scfg),
		Policy: customerssvc.CustomersPolicy(), Caller: customerssvc.CertService, Logger: c.log})
	go func(s *customerssvc.Server) { _ = s.Serve(ln) }(c.srv)
}

func (c *tlsCustomers) stop() { c.srv.Server.Stop() }

// client is payments' customers client with the certificate of service.
func (c *tlsCustomers) client(t *testing.T, service string) *customersclient.Client {
	t.Helper()
	cfg, err := mtls.ClientConfig(c.ca.Issue(service), "customers")
	if err != nil {
		t.Fatal(err)
	}
	cl, conn, err := customersclient.Dial(c.addr, credentials.NewTLS(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return cl
}

// TestInboundWithCustomersOverMTLS is the inbound payment with the account
// resolver cmd/payments ships, against the real customers service over
// mutual TLS: credited, returned, left alone while customers is really down
// and then credited exactly once, and delivered many times but credited once.
func TestInboundWithCustomersOverMTLS(t *testing.T) {
	e := newOutboundEnv(t)
	ctx := context.Background()
	cust := newTLSCustomers(t, e)
	e.svc.accounts = NewAccountResolver(cust.client(t, "payments")) // before any inbound payment
	var ibans []string
	send := func(t *testing.T, creditor string, amount int64) iso20022.CreditTransfer {
		ct := e.inbound(t, creditor, clearSender, amount)
		ibans = append(ibans, creditor, ct.Debtor.IBAN)
		e.sendViaRail(t, ct)
		return ct
	}
	lookups := func(outcome string) int {
		var n int
		if err := e.cdb.Super.QueryRow(ctx, `SELECT count(*) FROM customers.audit_log WHERE action = 'pii.account_resolved'
			AND service = 'payments' AND details->>'outcome' = $1`, outcome).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("credited; eight more deliveries credit nothing", func(t *testing.T) {
		cid, acct := e.customer(t, true, 0)
		ct := send(t, e.ibanOf(t, acct), 210_00)
		p := e.waitUETR(t, ct.UETR, store.StateSettled)
		if p.CustomerID.Bytes != cid || p.CreditorAccountID.Bytes != acct || e.balance(t, acct) != 210_00 || lookups("resolved") != 1 {
			t.Fatalf("%+v balance %d lookups %d", p, e.balance(t, acct), lookups("resolved"))
		}
		body, err := iso20022.BuildCreditTransfer(ct)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make([]string, 8)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, b := e.deliver(t, "pacs.008", body)
				results[i] = fmt.Sprint(code, " ", b)
			}()
		}
		wg.Wait()
		for _, r := range results {
			if r != "200 credited" {
				t.Fatalf("redelivery answered %q", r)
			}
		}
		if e.countByUETR(t, ct.UETR) != 1 || e.postings(t, p.ID.String()) != 1 || e.balance(t, acct) != 210_00 {
			t.Fatal("credited more than once")
		}
	})

	t.Run("an IBAN nobody has is returned, AC01", func(t *testing.T) {
		unknown, err := iban.New("AE", iban.MizanBankCode, "0000009999999997")
		if err != nil {
			t.Fatal(err)
		}
		ct := send(t, unknown.Electronic(), 15_00)
		p := e.waitUETR(t, ct.UETR, store.StateRejected)
		if e.inboundReturn(t, p.ID).ReasonCode != "AC01" || e.postings(t, p.ID.String()) != 0 || lookups("account_not_found") != 1 {
			t.Fatalf("%+v", p)
		}
	})

	t.Run("customers down: nothing decided or returned; back up: credited once", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		creditor := e.ibanOf(t, acct)
		cust.stop()
		ct := send(t, creditor, 90_00)
		p := e.waitUETR(t, ct.UETR, store.StateCreated)
		// Recovery while customers is still down changes nothing either.
		e.recoverNow(t)
		p = e.waitUETR(t, ct.UETR, store.StateCreated)
		if p.ScreeningStatus.Valid || e.balance(t, acct) != 0 || e.postings(t, p.ID.String()) != 0 {
			t.Fatalf("decided while customers was down: %+v", p)
		}
		var returns int
		if err := e.pdb.Super.QueryRow(ctx, `SELECT count(*) FROM payments.inbound_returns WHERE payment_id = $1`, p.ID).Scan(&returns); err != nil {
			t.Fatal(err)
		}
		if x, _ := e.rail.rail.Transfer(ct.UETR); returns != 0 || x.Returned != 0 {
			t.Fatal("an outage returned a customer's money")
		}
		cust.start(t)
		// The client reconnects with a backoff of its own.
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			e.recoverNow(t)
			q, err := e.store.GetPayment(ctx, db.Identity{Service: "payments", Actor: "system:test"}, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if q.State == store.StateSettled {
				break
			}
			if q.State != store.StateCreated || time.Now().After(deadline) {
				t.Fatalf("after the outage: %s", q.State)
			}
		}
		e.recoverNow(t)
		if e.balance(t, acct) != 90_00 || e.postings(t, p.ID.String()) != 1 {
			t.Fatalf("balance %d, %d postings; want one credit", e.balance(t, acct), e.postings(t, p.ID.String()))
		}
	})

	t.Run("another service's certificate is refused, which is not 'no such account'", func(t *testing.T) {
		_, acct := e.customer(t, true, 0)
		_, err := NewAccountResolver(cust.client(t, "otherbank")).ResolveAccount(ctx, RailActor, e.ibanOf(t, acct))
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%v", err)
		}
	})

	for name, logs := range map[string]string{"payments": e.logs.String(), "customers": cust.logs.String()} {
		if logs == "" {
			t.Fatalf("no %s logs captured", name)
		}
		for _, secret := range append(ibans, clearSender, inRef) {
			if strings.Contains(logs, secret) {
				t.Errorf("%s logs contain %q", name, secret)
			}
		}
	}
}
