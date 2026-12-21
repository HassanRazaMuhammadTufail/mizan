package prove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	amlv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/aml/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/goaml"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	amlsvc "github.com/HassanRazaMuhammadTufail/mizan/internal/aml/service"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/inbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// The phase 5 gate scenarios (ADR-008, phase 5: "replayed event streams
// raise one alert per pattern"; the STR workflow of P5.6).
//
// Everything is the AML service as cmd/aml wires it: its own aml database
// (06-aml-roles.sql, then migrations/aml, logged in as a member of
// mizan_aml_app), the inbox consumer (internal/platform/inbox with
// consumer.Handler) on a real Kafka, the rules engine (internal/aml/engine,
// rules.DefaultConfig, waiting on the group's lag) and the staff gRPC
// service behind mutual TLS with AmlPolicy and certificate identity. No
// service on develop publishes payment.settled yet (phase 4, #38), so the
// harness publishes the events itself, in payments' envelope and key. The
// agent (PR #156) is not on develop and is not covered.

const (
	amlEntityID   = 4021 // a made-up reporting entity id
	amlAnalyst    = "user:prove-aml-analyst"
	amlOfficer1   = "user:prove-co-1"
	amlOfficer2   = "user:prove-co-2"
	amlStrNarrate = "Six inbound transfers just under the reporting threshold within a day, from six unrelated senders."
)

type amlEnv struct {
	feed    *amlFeed
	super   *pgxpool.Pool
	auditor *pgxpool.Pool
	clients map[string]amlv1.AmlServiceClient // by calling service (client certificate)
	alerts  []*amlv1.Alert
}

func (a *amlEnv) as(ctx context.Context, svc, actor string) (amlv1.AmlServiceClient, context.Context) {
	return a.clients[svc], withActor(ctx, actor)
}

func produceAll(ctx context.Context, brokers []string, recs []*kgo.Record) error {
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		return err
	}
	defer cl.Close()
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// Fresh records each time: a produced record keeps its position.
	batch := make([]*kgo.Record, len(recs))
	for i, r := range recs {
		batch[i] = &kgo.Record{Topic: r.Topic, Key: r.Key, Value: r.Value}
	}
	return cl.ProduceSync(pctx, batch...).FirstErr()
}

func waitFor(ctx context.Context, timeout time.Duration, cond func() (bool, string, error)) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		ok, state, err := cond()
		if err != nil || ok {
			return state, err
		}
		if time.Now().After(deadline) {
			return state, fmt.Errorf("timed out after %s (%s)", timeout, state)
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return state, ctx.Err()
		}
	}
}

func count(ctx context.Context, p *pgxpool.Pool, q string, args ...any) (int, error) {
	var n int
	err := p.QueryRow(ctx, q, args...).Scan(&n)
	return n, err
}

// listAlerts pages through every alert as staff over gRPC.
func (a *amlEnv) listAlerts(ctx context.Context) ([]*amlv1.Alert, error) {
	c, cx := a.as(ctx, "console", amlAnalyst)
	var out []*amlv1.Alert
	req := &amlv1.ListAlertsRequest{PageSize: 50}
	for {
		r, err := c.ListAlerts(cx, req)
		if err != nil {
			return nil, err
		}
		out = append(out, r.GetAlerts()...)
		if r.GetNextPageToken() == "" {
			return out, nil
		}
		req.PageToken = r.GetNextPageToken()
	}
}

