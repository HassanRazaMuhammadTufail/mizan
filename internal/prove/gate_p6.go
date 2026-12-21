package prove

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	staffv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/staff/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/logging"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/staffapi"
)

// The phase 6 gate scenario: the staff API (internal/staffapi) as cmd/staffapi
// wires it, on mutual TLS with its own certificate, re-verifying the
// person's token (RS256 against a pinned key: here a key the harness makes,
// standing in for Keycloak's realm key, as the staffapi tests do), in front
// of the real customers, payments and ledger services, which it calls as
// "staffapi". The harness calls it as Kong's staff identity, "console".
// Kong, Keycloak and the console (PRs #148, #151, #174) are not in it.

const (
	p6Issuer   = "https://prove.localhost/realms/mizan-staff"
	p6Audience = "mizan-staff-api"
	p6NoRole   = "default-roles-mizan-staff"
)

// expectedStaffRoles is the role table of docs/design/staff-api.md, written
// out here independently of staffapi.StaffPolicy. RequestCustomerChange is
// for an EDD clear, which compliance alone may make (MakerRoles).
var expectedStaffRoles = map[string][]string{
	"GetCustomer":               {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"GetKycStatus":              {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"GetCustomerLimits":         {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"ListScreeningCases":        {staffapi.Analyst, staffapi.Compliance, staffapi.Supervisor},
	"ResolveScreeningMatch":     {staffapi.Compliance},
	"ApproveScreeningDismissal": {staffapi.Compliance, staffapi.Supervisor},
	"RequestCustomerChange":     {staffapi.Compliance},
	"ApproveCustomerChange":     {staffapi.Supervisor},
	"RejectCustomerChange":      {staffapi.Supervisor},
	"ListCustomerChanges":       {staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"GetPayment":                {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"ListPayments":              {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"GetAccount":                {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
	"ListEntries":               {staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor},
}

var p6Roles = []string{staffapi.Analyst, staffapi.Compliance, staffapi.Operations, staffapi.Supervisor, p6NoRole}

// checkRoleMatrix: each RPC was let through for exactly its roles.
func checkRoleMatrix(s *sc, obs map[string]map[string]bool) {
	rpcs := make([]string, 0, len(expectedStaffRoles))
	for r := range expectedStaffRoles {
		rpcs = append(rpcs, r)
	}
	sort.Strings(rpcs)
	for _, rpc := range rpcs {
		want := expectedStaffRoles[rpc]
		var got []string
		for _, role := range p6Roles {
			if obs[rpc][role] {
				got = append(got, role)
			}
		}
		s.check("role table: "+rpc+" allowed for exactly "+strings.Join(want, ","), "", slices.Equal(got, want), "allowed for %v", got)
	}
}

type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }

// lines returns the audit lines ("staff call") by correlation id.
func (l *syncLog) lines() map[string][]map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string][]map[string]any{}
	sc := bufio.NewScanner(bytes.NewReader(l.b.Bytes()))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil || m["msg"] != "staff call" {
			continue
		}
		cid, _ := m["correlation_id"].(string)
		out[cid] = append(out[cid], m)
	}
	return out
}

type p6 struct {
	sv   *Services
	key  *rsa.PrivateKey
	seq  int
	made []string // correlation ids of every call made
	cust string   // a real customer
	acct string   // its ledger account
	// other is the staff API as a service that is not Kong.
	other staffv1.StaffServiceClient
}

func b64json(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

// token is a Keycloak-shaped access token for sub with the realm roles.
func (p *p6) token(key *rsa.PrivateKey, sub string, roles ...string) string {
	now := time.Now().Unix()
	in := b64json(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "prove"}) + "." + b64json(map[string]any{
		"iss": p6Issuer, "aud": []string{p6Audience}, "sub": sub, "typ": "Bearer", "azp": "mizan-console",
		"iat": now - 5, "exp": now + 240, "realm_access": map[string]any{"roles": roles}})
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, d[:])
	if err != nil {
		panic(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// ctx is Kong's call: the bearer token, a fresh correlation id and, if
// set, the actor header.
func (p *p6) ctx(ctx context.Context, tok, actor string) (context.Context, string) {
	p.seq++
	cid := fmt.Sprintf("p6-%s-%d", p.sv.prefix, p.seq)
	p.made = append(p.made, cid)
	md := metadata.Pairs("authorization", "Bearer "+tok, "x-correlation-id", cid)
	if actor != "" {
		md.Set("x-mizan-actor", actor)
	}
	return metadata.NewOutgoingContext(ctx, md), cid
}

// rpcCalls calls each staff RPC with a request a person would send: real
// ids where a read has one, fresh ids where a decision would act on
// something (so a let-through call changes nothing).
func (p *p6) rpcCalls() map[string]func(context.Context, staffv1.StaffServiceClient) error {
	nobody := func() string { return uuid.NewString() }
	return map[string]func(context.Context, staffv1.StaffServiceClient) error{
		"GetCustomer": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.GetCustomer(x, &staffv1.GetCustomerRequest{CustomerId: p.cust})
			return err
		},
		"GetKycStatus": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.GetKycStatus(x, &staffv1.GetKycStatusRequest{CustomerId: p.cust})
			return err
		},
		"GetCustomerLimits": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.GetCustomerLimits(x, &staffv1.GetCustomerLimitsRequest{CustomerId: p.cust})
			return err
		},
		"ListScreeningCases": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ListScreeningCases(x, &staffv1.ListScreeningCasesRequest{})
			return err
		},
		"ResolveScreeningMatch": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ResolveScreeningMatch(x, &staffv1.ResolveScreeningMatchRequest{CaseId: nobody(),
				Decision: customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM})
			return err
		},
		"ApproveScreeningDismissal": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ApproveScreeningDismissal(x, &staffv1.ApproveScreeningDismissalRequest{CaseId: nobody()})
			return err
		},
		"RequestCustomerChange": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.RequestCustomerChange(x, &staffv1.RequestCustomerChangeRequest{IdempotencyKey: nobody(), CustomerId: nobody(),
				ReasonCode: "customer_request", Change: &staffv1.RequestCustomerChangeRequest_EddClear{EddClear: &customersv1.EddClear{}}})
			return err
		},
		"ApproveCustomerChange": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ApproveCustomerChange(x, &staffv1.ApproveCustomerChangeRequest{ChangeId: nobody()})
			return err
		},
		"RejectCustomerChange": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.RejectCustomerChange(x, &staffv1.RejectCustomerChangeRequest{ChangeId: nobody(), ReasonCode: "not_justified"})
			return err
		},
		"ListCustomerChanges": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ListCustomerChanges(x, &staffv1.ListCustomerChangesRequest{})
			return err
		},
		"GetPayment": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.GetPayment(x, &staffv1.GetPaymentRequest{PaymentId: nobody()})
			return err
		},
		"ListPayments": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ListPayments(x, &staffv1.ListPaymentsRequest{CustomerId: p.cust})
			return err
		},
		"GetAccount": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.GetAccount(x, &staffv1.GetAccountRequest{AccountId: p.acct})
			return err
		},
		"ListEntries": func(x context.Context, c staffv1.StaffServiceClient) error {
			_, err := c.ListEntries(x, &staffv1.ListEntriesRequest{AccountId: p.acct})
			return err
		},
	}
}

