package prove

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerstest"
	custledger "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	customerssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/service"
	customersstore "github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/customersclient"
	payledger "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	paymentssvc "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/service"
	paymentsstore "github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/usertoken/usertokentest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/rail"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// serviceCertNames are the extra certificates StartEmbedded issues for the
// gate scenarios: the services' own, their callers', and the simulators'
// (rail and card network). eod, product and statements call the ledger in
// the phase 8 scenario; cards is the issuer name cardnet requires (phase 7);
// aml and staffapi are the phase 5 and 6 services; recon reconciles in the
// phase 8 midnight scenario.
var serviceCertNames = []string{"customers", "onboarding", "console", "api", "simulators", "eod", "product", "statements", "cards",
	"aml", "staffapi", "recon"}

// Rail participants in the phase 3 scenarios.
const (
	// customerIssuer is the iss of the harness's customer identity provider,
	// the demo's (deploy/kong/customer-token.sh).
	customerIssuer = "mizan-customer-idp-demo"

	mizanBIC = "MIZNAEA0XXX"
	otherBIC = "FKRLAEA0XXX"
	// gateLease is the payments service's lease: short, so a retry after a
	// "crash" and a recovery pass can take a payment over within seconds.
	gateLease = 2 * time.Second
)

// Services are the customers and payments services, built from their public
// constructors and run in process next to the embedded ledger: each on its
// own migrated database in the same Postgres, behind mutual TLS with its
// production policy and certificate identity, with the rail simulator
// between payments and "another bank". The harness drives them only over
// gRPC, plus RecoverStale (the recovery job's entry point) and the payee
// store (payees have no RPC yet; P3.7).
type Services struct {
	cust map[string]customersv1.CustomerServiceClient // by calling service
	pay  map[string]paymentsv1.PaymentServiceClient   // by calling service
	// Ledger clients as the harness's two identities.
	ledgerAdmin, ledgerMoney ledgerv1.LedgerServiceClient

	CustomersSvc *customerssvc.Service
	PaymentsSvc  *paymentssvc.Service
	payStore     *paymentsstore.Store
	Rail         *rail.Rail
	lists        *customerssvc.Lists
	listFiles    customerssvc.ListFiles
	rejectID     map[uuid.UUID]string // MockIDVerifier.Reject

	// Read-only connections as each database's auditor role.
	LedgerAuditor, CustomersAuditor, PaymentsAuditor *pgxpool.Pool

	// holdCrash makes the payments service's next ledger hold "crash" after
	// the ledger made it.
	holdCrash *crashingLedger
	// payDeps are what the payments service was built from, for a scenario
	// that needs it with one part changed (paymentsVariant).
	payDeps paymentssvc.Deps

	settlement, funding uuid.UUID // rail position and funding source in the ledger
	seq                 atomic.Int64
	prefix              string
	// subjects maps each customer the gate created to the login subject it
	// was created (and bound) under: customer actors carry the subject, never
	// the customer id (issue #123).
	subjects  sync.Map // uuid.UUID -> string
	holdBound time.Duration

	// emb is the embedded ledger and its Postgres, for the phase 4, 7 and 8
	// scenarios, which add their own databases and processes to it.
	emb *Embedded

	// custAddr and payAddr are the customers and payments listeners, which
	// the staff API (phase 6) fronts.
	custAddr, payAddr string
	// aml is the AML service the phase 5 scenarios share: the first sets it
	// up, the second drafts and files reports from its alerts.
	aml *amlEnv
	// p8 is what the phase 8 scenarios share (gate_p8_env.go).
	p8 *p8Env
	// railURL is the rail's participant API; railGate can hold its status
	// reports back, and midnight is the business date the midnight scenario
	// runs on (gate_p8_midnight.go).
	railURL  string
	railGate callbackGate
	midnight time.Time

	// idp is the throwaway customer identity provider whose key, issuer and
	// audience customers and payments pin. Every harness client of theirs
	// sends a fresh token for the subject of each customer actor
	// (usertokentest.KongInterceptor), as Kong would.
	idp *usertokentest.Issuer
}