func observed(as []*amlv1.Alert) []obsAlert {
	out := make([]obsAlert, len(as))
	for i, a := range as {
		out[i] = obsAlert{ID: a.GetAlertId(), Rule: a.GetRule(), Customers: a.GetCustomerIds(), Evidence: a.GetEvidenceEventIds(),
			Version: int(a.GetVersion())}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func scenarioAMLTypologies(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	e := sv.emb
	if e == nil || e.ctr == nil {
		return nil, "", errors.New("needs the embedded Postgres")
	}
	adb, err := e.serviceDB(ctx, "aml", "06-aml-roles.sql")
	if err != nil {
		return nil, "", err
	}
	a := &amlEnv{auditor: adb.auditor, clients: map[string]amlv1.AmlServiceClient{}}
	if a.super, err = e.superPool(ctx, "aml"); err != nil {
		return nil, "", err
	}
	kc, brokers, err := startKafka(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = testcontainers.TerminateContainer(kc) }()
	topic := consumer.DefaultTopic
	if err := createTopic(ctx, brokers, topic, 3); err != nil {
		return nil, "", err
	}
	log := quietLogger(e.log)
	st, err := store.New(adb.app)
	if err != nil {
		return nil, "", err
	}
	kopts := []kgo.Opt{kgo.SeedBrokers(brokers...)}
	lag, err := consumer.NewLag(consumer.DefaultGroup, []string{topic}, kopts...)
	if err != nil {
		return nil, "", err
	}
	defer lag.Close()
	eng, err := engine.New(engine.Options{Store: st, Rules: rules.DefaultConfig(),
		Identity: db.Identity{Service: "aml", Actor: "system:aml-engine"}, Interval: 50 * time.Millisecond,
		Slack: engine.DefaultSlack, Quiet: time.Second, Lag: lag, Logger: log})
	if err != nil {
		return nil, "", err
	}
	cons, err := inbox.New(inbox.Config{Service: "aml", Group: consumer.DefaultGroup, Topics: []string{topic},
		Schema: store.Schema, Pool: adb.app, Actor: "system:aml-consumer", Handler: consumer.Handler(st, consumer.DefaultGroup),
		Kafka: append(kopts, kgo.SessionTimeout(6*time.Second), kgo.HeartbeatInterval(300*time.Millisecond),
			kgo.FetchMaxWait(200*time.Millisecond)), RetryBackoff: 20 * time.Millisecond, Logger: log})
	if err != nil {
		return nil, "", err
	}

	// The staff API of the AML service, over mutual TLS as cmd/aml serves it.
	svc, err := amlsvc.New(st, amlsvc.CertIdentity{}, log, amlsvc.WithReportingEntity(goaml.Entity{RentityID: amlEntityID}))
	if err != nil {
		return nil, "", err
	}
	tcfg, err := mtls.ServerConfig(e.certs["aml"])
	if err != nil {
		return nil, "", err
	}
	srv := amlsvc.NewGRPCServer(svc, amlsvc.ServerOptions{Credentials: credentials.NewTLS(tcfg), Policy: amlsvc.AmlPolicy(),
		Caller: amlsvc.CertService, Logger: log})
	addr, err := e.serve(ctx, func(ln net.Listener) error { return srv.Serve(ln) }, func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Stop(c)
	})
	if err != nil {
		return nil, "", err
	}
	for _, caller := range []string{"console", "staffapi", "api", "payments"} {
		cc, err := e.dialTLS(addr, caller)
		if err != nil {
			return nil, "", err
		}
		a.clients[caller] = amlv1.NewAmlServiceClient(cc)
	}

	a.feed = buildAMLFeed(sv.prefix)
	recs, err := a.feed.records(topic)
	if err != nil {
		return nil, "", err
	}
	if err := produceAll(ctx, brokers, recs); err != nil {
		return nil, "", fmt.Errorf("publish the feed: %w", err)
	}
	wctx, stop := context.WithCancel(ctx)
	done := make(chan struct{}, 2)
	go func() { _ = cons.Run(wctx); done <- struct{}{} }()
	go func() { _ = eng.Run(wctx); done <- struct{}{} }()
	stopped := false
	stopWorkers := func() {
		if !stopped {
			stopped = true
			stop()
			<-done
			<-done
		}
	}
	defer stopWorkers()

	settled := func(want int) func() (bool, string, error) {
		return func() (bool, string, error) {
			applied, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.inbox`)
			if err != nil {
				return false, "", err
			}
			pending, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.movements WHERE state = 'pending'`)
			if err != nil {
				return false, "", err
			}
			return applied == want && pending == 0, fmt.Sprintf("applied %d of %d, pending %d", applied, want, pending), nil
		}
	}
	state, err := waitFor(ctx, 90*time.Second, settled(len(recs)))
	s.check("every published payment applied once by the inbox and evaluated", "I8", err == nil, "%s: %v", state, err)
	if err != nil {
		return nil, "", nil
	}
	late, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.movements WHERE state = 'late'`)
	if err != nil {
		return nil, "", err
	}
	s.check("no movement arrived behind the engine (late)", "", late == 0, "%d late", late)

	if a.alerts, err = a.listAlerts(ctx); err != nil {
		return nil, "", fmt.Errorf("list alerts over gRPC: %w", err)
	}
	first := observed(a.alerts)
	checkTypologies(s, a.feed, first)
	history, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.alert_history`)
	if err != nil {
		return nil, "", err
	}
	movements, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.movements`)
	if err != nil {
		return nil, "", err
	}

	// Redelivery: the whole feed again, same event ids.
	if err := produceAll(ctx, brokers, recs); err != nil {
		return nil, "", fmt.Errorf("republish the feed: %w", err)
	}
	state, err = waitFor(ctx, 60*time.Second, func() (bool, string, error) {
		d := cons.Stats().Duplicates
		return d >= int64(len(recs)), fmt.Sprintf("%d of %d redelivered records skipped", d, len(recs)), nil
	})
	s.check("the redelivered feed was read and skipped as duplicates", "", err == nil, "%s: %v", state, err)
	sleepCtx(ctx, 1500*time.Millisecond) // past the engine's quiet period
	again, err := a.listAlerts(ctx)
	if err != nil {
		return nil, "", err
	}
	history2, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.alert_history`)
	if err != nil {
		return nil, "", err
	}
	movements2, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.movements`)
	if err != nil {
		return nil, "", err
	}
	s.check("redelivery changes no alert (ids, versions, evidence) and writes no history", "",
		fmt.Sprint(observed(again)) == fmt.Sprint(first) && history2 == history && movements2 == movements,
		"alerts %v -> %v; history %d -> %d; movements %d -> %d", len(first), len(again), history, history2, movements, movements2)
	dead, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.inbox_dead_letter`)
	if err != nil {
		return nil, "", err
	}
	s.check("no event dead-lettered", "", dead == 0, "%d dead letters", dead)
	stopWorkers()
	sv.aml = a

	// Negative controls: the same check over the rules with structuring
	// disabled, and over the stream with one planted event lost.
	off := rules.DefaultConfig()
	off.Structuring.Enabled = false
	disabled, err := directRun(a.feed, off, "")
	if err != nil {
		return nil, "", err
	}
	dropped, err := directRun(a.feed, rules.DefaultConfig(), a.feed.plantPayment(rules.RuleRapidInOut))
	if err != nil {
		return nil, "", err
	}
	for name, as := range map[string][]obsAlert{"structuring disabled": disabled, "rapid in-out outflow dropped": dropped} {
		c := &sc{}
		checkTypologies(c, a.feed, as)
		s.check("control variant caught on its own: "+name, "", c.failed(), "the typology check passed")
	}
	ctl := control("the typology check over the same stream with the structuring rule disabled, and with the rapid in-out outflow event lost "+
		"(the shipped rules run directly over the feed's movements); it must fail", func(c *sc) {
		checkTypologies(c, a.feed, disabled)
		checkTypologies(c, a.feed, dropped)
	})
	return ctl, "", nil
}