// matrixObs is one pass of every RPC with every role.
type matrixObs struct {
	allowed   map[string]map[string]bool
	calls     int
	bad       []string // refused calls not answered PERMISSION_DENIED, or audit lines missing or doubled
	succeeded int      // let-through calls the backend answered OK
}

// runMatrix calls every RPC once per role through c and reads the audit
// line of each call: a call is let through when its line records no
// refusal (the backend may still answer NOT_FOUND for a fresh id).
func (p *p6) runMatrix(ctx context.Context, c staffv1.StaffServiceClient, logs *syncLog) matrixObs {
	o := matrixObs{allowed: map[string]map[string]bool{}}
	type rec struct {
		rpc, role, cid string
		err            error
	}
	var recs []rec
	for rpc, call := range p.rpcCalls() {
		o.allowed[rpc] = map[string]bool{}
		for _, role := range p6Roles {
			x, cid := p.ctx(ctx, p.token(p.key, "prove-"+role, role), "")
			recs = append(recs, rec{rpc, role, cid, call(x, c)})
		}
	}
	lines := logs.lines()
	for _, r := range recs {
		o.calls++
		ls := lines[r.cid]
		if len(ls) != 1 {
			o.bad = append(o.bad, fmt.Sprintf("%s as %s: %d audit lines", r.rpc, r.role, len(ls)))
			continue
		}
		refusal, _ := ls[0]["refusal"].(string)
		if refusal == "" {
			o.allowed[r.rpc][r.role] = true
			if r.err == nil {
				o.succeeded++
			}
		} else if status.Code(r.err) != codes.PermissionDenied || ls[0]["actor"] != "user:prove-"+r.role {
			o.bad = append(o.bad, fmt.Sprintf("%s as %s refused (%s) with %v, audit actor %v", r.rpc, r.role, refusal, r.err, ls[0]["actor"]))
		}
	}
	return o
}