// crashingLedger is the payments service's ledger client, which can lose
// the answer to one CreateHold after the ledger has made the hold: from
// the payments service's side, the same as dying between the ledger call
// and recording the hold.
type crashingLedger struct {
	paymentssvc.Ledger
	armed   atomic.Bool
	crashed atomic.Int64
	// postArmed does the same to one PostTransfer (gate_p3_races.go).
	postArmed atomic.Bool
}

func (c *crashingLedger) CreateHold(ctx context.Context, actor string, h payledger.Hold) (uuid.UUID, error) {
	id, err := c.Ledger.CreateHold(ctx, actor, h)
	if err == nil && c.armed.CompareAndSwap(true, false) {
		c.crashed.Add(1)
		return uuid.Nil, status.Error(codes.Unavailable, "prove: answer lost after the ledger made the hold")
	}
	return id, err
}

// StartServices adds the customers and payments services and the rail to
// an embedded ledger.
func (e *Embedded) StartServices(ctx context.Context) (_ *Services, err error) {
	if e.ctr == nil {
		return nil, errors.New("prove: StartServices needs an embedded ledger")
	}
	s := &Services{
		cust: map[string]customersv1.CustomerServiceClient{}, pay: map[string]paymentsv1.PaymentServiceClient{},
		LedgerAuditor: e.Target.Auditor, rejectID: map[uuid.UUID]string{},
		prefix:    "g" + strings.ReplaceAll(uuid.NewString()[:8], "-", ""),
		holdBound: e.Target.HoldExpiryEvery + 2*time.Second, emb: e,
	}
	log := e.log
	if s.idp, err = usertokentest.New(); err != nil {
		return nil, err
	}
	// No certificate may assert a customer actor without the customer's
	// token, so every harness client of customers and payments sends one
	// whenever it acts for a customer, as Kong (or payments, forwarding the
	// request's token) would.
	withToken := grpc.WithUnaryInterceptor(s.idp.KongInterceptor(customerIssuer))
	ledgerCC := func(name string) (*grpc.ClientConn, error) { return e.dialTLS(e.ledgerAddr, name) }
	adm, err := ledgerCC("prove")
	if err != nil {
		return nil, err
	}
	mon, err := ledgerCC("payments")
	if err != nil {
		return nil, err
	}
	s.ledgerAdmin, s.ledgerMoney = ledgerv1.NewLedgerServiceClient(adm), ledgerv1.NewLedgerServiceClient(mon)

	// Databases: the bootstrap SQL and the migrations, as every environment
	// builds them, with a login per role for this run.
	cdb, err := e.serviceDB(ctx, "customers", "03-customers-roles.sql")
	if err != nil {
		return nil, err
	}
	pdb, err := e.serviceDB(ctx, "payments", "04-payments-roles.sql")
	if err != nil {
		return nil, err
	}
	s.CustomersAuditor, s.PaymentsAuditor = cdb.auditor, pdb.auditor

	// Customers: synthetic sanctions and PEP lists, copied so a scenario can
	// list someone and reload; an in-memory stand-in for OpenBao transit; the
	// mock ID check.
	if s.listFiles, err = e.copyLists(); err != nil {
		return nil, err
	}
	if s.lists, err = customerssvc.LoadLists(s.listFiles, screening.DefaultConfig(), screening.DefaultLimits()); err != nil {
		return nil, err
	}
	keys := customerstest.NewFakeKeys()
	ciph, err := envelope.New(keys)
	if err != nil {
		return nil, err
	}
	cst, err := customersstore.New(cdb.app)
	if err != nil {
		return nil, err
	}
	custLedgerConn, err := ledgerCC("customers")
	if err != nil {
		return nil, err
	}
	csvc, err := customerssvc.New(customerssvc.Deps{
		Store: cst, Kyc: cst, Screening: cst, Changes: cst, Pii: cst, Lists: s.lists,
		Ledger: custledger.New(ledgerv1.NewLedgerServiceClient(custLedgerConn)), Verifier: customerssvc.MockIDVerifier{Reject: s.rejectID},
		Sealer: ciph, Hasher: keys, Identity: customerssvc.CertIdentity{CustomerTokens: s.idp.Verifier(customerIssuer)}, Logger: log,
	})
	if err != nil {
		return nil, err
	}
	s.CustomersSvc = csvc
	ccfg, err := mtls.ServerConfig(e.certs["customers"])
	if err != nil {
		return nil, err
	}
	csrv := customerssvc.NewGRPCServer(csvc, customerssvc.ServerOptions{
		Credentials: credentials.NewTLS(ccfg), Policy: customerssvc.CustomersPolicy(), Caller: customerssvc.CertService, Logger: log,
	})
	custAddr, err := e.serve(ctx, func(ln net.Listener) error { return csrv.Serve(ln) }, func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		csrv.Stop(c)
	})
	if err != nil {
		return nil, err
	}
	s.custAddr = custAddr
	for _, caller := range []string{"onboarding", "console", "prove", "payments"} {
		cc, err := e.dialTLS(custAddr, caller, withToken)
		if err != nil {
			return nil, err
		}
		s.cust[caller] = customersv1.NewCustomerServiceClient(cc)
	}

	// Ledger accounts payments needs: Mizan's position at the rail, and a
	// source the harness funds customers from.
	if s.settlement, err = s.openSettlement(ctx, "aani"); err != nil {
		return nil, err
	}
	if s.funding, err = s.openSettlement(ctx, "fund"); err != nil {
		return nil, err
	}

	// The rail, calling the payments callback endpoint back over mTLS.
	var cbHandler atomic.Pointer[http.Handler]
	cbTLS, err := mtls.ServerConfig(e.certs["payments"])
	if err != nil {
		return nil, err
	}
	cb := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := cbHandler.Load()
		if h == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		s.railGate.wait(r)
		(*h).ServeHTTP(w, r)
	}))
	cb.TLS = cbTLS
	cb.Config.ErrorLog = nil
	cb.StartTLS()
	e.closers = append(e.closers, cb.Close)
	// The rail's business date only moves forward, so it starts on the day
	// before the midnight scenario's.
	if s.midnight, err = midnightDay(time.Now()); err != nil {
		return nil, err
	}
	rl, err := rail.New(rail.Config{
		Participants: []rail.Participant{
			{BIC: mizanBIC, Name: "payments", CallbackURL: cb.URL, StatementReaders: []string{"recon"}},
			{BIC: otherBIC, Name: "otherbank"},
		},
		Seed: 1, TLS: e.certs["simulators"], HangMax: 3 * time.Second, Logger: log,
		// Long enough for railGate to hold a status report over a day close.
		BusinessDate: s.midnight.AddDate(0, 0, -1), DeliveryTimeout: 2 * time.Minute,
	})
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, rl.Close)
	s.Rail = rl
	railTLS, err := mtls.ServerConfig(e.certs["simulators"])
	if err != nil {
		return nil, err
	}
	rs := httptest.NewUnstartedServer(rl.Handler())
	rs.TLS = railTLS
	rs.StartTLS()
	e.closers = append(e.closers, rs.Close)
	s.railURL = rs.URL
	rcTLS, err := mtls.ClientConfig(e.certs["payments"], "simulators")
	if err != nil {
		return nil, err
	}
	rc, err := railclient.New(rs.URL, rcTLS, time.Second)
	if err != nil {
		return nil, err
	}

	// Payments.
	// Settled outbound and inbound payments name the other bank's account
	// by a keyed reference in their payment.settled event.
	refKey := make([]byte, paymentsstore.MinCounterpartyKeyLen)
	if _, err := rand.Read(refKey); err != nil {
		return nil, err
	}
	pst, err := paymentsstore.New(pdb.app, paymentsstore.WithCounterpartyKey(refKey))
	if err != nil {
		return nil, err
	}
	s.payStore = pst
	payLedgerConn, err := ledgerCC("payments")
	if err != nil {
		return nil, err
	}
	payCustConn, err := e.dialTLS(custAddr, "payments")
	if err != nil {
		return nil, err
	}
	s.holdCrash = &crashingLedger{Ledger: payledger.New(ledgerv1.NewLedgerServiceClient(payLedgerConn))}
	s.payDeps = paymentssvc.Deps{
		Store: pst, Ledger: s.holdCrash, Customers: customersclient.New(customersv1.NewCustomerServiceClient(payCustConn)),
		Identity: paymentssvc.CertIdentity{CustomerTokens: s.idp.Verifier(customerIssuer)}, Logger: log, Lease: gateLease, CallTimeout: 30 * time.Second,
		Rail: rc, RailConfig: paymentssvc.RailConfig{BIC: mizanBIC, SettlementAccountID: s.settlement},
	}
	psvc, err := paymentssvc.New(s.payDeps)
	if err != nil {
		return nil, err
	}
	s.PaymentsSvc = psvc
	h := psvc.RailCallbackHandler("simulators")
	cbHandler.Store(&h)
	pcfg, err := mtls.ServerConfig(e.certs["payments"])
	if err != nil {
		return nil, err
	}
	psrv := paymentssvc.NewGRPCServer(psvc, paymentssvc.ServerOptions{
		Credentials: credentials.NewTLS(pcfg), Policy: paymentssvc.PaymentsPolicy(), Caller: paymentssvc.CertService, Logger: log,
	})
	payAddr, err := e.serve(ctx, func(ln net.Listener) error { return psrv.Serve(ln) }, func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		psrv.Stop(c)
	})
	if err != nil {
		return nil, err
	}
	s.payAddr = payAddr
	for _, caller := range []string{"api", "console", "prove"} {
		cc, err := e.dialTLS(payAddr, caller, withToken)
		if err != nil {
			return nil, err
		}
		s.pay[caller] = paymentsv1.NewPaymentServiceClient(cc)
	}
	return s, nil
}