// fourEyesObs is what one STR's approval looked like.
type fourEyesObs struct {
	selfReason     string // the drafter's own approval attempt: the refusal reason, "" if it succeeded
	stateAfterSelf string
	draftedBy      string
	approvedBy     string
}

func checkFourEyes(s *sc, o fourEyesObs) {
	s.check("the drafter's own approval is refused SEPARATION_OF_DUTIES and leaves the STR drafted", "",
		o.selfReason == "SEPARATION_OF_DUTIES" && o.stateAfterSelf == "drafted", "reason %q, state after %q", o.selfReason, o.stateAfterSelf)
	s.check("the stored approver is not the drafter", "", o.approvedBy != "" && o.approvedBy != o.draftedBy,
		"drafted by %s, approved by %q", o.draftedBy, o.approvedBy)
}

// goAMLDoc is the shape the export must have (the goAML XSD is not
// vendored, docs/design/goaml-export.md, so the check is structural).
type goAMLDoc struct {
	XMLName        xml.Name `xml:"report"`
	RentityID      int64    `xml:"rentity_id"`
	SubmissionCode string   `xml:"submission_code"`
	ReportCode     string   `xml:"report_code"`
	EntityRef      string   `xml:"entity_reference"`
	SubmissionDate string   `xml:"submission_date"`
	Currency       string   `xml:"currency_code_local"`
	Reason         string   `xml:"reason"`
	Tx             []struct {
		Number      string `xml:"transactionnumber"`
		InternalRef string `xml:"internal_ref_number"`
		Date        string `xml:"date_transaction"`
		Mode        string `xml:"transmode_code"`
		Amount      string `xml:"amount_local"`
	} `xml:"transaction"`
	Indicators []string `xml:"report_indicators>indicator"`
}

