package prove

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/seal"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/worker"
)

// What the phase 8 scenarios share: OpenBao, the ledger's day-close job and
// CloseBusinessDay RPC signing seals through it, end of day's run log, and
// the clients they use. The first phase 8 scenario sets it up; it lives
// until the harness stops.

// OpenBaoImage is compose.yaml's (TestOpenBaoImageIsCompose).
const OpenBaoImage = "openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"

// openBaoMemory is compose's mem_limit for OpenBao.
const openBaoMemory = 128 << 20

// openBao is a running OpenBao set up by deploy/openbao, as compose runs it:
// its entrypoint starts the dev server and init.sh creates the transit keys,
// the ledger-seal policy and the ledger's token, which has that policy only.
type openBao struct {
	addr, ledgerToken string
}

// startOpenBao runs OpenBao with deploy/openbao's own entrypoint, init.sh and
// policy, with a root token and a ledger token made for this run.
func (e *Embedded) startOpenBao(ctx context.Context) (openBao, error) {
	var b openBao
	root, err := randomSecret()
	if err != nil {
		return b, err
	}
	if b.ledgerToken, err = randomSecret(); err != nil {
		return b, err
	}
	files := []testcontainers.ContainerFile{
		{Reader: strings.NewReader(root + "\n"), ContainerFilePath: "/run/secrets/openbao_root_token", FileMode: 0o600},
		{Reader: strings.NewReader(b.ledgerToken + "\n"), ContainerFilePath: "/run/secrets/openbao_ledger_token", FileMode: 0o600},
	}
	for _, f := range []string{"entrypoint.sh", "init.sh", "ledger-seal-policy.hcl"} {
		files = append(files, testcontainers.ContainerFile{
			HostFilePath:      filepath.Join(e.repoRoot, "deploy", "openbao", f),
			ContainerFilePath: "/usr/local/share/openbao/" + f, FileMode: 0o644,
		})
	}
	ctr, err := testcontainers.Run(ctx, OpenBaoImage,
		testcontainers.WithEntrypoint("/usr/bin/dumb-init", "/bin/sh", "/usr/local/share/openbao/entrypoint.sh"),
		testcontainers.WithConfigModifier(func(c *container.Config) { c.User = "0:0" }),
		testcontainers.WithHostConfigModifier(func(h *container.HostConfig) { h.Memory = openBaoMemory }),
		testcontainers.WithFiles(files...),
		testcontainers.WithExposedPorts("8200/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("openbao: ready").WithStartupTimeout(90*time.Second)),
	)
	if ctr != nil {
		e.closers = append(e.closers, func() { _ = testcontainers.TerminateContainer(ctr) })
	}
	if err != nil {
		return b, fmt.Errorf("prove: start openbao: %w", err)
	}
	b.addr, err = ctr.PortEndpoint(ctx, "8200/tcp", "http")
	return b, err
}

// status is the HTTP status of one call to OpenBao with the ledger's token.
func (b openBao) status(ctx context.Context, method, path, body string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Vault-Token", b.ledgerToken)
	resp, err := (&http.Client{Timeout: callTimeout}).Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// p8Env is the shared phase 8 environment.
type p8Env struct {
	bao    openBao
	sealer *seal.Sealer
	// super is the ledger database as the superuser; reader is a member of
	// mizan_ledger_reader (eod's PGLedgerView); eodApp is end of day's run log.
	super, reader, eodApp *pgxpool.Pool
	eodClient             ledgerv1.LedgerServiceClient
}

// phase8 sets the phase 8 environment up once. It stops the ledger process
// (scenario 5) first: its day-close job, with a cut-off at 24:00 Dubai, would
// close the moved-back days on its own.
func (sv *Services) phase8(ctx context.Context) (*p8Env, error) {
	if sv.p8 != nil {
		return sv.p8, nil
	}
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, errors.New("needs the embedded Postgres")
	}
	if e.Target.Proc != nil {
		if err := e.Target.Proc.Control.Kill(); err != nil {
			return nil, fmt.Errorf("stop the ledger process: %w", err)
		}
	}
	p := &p8Env{}
	var err error
	if p.bao, err = e.startOpenBao(ctx); err != nil {
		return nil, err
	}
	if p.super, err = e.superPool(ctx, "ledger"); err != nil {
		return nil, err
	}
	if err := e.login(ctx, p.super, "prove_eod_reader", "mizan_ledger_reader"); err != nil {
		return nil, err
	}
	if err := e.login(ctx, p.super, "prove_ledger_seal", "mizan_ledger_app"); err != nil {
		return nil, err
	}
	if p.reader, err = e.openAs(ctx, "prove_eod_reader", "ledger", 4); err != nil {
		return nil, err
	}
	sealPool, err := e.openAs(ctx, "prove_ledger_seal", "ledger", 2)
	if err != nil {
		return nil, err
	}
	eodDB, err := e.serviceDB(ctx, "eod", "07-eod-roles.sql")
	if err != nil {
		return nil, err
	}
	p.eodApp = eodDB.app
	cc, err := e.dialTLS(e.ledgerAddr, "eod")
	if err != nil {
		return nil, err
	}
	p.eodClient = ledgerv1.NewLedgerServiceClient(cc)

	// The seal signer as cmd/ledger wires it when OPENBAO_ADDR is set: the
	// CloseBusinessDay RPC signs before it answers, and the day-close job
	// (Manual: it never closes on its own) signs whatever is still unsigned.
	tr, err := seal.NewTransit(seal.TransitConfig{Addr: p.bao.addr, Token: p.bao.ledgerToken, AllowPlaintext: true})
	if err != nil {
		return nil, err
	}
	if p.sealer, err = seal.NewSealer(tr, tr.Key(), quietLogger(e.log)); err != nil {
		return nil, err
	}
	job, err := worker.NewCloseBusinessDay(worker.Manual{}, 200*time.Millisecond, p.sealer)
	if err != nil {
		return nil, err
	}
	runner, err := worker.NewRunner(sealPool, worker.Options{Logger: quietLogger(e.log)}, job)
	if err != nil {
		return nil, err
	}
	sign := service.SealFunc(func(ctx context.Context) (int, error) { return p.sealer.SignPending(ctx, sealPool) })
	e.sealOnClose.Store(&sign)
	wctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() { defer close(done); _ = runner.Run(wctx) }()
	e.closers = append(e.closers, func() { stop(); <-done })
	sv.p8 = p
	return p, nil
}

// signSealsOnClose is the ledger service's SealFunc: nothing until a phase 8
// scenario has a signer.
func (e *Embedded) signSealsOnClose(ctx context.Context) (int, error) {
	if f := e.sealOnClose.Load(); f != nil {
		return (*f)(ctx)
	}
	return 0, nil
}

// moveOpenDayBack makes d the ledger's open business day, as the superuser.
// The ledger closes no day after today (Asia/Dubai), so the phase 8 scenarios
// run on past dates. No day on or after d may be closed.
func (p *p8Env) moveOpenDayBack(ctx context.Context, d time.Time) error {
	var closed int
	if err := p.super.QueryRow(ctx, `SELECT count(*) FROM ledger.business_days WHERE status = 'closed' AND business_date >= $1`, d).
		Scan(&closed); err != nil {
		return err
	}
	if closed > 0 {
		return fmt.Errorf("the ledger already closed %d days on or after %s; this scenario needs them untouched", closed, d.Format(time.DateOnly))
	}
	if _, err := p.super.Exec(ctx, `UPDATE ledger.business_days SET business_date = $1 WHERE status = 'open'`, d); err != nil {
		return fmt.Errorf("move the open day back: %w", err)
	}
	return nil
}

// lastOfPreviousMonth is the last day of the month before now's in
// Asia/Dubai.
func lastOfPreviousMonth(now time.Time) (time.Time, error) {
	dubai, err := time.LoadLocation("Asia/Dubai")
	if err != nil {
		return time.Time{}, err
	}
	y, m, _ := now.In(dubai).Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1), nil
}