// dialTLS opens a gRPC connection to addr with the named client
// certificate.
func (e *Embedded) dialTLS(addr, name string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	f, ok := e.certs[name]
	if !ok {
		return nil, fmt.Errorf("prove: no certificate for %q", name)
	}
	cfg, err := mtls.ClientConfig(f, "localhost")
	if err != nil {
		return nil, err
	}
	cc, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(cfg))}, opts...)...)
	if err != nil {
		return nil, err
	}
	e.closers = append(e.closers, func() { _ = cc.Close() })
	return cc, nil
}

// serve runs a server on a fresh localhost listener.
func (e *Embedded) serve(ctx context.Context, run func(net.Listener) error, stop func()) (string, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = run(ln) }()
	e.closers = append(e.closers, func() { stop(); <-done })
	return ln.Addr().String(), nil
}

type serviceDB struct{ app, auditor *pgxpool.Pool }

// serviceDB bootstraps a service's roles, migrates its database and opens
// pools that log in as plain members of its app and auditor groups.
func (e *Embedded) serviceDB(ctx context.Context, svc, rolesFile string) (serviceDB, error) {
	var out serviceDB
	src := filepath.Join(e.repoRoot, "deploy", "postgres", "init", rolesFile)
	if err := e.ctr.CopyFileToContainer(ctx, src, "/tmp/"+rolesFile, 0o644); err != nil {
		return out, err
	}
	code, rd, err := e.ctr.Exec(ctx, []string{"psql", "-U", "prove", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q", "-f", "/tmp/" + rolesFile})
	if err != nil {
		return out, fmt.Errorf("prove: bootstrap %s: %w", rolesFile, err)
	}
	if code != 0 {
		b, _ := io.ReadAll(rd)
		return out, fmt.Errorf("prove: bootstrap %s: psql exited %d: %s", rolesFile, code, b)
	}
	super, err := e.ctr.ConnectionString(ctx, "sslmode=disable", "dbname=postgres")
	if err != nil {
		return out, err
	}
	sconn, err := pgx.Connect(ctx, super)
	if err != nil {
		return out, err
	}
	defer func() { _ = sconn.Close(context.WithoutCancel(ctx)) }()
	pw := e.pgPassword
	for _, q := range []string{
		`SELECT format('ALTER ROLE mizan_` + svc + `_migrate PASSWORD %L', $1::text)`,
		`SELECT format('CREATE ROLE prove_` + svc + ` LOGIN PASSWORD %L IN ROLE mizan_` + svc + `_app', $1::text)`,
		`SELECT format('CREATE ROLE prove_` + svc + `_audit LOGIN PASSWORD %L IN ROLE mizan_` + svc + `_auditor', $1::text)`,
	} {
		var stmt string
		if err := sconn.QueryRow(ctx, q, pw).Scan(&stmt); err != nil {
			return out, err
		}
		if _, err := sconn.Exec(ctx, stmt); err != nil {
			return out, err
		}
	}
	dsn := func(user string) string {
		return fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable&application_name=%s", user, pw, e.pgHostPort, svc, user)
	}
	mdb, err := sql.Open("pgx", dsn("mizan_"+svc+"_migrate"))
	if err != nil {
		return out, err
	}
	prov, err := goose.NewProvider(goose.DialectPostgres, mdb, os.DirFS(filepath.Join(e.repoRoot, "migrations", svc)))
	if err == nil {
		_, err = prov.Up(ctx)
	}
	_ = mdb.Close()
	if err != nil {
		return out, fmt.Errorf("prove: migrate %s: %w", svc, err)
	}
	if out.app, err = db.Open(ctx, db.Config{DSN: dsn("prove_" + svc), AllowInsecureForTests: true}); err != nil {
		return out, err
	}
	e.closers = append(e.closers, out.app.Close)
	if out.auditor, err = db.Open(ctx, db.Config{DSN: dsn("prove_" + svc + "_audit"), AllowInsecureForTests: true}); err != nil {
		return out, err
	}
	e.closers = append(e.closers, out.auditor.Close)
	return out, nil
}

// copyLists copies the published synthetic list fixture into a temporary
// directory, which a scenario may extend and reload.
func (e *Embedded) copyLists() (customerssvc.ListFiles, error) {
	dir, err := os.MkdirTemp("", "mizan-prove-lists-")
	if err != nil {
		return customerssvc.ListFiles{}, err
	}
	e.closers = append(e.closers, func() { _ = os.RemoveAll(dir) })
	src := filepath.Join(e.repoRoot, "internal", "screening", "testdata")
	for _, f := range []string{"un_list.xml", "pep.csv"} {
		b, err := os.ReadFile(filepath.Join(src, f)) //nolint:gosec // the repository's own fixture
		if err != nil {
			return customerssvc.ListFiles{}, err
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil { //nolint:gosec // a fixed name in the harness's own temporary directory
			return customerssvc.ListFiles{}, err
		}
	}
	return customerssvc.ListFiles{UN: filepath.Join(dir, "un_list.xml"), PEP: filepath.Join(dir, "pep.csv")}, nil
}

// openSettlement opens a settlement account for this run.
func (s *Services) openSettlement(ctx context.Context, name string) (uuid.UUID, error) {
	c, cancel := context.WithTimeout(withActor(ctx, Actor), callTimeout)
	defer cancel()
	a, err := s.ledgerAdmin.OpenAccount(c, &ledgerv1.OpenAccountRequest{
		Code: "settlement:" + s.prefix + "-" + name + ":AED", Type: ledgerv1.AccountType_ACCOUNT_TYPE_ASSET,
		AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_SETTLEMENT, Currency: currency,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("prove: open %s settlement account: %w", name, err)
	}
	return uuid.Parse(a.GetId())
}