// startStaffAPI serves the staff API with policy, and returns a client as
// Kong's staff identity and its audit log.
func (p *p6) startStaffAPI(ctx context.Context, policy staffapi.RolePolicy, pub *rsa.PublicKey) (staffv1.StaffServiceClient, *syncLog, error) {
	e := p.sv.emb
	cc, err := e.dialTLS(p.sv.custAddr, "staffapi")
	if err != nil {
		return nil, nil, err
	}
	pc, err := e.dialTLS(p.sv.payAddr, "staffapi")
	if err != nil {
		return nil, nil, err
	}
	lc, err := e.dialTLS(e.ledgerAddr, "staffapi")
	if err != nil {
		return nil, nil, err
	}
	logs := &syncLog{}
	guard := &staffapi.Guard{Callers: []string{"console"}, Caller: staffapi.CertCaller,
		Verifier: &staffapi.Verifier{Key: pub, Issuer: p6Issuer, Audience: p6Audience},
		Policy:   policy, Logger: logging.New(logs, "staffapi", slog.LevelInfo)}
	srv := staffapi.NewServer(staffapi.Backends{Customers: customersv1.NewCustomerServiceClient(cc),
		Payments: paymentsv1.NewPaymentServiceClient(pc), Ledger: ledgerv1.NewLedgerServiceClient(lc)})
	tcfg, err := mtls.ServerConfig(e.certs["staffapi"])
	if err != nil {
		return nil, nil, err
	}
	gs := staffapi.NewGRPCServer(srv, staffapi.ServerOptions{Credentials: credentials.NewTLS(tcfg), Guard: guard})
	addr, err := e.serve(ctx, func(ln net.Listener) error { return gs.Serve(ln) }, gs.Stop)
	if err != nil {
		return nil, nil, err
	}
	kong, err := e.dialTLS(addr, "console")
	if err != nil {
		return nil, nil, err
	}
	other, err := e.dialTLS(addr, "api")
	if err != nil {
		return nil, nil, err
	}
	p.other = staffv1.NewStaffServiceClient(other)
	return staffv1.NewStaffServiceClient(kong), logs, nil
}