// ---------------------------------------------------------------------------
// Seals
// ---------------------------------------------------------------------------

// checkSealsVerify: every closed day has a signature OpenBao accepts.
func checkSealsVerify(s *sc, r seal.Report, err error) {
	s.check("every day seal is signed and its signature verifies through OpenBao", "", err == nil && r.Seals > 0 && r.OK() && r.Valid == r.Seals,
		"%d seals, %d valid, unsigned %v, invalid %v, err %v", r.Seals, r.Valid, r.Unsigned, r.Invalid, err)
}

// tamperObs is what the ledger's own check and the signatures say about a
// closed day somebody rewrote.
type tamperObs struct {
	ledgerProblems int // verify_ledger()
	seals          seal.Report
}

// tamper rewrites who made one transaction of the closed day d, as a
// superuser past the append-only triggers, and, if reseal is set, recomputes
// the digest of d and of every day after it, as somebody with owner rights
// would to hide it. It looks at the result inside the transaction and rolls
// it back: nothing stays.
func (p *p8Env) tamper(ctx context.Context, d time.Time, reseal bool) (tamperObs, error) {
	var o tamperObs
	tx, err := p.super.Begin(ctx)
	if err != nil {
		return o, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		return o, err
	}
	tag, err := tx.Exec(ctx, `UPDATE ledger.transactions SET initiated_actor = 'system:somebody-else'
		WHERE id = (SELECT id FROM ledger.transactions WHERE effective_date = $1 ORDER BY id LIMIT 1)`, d)
	if err != nil {
		return o, err
	}
	if tag.RowsAffected() != 1 {
		return o, fmt.Errorf("no transaction dated %s to tamper with", d.Format(time.DateOnly))
	}
	if reseal {
		if _, err := tx.Exec(ctx, `DO $$
			DECLARE r record; v_prev bytea;
			BEGIN
			  FOR r IN SELECT business_date FROM ledger.day_seals ORDER BY business_date LOOP
			    UPDATE ledger.day_seals SET prev_digest = v_prev, digest = ledger.day_digest(r.business_date, v_prev)
			    WHERE business_date = r.business_date RETURNING digest INTO v_prev;
			  END LOOP;
			END $$`); err != nil {
			return o, err
		}
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM ledger.verify_ledger()`).Scan(&o.ledgerProblems); err != nil {
		return o, err
	}
	o.seals, err = p.sealer.VerifyAll(ctx, tx)
	return o, err
}

// sealDenied are calls to OpenBao the ledger's token must not be able to
// make.
var sealDenied = []struct{ method, path, body string }{
	{http.MethodGet, "transit/keys/ledger-seal", ""},
	{http.MethodGet, "transit/export/signing-key/ledger-seal", ""},
	{http.MethodGet, "transit/backup/ledger-seal", ""},
	{http.MethodPost, "transit/keys/ledger-seal/rotate", "{}"},
	{http.MethodPost, "transit/keys/ledger-seal/config", `{"deletion_allowed":true}`},
	{http.MethodDelete, "transit/keys/ledger-seal", ""},
	{http.MethodPost, "transit/keys/another-key", `{"type":"ed25519"}`},
	{http.MethodPost, "transit/sign/another-key", `{"input":"AAAA"}`},
	{http.MethodPost, "transit/datakey/plaintext/customers-pii", "{}"},
	{http.MethodPost, "auth/token/create", "{}"},
	{http.MethodGet, "sys/mounts", ""},
}

// checkSealing is the seal part of p8-4: what OpenBao's signatures prove,
// and how little the token that makes them can do.
func (p *p8Env) checkSealing(ctx context.Context, s *sc, d time.Time) error {
	rep, err := p.sealer.VerifyAll(ctx, p.super)
	checkSealsVerify(s, rep, err)
	var odd int
	if err := p.super.QueryRow(ctx, `SELECT count(*) FROM ledger.seal_signatures
		WHERE key_id <> $1 OR length(signature) <> 64`, seal.KeyID(seal.DefaultKey, 1)).Scan(&odd); err != nil {
		return err
	}
	s.check("the signatures are ed25519, by the transit key ledger-seal, version 1", "", odd == 0, "%d are not", odd)

	o, err := p.tamper(ctx, d, false)
	if err != nil {
		return fmt.Errorf("tamper with %s: %w", d.Format(time.DateOnly), err)
	}
	s.check("a closed day rewritten in place is found by verify_ledger()", "", o.ledgerProblems > 0, "%d problems", o.ledgerProblems)
	if o, err = p.tamper(ctx, d, true); err != nil {
		return fmt.Errorf("tamper with %s and its seals: %w", d.Format(time.DateOnly), err)
	}
	first := ""
	if len(o.seals.Invalid) > 0 {
		first = o.seals.Invalid[0].BusinessDate
	}
	s.check("a closed day rewritten together with every digest after it passes verify_ledger() but fails its OpenBao signature", "",
		o.ledgerProblems == 0 && first == d.Format(time.DateOnly),
		"verify_ledger: %d problems; %d of %d signatures invalid, the first for %s", o.ledgerProblems, len(o.seals.Invalid), o.seals.Seals, first)

	var allowed []string
	for _, c := range sealDenied {
		code, err := p.bao.status(ctx, c.method, c.path, c.body)
		if err != nil {
			return fmt.Errorf("openbao %s %s: %w", c.method, c.path, err)
		}
		if code != http.StatusForbidden {
			allowed = append(allowed, fmt.Sprintf("%s %s: %d", c.method, c.path, code))
		}
	}
	s.check("the ledger's OpenBao token can sign and verify seals and nothing else", "", len(allowed) == 0,
		"%d other calls tried; not refused 403: %v", len(sealDenied), allowed)
	return nil
}