var (
	amountRE       = regexp.MustCompile(`^[0-9]+\.[0-9]{2}$`)
	clientNumberRE = regexp.MustCompile(`<client_number>([^<]*)</client_number>`)
)

// checkGoAML validates the export's structure, and that it holds the case
// and nothing beyond it: its transactions are exactly the case's evidence,
// its clients only the alert's customers, and no other id in the feed
// appears in it.
func checkGoAML(s *sc, x []byte, str *amlv1.StrCase, alert *amlv1.Alert, feedIDs []string) {
	dec := xml.NewDecoder(bytes.NewReader(x))
	var tokErr error
	for {
		if _, err := dec.Token(); err != nil {
			if !errors.Is(err, io.EOF) {
				tokErr = err
			}
			break
		}
	}
	var d goAMLDoc
	err := xml.Unmarshal(x, &d)
	s.check("goAML export is well-formed XML with a <report> root", "", tokErr == nil && err == nil, "%v %v", tokErr, err)
	var bad []string
	need := func(ok bool, what string) {
		if !ok {
			bad = append(bad, what)
		}
	}
	need(d.RentityID == amlEntityID, "rentity_id")
	need(d.SubmissionCode == "E", "submission_code")
	need(d.ReportCode == "STR", "report_code")
	need(d.EntityRef == "MZN-STR-"+str.GetStrId(), "entity_reference")
	_, perr := time.Parse("2006-01-02T15:04:05", d.SubmissionDate)
	need(perr == nil, "submission_date")
	need(d.Currency == "AED", "currency_code_local")
	need(strings.Contains(d.Reason, str.GetNarrative()), "reason carries the narrative")
	need(slices.Contains(d.Indicators, str.GetTypology()), "report_indicators")
	need(len(d.Tx) > 0, "transactions")
	for _, t := range d.Tx {
		_, terr := time.Parse("2006-01-02T15:04:05", t.Date)
		need(t.Number != "" && t.InternalRef != "" && t.Mode != "" && terr == nil && amountRE.MatchString(t.Amount),
			"transaction "+t.Number+" fields")
	}
	s.check("goAML export has every required field in the expected form", "", len(bad) == 0, "missing or wrong: %v", bad)

	var nums []string
	for _, t := range d.Tx {
		nums = append(nums, t.Number)
	}
	sort.Strings(nums)
	ev := slices.Clone(str.GetEvidenceEventIds())
	sort.Strings(ev)
	s.check("its transactions are exactly the case's evidence", "", slices.Equal(nums, ev), "transactions %v, evidence %v", nums, ev)
	var foreignClients []string
	for _, m := range clientNumberRE.FindAllSubmatch(x, -1) {
		if !slices.Contains(alert.GetCustomerIds(), string(m[1])) {
			foreignClients = append(foreignClients, string(m[1]))
		}
	}
	inCase := map[string]bool{}
	for _, c := range alert.GetCustomerIds() {
		inCase[c] = true
		inCase[strings.Replace(c, "-c-", "-a-", 1)] = true
	}
	for _, m := range str.GetEvidenceEventIds() {
		inCase[strings.TrimSuffix(strings.TrimSuffix(m, ":in"), ":out")] = true
	}
	var leaked []string
	for _, id := range feedIDs {
		if !inCase[id] && bytes.Contains(x, []byte(id+"<")) || !inCase[id] && bytes.Contains(x, []byte(id+":")) {
			leaked = append(leaked, id)
		}
	}
	s.check("no data beyond the case: clients are the alert's customers, no other customer, account or payment of the feed", "",
		len(foreignClients) == 0 && len(leaked) == 0, "foreign clients %v; other ids present %v", foreignClients, leaked)
}