func scenarioStaffRoles(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	if sv.emb == nil || sv.custAddr == "" {
		return nil, "", errors.New("needs the embedded services")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, "", err
	}
	p := &p6{sv: sv, key: key}
	cid, acct, err := sv.verifiedCustomer(ctx, "", 50_000)
	if err != nil {
		return nil, "", err
	}
	p.cust, p.acct = cid.String(), acct
	c, logs, err := p.startStaffAPI(ctx, staffapi.StaffPolicy(), &key.PublicKey)
	if err != nil {
		return nil, "", err
	}

	m := p.runMatrix(ctx, c, logs)
	checkRoleMatrix(s, m.allowed)
	s.check(fmt.Sprintf("every refused call answered PERMISSION_DENIED; one audit line per call, with the token's actor (%d calls)", m.calls), "",
		len(m.bad) == 0, "%v", m.bad)
	s.check("let-through reads reach the real backends (customers, payments, ledger answer OK)", "", m.succeeded >= 4*6,
		"%d let-through calls answered OK", m.succeeded)

	// Authentication: a token signed by another key, a caller that is not
	// Kong.
	rogue, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, "", err
	}
	x, _ := p.ctx(ctx, p.token(rogue, "prove-sup-x", staffapi.Supervisor), "")
	_, err = c.GetCustomer(x, &staffv1.GetCustomerRequest{CustomerId: p.cust})
	s.check("a token signed by another key is refused UNAUTHENTICATED", "", status.Code(err) == codes.Unauthenticated, "%v", err)
	x, _ = p.ctx(ctx, p.token(key, "prove-sup-x", staffapi.Supervisor), "")
	_, err = p.other.GetCustomer(x, &staffv1.GetCustomerRequest{CustomerId: p.cust})
	s.check("a caller other than Kong's staff identity is refused", "", status.Code(err) == codes.PermissionDenied, "%v", err)

	// The actor is the token's: a spoofed x-mizan-actor is refused, and a
	// change made without one is recorded as the token's subject.
	before, err := sv.singleLimit(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	want := before.GetAmountMinor() + 700_000
	change := func(key string) *staffv1.RequestCustomerChangeRequest {
		return &staffv1.RequestCustomerChangeRequest{IdempotencyKey: key, CustomerId: p.cust, ReasonCode: "salary_customer",
			Change: &staffv1.RequestCustomerChangeRequest_LimitOverride{LimitOverride: &customersv1.LimitOverride{
				Kind: customersv1.LimitKind_LIMIT_KIND_SINGLE_PAYMENT, Currency: currency, AmountMinor: want}}}
	}
	opsTok := p.token(key, "prove-ops-1", staffapi.Operations)
	x, spoofCID := p.ctx(ctx, opsTok, "user:prove-sup-1")
	_, err = c.RequestCustomerChange(x, change(uuid.NewString()))
	spoofLine := logs.lines()[spoofCID]
	spoofRefusal := ""
	if len(spoofLine) == 1 {
		spoofRefusal, _ = spoofLine[0]["refusal"].(string)
	}
	var changes int
	if err2 := sv.CustomersAuditor.QueryRow(ctx, `SELECT count(*) FROM customers.change_requests WHERE customer_id = $1`, cid).Scan(&changes); err2 != nil {
		return nil, "", err2
	}
	s.check("a spoofed x-mizan-actor is refused before any backend call; nothing recorded", "",
		status.Code(err) == codes.Unauthenticated && strings.Contains(spoofRefusal, "x-mizan-actor") && changes == 0,
		"%v; audit refusal %q; %d changes", err, spoofRefusal, changes)
	x, _ = p.ctx(ctx, opsTok, "")
	r, err := c.RequestCustomerChange(x, change(uuid.NewString()))
	if err != nil {
		return nil, "", fmt.Errorf("request a change through the staff API: %w", err)
	}
	chg := r.GetChange()
	var requestedBy string
	if err := sv.CustomersAuditor.QueryRow(ctx, `SELECT requested_by FROM customers.change_requests WHERE id = $1::uuid`, chg.GetId()).
		Scan(&requestedBy); err != nil {
		return nil, "", err
	}
	s.check("the backend records the token's subject as the maker", "", requestedBy == "user:prove-ops-1" && chg.GetRequestedBy() == requestedBy,
		"stored %q, answered %q", requestedBy, chg.GetRequestedBy())

	// Maker-checker through the staff API.
	x, _ = p.ctx(ctx, p.token(key, "prove-analyst", staffapi.Analyst), "")
	_, err = c.ApproveCustomerChange(x, &staffv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	s.check("an analyst cannot approve (PERMISSION_DENIED at the staff API)", "", status.Code(err) == codes.PermissionDenied, "%v", err)
	x, _ = p.ctx(ctx, p.token(key, "prove-ops-1", staffapi.Operations, staffapi.Supervisor), "")
	_, selfErr := c.ApproveCustomerChange(x, &staffv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	mid, err := sv.singleLimit(ctx, cid)
	if err != nil {
		return nil, "", err
	}
	s.check("the maker, holding the supervisor role too, cannot approve their own change (SAME_MAKER_AND_CHECKER from customers, passed on)", "",
		customerserr.Reason(selfErr) == "SAME_MAKER_AND_CHECKER" && mid.GetAmountMinor() == before.GetAmountMinor(),
		"%v; limit %d", selfErr, mid.GetAmountMinor())
	x, _ = p.ctx(ctx, p.token(key, "prove-sup-1", staffapi.Supervisor), "")
	done, err := c.ApproveCustomerChange(x, &staffv1.ApproveCustomerChangeRequest{ChangeId: chg.GetId()})
	after, lerr := sv.singleLimit(ctx, cid)
	if lerr != nil {
		return nil, "", lerr
	}
	s.check("a second person, a supervisor, approves; only then is the limit applied", "",
		err == nil && done.GetChange().GetState() == customersv1.ChangeState_CHANGE_STATE_APPROVED &&
			done.GetChange().GetDecidedBy() == "user:prove-sup-1" && after.GetAmountMinor() == want,
		"%v %v; limit %d", done, err, after.GetAmountMinor())
	all := logs.lines()
	var missing []string
	for _, cid := range p.made {
		if len(all[cid]) != 1 {
			missing = append(missing, fmt.Sprintf("%s:%d", cid, len(all[cid])))
		}
	}
	s.check(fmt.Sprintf("one audit line for every call made (%d)", len(p.made)), "", len(missing) == 0, "%v", missing)

	// Negative control: a staff API whose policy lets analysts approve
	// customer changes. The role-table check over it must fail.
	broken := staffapi.StaffPolicy()
	m2 := staffv1.StaffService_ApproveCustomerChange_FullMethodName
	broken[m2] = append(slices.Clone(broken[m2]), staffapi.Analyst)
	bc, blogs, err := p.startStaffAPI(ctx, broken, &key.PublicKey)
	if err != nil {
		return nil, "", err
	}
	bm := p.runMatrix(ctx, bc, blogs)
	return control("the role-table check over a staff API whose policy lets analysts approve customer changes; it must fail",
		func(c *sc) { checkRoleMatrix(c, bm.allowed) }), "", nil
}