func scenarioSTRFourEyes(ctx context.Context, sv *Services, s *sc) (*GateControl, string, error) {
	a := sv.aml
	if a == nil {
		return nil, "", errors.New("needs the AML service p5-aml-typologies sets up (it failed or did not run)")
	}
	// The officer register is owner-only; the superuser stands in for the
	// compliance function that maintains it.
	if _, err := a.super.Exec(ctx, `INSERT INTO aml.compliance_officers (actor) VALUES ($1), ($2) ON CONFLICT DO NOTHING`,
		amlOfficer1, amlOfficer2); err != nil {
		return nil, "", err
	}
	var alert *amlv1.Alert
	for _, al := range a.alerts {
		if al.GetRule() == rules.RuleStructuring {
			alert = al
		}
	}
	if alert == nil {
		return nil, "", errors.New("p5-aml-typologies raised no structuring alert to report")
	}
	analyst, actx := a.as(ctx, "console", amlAnalyst)
	if _, err := analyst.EscalateAlert(actx, &amlv1.EscalateAlertRequest{AlertId: alert.GetAlertId()}); err != nil {
		return nil, "", fmt.Errorf("escalate: %w", err)
	}
	co1, c1 := a.as(ctx, "staffapi", amlOfficer1)
	co2, c2 := a.as(ctx, "staffapi", amlOfficer2)
	dr, err := co1.DraftStr(c1, &amlv1.DraftStrRequest{AlertId: alert.GetAlertId(), Typology: "STRUCTURING", Narrative: amlStrNarrate})
	s.check("an officer drafts an STR from the escalated alert", "", err == nil && dr.GetStr().GetState() == amlv1.StrState_STR_STATE_DRAFTED &&
		dr.GetStr().GetDraftedBy() == amlOfficer1, "%v %v", dr, err)
	if err != nil {
		return nil, "", nil
	}
	str := dr.GetStr()
	strID := str.GetStrId()

	// Customer-facing callers, and staff connections carrying a customer
	// or a job, reach no alert and no STR.
	calls := map[string]func(amlv1.AmlServiceClient, context.Context) error{
		"ListAlerts": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.ListAlerts(x, &amlv1.ListAlertsRequest{})
			return err
		},
		"GetAlert": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.GetAlert(x, &amlv1.GetAlertRequest{AlertId: alert.GetAlertId()})
			return err
		},
		"ListStrs": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.ListStrs(x, &amlv1.ListStrsRequest{})
			return err
		},
		"GetStr": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.GetStr(x, &amlv1.GetStrRequest{StrId: strID})
			return err
		},
		"ApproveStr": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.ApproveStr(x, &amlv1.ApproveStrRequest{StrId: strID})
			return err
		},
		"ExportStr": func(c amlv1.AmlServiceClient, x context.Context) error {
			_, err := c.ExportStr(x, &amlv1.ExportStrRequest{StrId: strID})
			return err
		},
	}
	custActor := "customer:" + alert.GetCustomerId()
	var leaks []string
	n := 0
	for name, call := range calls {
		for _, svc := range []string{"api", "payments"} {
			n++
			c, x := a.as(ctx, svc, custActor)
			if err := call(c, x); status.Code(err) != codes.PermissionDenied || amlsvc.Reason(err) != "RPC_NOT_ALLOWED" {
				leaks = append(leaks, fmt.Sprintf("%s from %s: %v", name, svc, err))
			}
		}
		for _, actor := range []string{custActor, "system:prove-job"} {
			n++
			c, x := a.as(ctx, "console", actor)
			if err := call(c, x); status.Code(err) != codes.PermissionDenied || amlsvc.Reason(err) != "STAFF_ONLY" {
				leaks = append(leaks, fmt.Sprintf("%s as %s: %v", name, actor, err))
			}
		}
	}
	s.check(fmt.Sprintf("customer-facing services and non-staff actors reach no alert or STR (%d calls refused)", n), "",
		len(leaks) == 0, "%v", leaks)

	_, err = co2.ExportStr(c2, &amlv1.ExportStrRequest{StrId: strID})
	s.check("a draft cannot be exported (STR_STATE)", "", amlsvc.Reason(err) == "STR_STATE", "%v", err)
	_, selfErr := co1.ApproveStr(c1, &amlv1.ApproveStrRequest{StrId: strID})
	got, err := co2.GetStr(c2, &amlv1.GetStrRequest{StrId: strID})
	if err != nil {
		return nil, "", err
	}
	obs := fourEyesObs{selfReason: amlsvc.Reason(selfErr), stateAfterSelf: strings.ToLower(strings.TrimPrefix(got.GetStr().GetState().String(), "STR_STATE_"))}
	an, ax := a.as(ctx, "staffapi", amlAnalyst)
	_, err = an.ApproveStr(ax, &amlv1.ApproveStrRequest{StrId: strID})
	s.check("approval by staff who are not compliance officers is refused (NOT_COMPLIANCE_OFFICER)", "",
		amlsvc.Reason(err) == "NOT_COMPLIANCE_OFFICER", "%v", err)
	ap, err := co2.ApproveStr(c2, &amlv1.ApproveStrRequest{StrId: strID})
	s.check("a second officer approves", "", err == nil && ap.GetStr().GetState() == amlv1.StrState_STR_STATE_APPROVED &&
		ap.GetStr().GetApprovedBy() == amlOfficer2, "%v %v", ap, err)
	x1, err := co2.ExportStr(c2, &amlv1.ExportStrRequest{StrId: strID})
	if err != nil {
		s.check("the approved STR exports", "", false, "%v", err)
		return nil, "", nil
	}
	sum := sha256.Sum256(x1.GetXml())
	s.check("the export's digest is its bytes' SHA-256 and the STR is exported", "",
		x1.GetXmlSha256() == hex.EncodeToString(sum[:]) && x1.GetStr().GetState() == amlv1.StrState_STR_STATE_EXPORTED, "%v", x1.GetStr())
	checkGoAML(s, x1.GetXml(), x1.GetStr(), alert, a.feed.ids)
	x2, err := co1.ExportStr(c1, &amlv1.ExportStrRequest{StrId: strID})
	s.check("a second export is byte-identical", "", err == nil && bytes.Equal(x1.GetXml(), x2.GetXml()), "%v", err)

	// From the database, as its auditor role.
	var drafted, approved, state string
	if err := a.auditor.QueryRow(ctx, `SELECT drafted_by, coalesce(approved_by, ''), state::text FROM aml.strs WHERE id = $1`, strID).
		Scan(&drafted, &approved, &state); err != nil {
		return nil, "", err
	}
	obs.draftedBy, obs.approvedBy = drafted, approved
	checkFourEyes(s, obs)
	exports, err := count(ctx, a.auditor, `SELECT count(*) FROM aml.str_exports WHERE str_id = $1`, strID)
	if err != nil {
		return nil, "", err
	}
	s.check("stored: exported, both exports recorded", "", state == "exported" && exports == 2, "state %s, %d exports", state, exports)

	// Negative control. The database refuses to store an STR approved by
	// its drafter (CHECK strs_four_eyes and the update trigger), so a build
	// that let the drafter approve is given as its observation: the
	// drafter's approval accepted and stored.
	broken := fourEyesObs{selfReason: "", stateAfterSelf: "approved", draftedBy: drafted, approvedBy: drafted}
	return control("the four-eyes check over a build that lets the drafter approve (the drafter's approval accepted and stored as approver); it must fail",
		func(c *sc) { checkFourEyes(c, broken) }), "", nil
}
