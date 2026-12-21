package service

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/cardstest"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/piiguard"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/outbox"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// Synthetic people for the events test, none real.
const (
	nameEvtLapse   = "Zaid Ghanem Alsayegh"
	nameEvtReject  = "Maha Rizk Alhammadi"
	nameEvtConfirm = "Rashid Omran Altamimi"
	nameEvtDismiss = "Hind Saleh Almansoori"
)

type outboxRow struct {
	typ, producer, topic string
	seq                  int64
	payload              []byte
}

// outboxOf is a customer's events in order, as the outbox holds them.
func (e *kycEnv) outboxOf(t *testing.T, cid uuid.UUID) []outboxRow {
	t.Helper()
	rows, err := e.d.Super.Query(context.Background(), `SELECT event_type, producer, topic, sequence, payload
		FROM customers.outbox WHERE aggregate_type = 'customer' AND aggregate_id = $1 ORDER BY sequence`, cid.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.typ, &r.producer, &r.topic, &r.seq, &r.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantEvents fails unless cid's events, in order, are exactly want, each
// written by the customers service to its topic with gap-free sequences.
func (e *kycEnv) wantEvents(t *testing.T, cid uuid.UUID, want ...string) []outboxRow {
	t.Helper()
	rows := e.outboxOf(t, cid)
	var got []string
	for i, r := range rows {
		got = append(got, r.typ)
		if r.producer != "customers" || r.topic != store.Topic || r.seq != int64(i+1) {
			t.Errorf("%s event %d: producer %q topic %q sequence %d", cid, i, r.producer, r.topic, r.seq)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s events:\n got %v\nwant %v", cid, got, want)
	}
	return rows
}

func statusChange(t *testing.T, r outboxRow) *eventsv1.CustomerStatusChanged {
	t.Helper()
	var m eventsv1.CustomerStatusChanged
	if r.typ != store.TypeStatusChanged || proto.Unmarshal(r.payload, &m) != nil {
		t.Fatalf("not a status change: %s", r.typ)
	}
	return &m
}

func TestCustomerEvents(t *testing.T) {
	e := newKycEnv(t)
	ctx := context.Background()
	f := e.fixture(t)
	files := copyLists(t)
	lists, err := LoadLists(files, screening.DefaultConfig(), screening.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	e.svc.lists = lists
	const (
		created   = "customer.created"
		verified  = "kyc.verified"
		status    = "customer.status_changed"
		confirmed = "screening.match_confirmed"
		dismissed = "screening.match_dismissed"
		approved  = "change.approved"
	)
	var people []string // every name given, to look for in what is published

	// A verification that lapses: verified and active, then expired and suspended.
	lapse, _ := e.person(t, nameEvtLapse, dobOrd)
	people = append(people, nameEvtLapse)
	e.wantEvents(t, lapse, created)
	if _, err := e.submit("evt-lapse", lapse, inYears(1)); err != nil {
		t.Fatal(err)
	}
	future := time.Now().AddDate(1, 0, 5)
	e.clock.Store(&future)
	n, err := e.svc.ExpireKyc(ctx)
	e.clock.Store(nil)
	if err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	rows := e.wantEvents(t, lapse, created, verified, status, "kyc.lapsed", status)
	if m := statusChange(t, rows[2]); m.GetFromStatus() != "pending" || m.GetToStatus() != "active" || m.GetReasonCode() != "kyc_verified" || m.GetKycRecordId() == "" {
		t.Errorf("activation: %v", m)
	}
	if m := statusChange(t, rows[4]); m.GetFromStatus() != "active" || m.GetToStatus() != "suspended" || m.GetReasonCode() != "kyc_expired" {
		t.Errorf("suspension: %v", m)
	}
	var lapsed eventsv1.KycLapsed
	if err := proto.Unmarshal(rows[3].payload, &lapsed); err != nil || lapsed.GetCustomerId() != lapse.String() || lapsed.GetKycRecordId() == "" {
		t.Errorf("kyc.lapsed %v %v", &lapsed, err)
	}

	// A rejection carries its reason code and no status change.
	rej, _ := e.person(t, nameEvtReject, dobOrd)
	people = append(people, nameEvtReject)
	e.mock.Reject[rej] = "document_unreadable"
	if _, err := e.submit("evt-reject", rej, inYears(2)); err != nil {
		t.Fatal(err)
	}
	rows = e.wantEvents(t, rej, created, "kyc.rejected")
	var rejected eventsv1.KycRejected
	if err := proto.Unmarshal(rows[1].payload, &rejected); err != nil || rejected.GetReasonCode() != "document_unreadable" || rejected.GetKycRecordId() == "" {
		t.Errorf("kyc.rejected %v %v", &rejected, err)
	}

	// Two clean customers who are listed later: a confirmed match, and a
	// dismissed one that needs a second person.
	cA, _ := e.verifiedFunded(t, f, nameEvtConfirm, dobOrd)
	cB, _ := e.verifiedFunded(t, f, nameEvtDismiss, dobOrd)
	people = append(people, nameEvtConfirm, nameEvtDismiss)
	for _, c := range []uuid.UUID{cA, cB} {
		e.wantEvents(t, c, created, verified, status)
	}
	listIndividuals(t, files.UN,
		[4]string{"Rashid", "Omran", "Altamimi", "1992-05-05"},
		[4]string{"Hind", "Saleh", "Almansoori", "1992-05-05"})
	if changed, err := lists.Reload(); err != nil || !changed {
		t.Fatalf("reload: %v %v", changed, err)
	}
	if st, err := e.svc.RescreenAll(ctx); err != nil || st.NewCases != 2 {
		t.Fatalf("rescreen: %+v %v", st, err)
	}
	caseA, caseB := e.caseOf(t, cA), e.caseOf(t, cB)
	for _, c := range []struct {
		id uuid.UUID
		cs *customersv1.ScreeningCase
	}{{cA, caseA}, {cB, caseB}} {
		rows := e.wantEvents(t, c.id, created, verified, status, status)
		if m := statusChange(t, rows[3]); m.GetFromStatus() != "active" || m.GetToStatus() != "suspended" ||
			m.GetReasonCode() != "sanctions_potential_match" || m.GetCaseId() != c.cs.GetId() {
			t.Errorf("screening suspension: %v", m)
		}
	}

	// A confirms: one event, no status change (already suspended).
	if _, err := e.resolve("user:alice", caseA, customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM); err != nil {
		t.Fatal(err)
	}
	rows = e.wantEvents(t, cA, created, verified, status, status, confirmed)
	var conf eventsv1.ScreeningMatchConfirmed
	if err := proto.Unmarshal(rows[4].payload, &conf); err != nil || conf.GetCaseId() != caseA.GetId() || conf.GetCustomerId() != cA.String() {
		t.Errorf("match_confirmed %v %v", &conf, err)
	}
	// Repeating it publishes nothing.
	if _, err := e.resolve("user:alice", caseA, customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM); err != nil {
		t.Fatal(err)
	}
	e.wantEvents(t, cA, created, verified, status, status, confirmed)

	// B: a request is not an event; the approved dismissal is.
	if _, err := e.resolve("user:alice", caseB, customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS); err != nil {
		t.Fatal(err)
	}
	e.wantEvents(t, cB, created, verified, status, status)
	if _, err := e.approve("user:bob", caseB); err != nil {
		t.Fatal(err)
	}
	rows = e.wantEvents(t, cB, created, verified, status, status, dismissed, status)
	var dis eventsv1.ScreeningMatchDismissed
	if err := proto.Unmarshal(rows[4].payload, &dis); err != nil || !dis.GetSecondApproval() || dis.GetCaseId() != caseB.GetId() {
		t.Errorf("match_dismissed %v %v", &dis, err)
	}
	if m := statusChange(t, rows[5]); m.GetFromStatus() != "suspended" || m.GetToStatus() != "active" || m.GetReasonCode() != "sanctions_case_dismissed" {
		t.Errorf("restoration: %v", m)
	}

	// A's freeze lifted by two people; B's tier and contact details changed.
	lift, err := e.requestChange("user:carol", "evt-lift", cA, "delisted", freezeLift)
	if err != nil {
		t.Fatal(err)
	}
	e.wantEvents(t, cA, created, verified, status, status, confirmed) // a request is not an event
	if _, err := e.approveChange("user:dave", lift.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	rows = e.wantEvents(t, cA, created, verified, status, status, confirmed, approved, dismissed, status)
	var ap eventsv1.ChangeApproved
	if err := proto.Unmarshal(rows[5].payload, &ap); err != nil || ap.GetKind() != "freeze_lift" || ap.GetChangeId() != lift.GetChange().GetId() ||
		ap.GetCaseId() != caseA.GetId() || ap.GetCustomerId() != cA.String() {
		t.Errorf("change.approved %v %v", &ap, err)
	}
	if m := statusChange(t, rows[7]); m.GetReasonCode() != "sanctions_freeze_lifted" || m.GetToStatus() != "active" {
		t.Errorf("after the lift: %v", m)
	}
	tier, err := e.requestChange("user:alice", "evt-tier", cB, "wealth_onboarding", tierChange("premium"))
	if err != nil {
		t.Fatal(err)
	}
	contact, err := e.requestChange("user:alice", "evt-contact", cB, "customer_request", func(r *customersv1.RequestCustomerChangeRequest) {
		r.Change = &customersv1.RequestCustomerChangeRequest_ContactChange{ContactChange: &customersv1.ContactChange{
			Mobile: newMobile, Email: newEmail}}
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*customersv1.RequestCustomerChangeResponse{tier, contact} {
		if _, err := e.approveChange("user:bob", c.GetChange().GetId()); err != nil {
			t.Fatal(err)
		}
	}
	rows = e.wantEvents(t, cB, created, verified, status, status, dismissed, status, approved, approved)
	for i, kind := range []string{"tier_change", "contact_change"} {
		var m eventsv1.ChangeApproved
		if err := proto.Unmarshal(rows[6+i].payload, &m); err != nil || m.GetKind() != kind || m.GetCaseId() != "" {
			t.Errorf("change.approved %d: %v %v", i, &m, err)
		}
	}

	// A change that is refused or rejected leaves no event.
	if _, err := e.approveChange("user:bob", tier.GetChange().GetId()); err != nil { // repeat: no second event
		t.Fatal(err)
	}
	e.wantEvents(t, cB, created, verified, status, status, dismissed, status, approved, approved)

	// Everything committed is in the outbox once, and no row is a leftover.
	var total int
	if err := e.d.Super.QueryRow(ctx, `SELECT count(*) FROM customers.outbox`).Scan(&total); err != nil {
		t.Fatal(err)
	}

	// Publish to Kafka and read it back.
	brokers := cardstest.StartKafka(t)
	cardstest.CreateTopic(t, brokers, store.Topic)
	pub, err := outbox.New(outbox.Config{Schema: store.Schema, DSN: e.d.Publisher, AllowInsecureForTests: true,
		Kafka: []kgo.Opt{kgo.SeedBrokers(brokers...)}, LeaseRetry: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	pctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- pub.Run(pctx) }()
	got := cardstest.Consume(t, brokers, store.Topic, total)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.d.Super.QueryRow(ctx, `SELECT count(*) FROM customers.outbox WHERE published_at IS NULL`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows left unpublished (%v)", left, err)
	}
	kinds := map[string]int{}
	for _, env := range got {
		if env.GetProducer() != "customers" || env.GetPayload() == nil || env.GetSequence() == 0 {
			t.Fatalf("envelope %v", env)
		}
		kinds[env.GetEventType()]++
	}
	for _, typ := range []string{created, verified, "kyc.rejected", "kyc.lapsed", status, confirmed, dismissed, approved} {
		if kinds[typ] == 0 {
			t.Errorf("no %s event reached Kafka (have %v)", typ, kinds)
		}
	}

	// No personal data in anything published: the names, Emirates IDs,
	// phones, emails and IBANs of every customer these tests made.
	var pii []string
	for _, name := range people {
		pii = append(pii, name)
		for _, part := range strings.Fields(name) {
			if len(part) >= 4 { // "Al" would match anything
				pii = append(pii, part)
			}
		}
	}
	pii = append(pii, testName, testMobile, strings.TrimPrefix(testMobile, "+"), testEmail, testEID, testEIDRaw, newMobile,
		strings.TrimPrefix(newMobile, "+"), newEmail, "new.address")
	for i := int64(1); i <= e.n.Load()+1; i++ {
		pii = append(pii, fmt.Sprintf("784-1990-%07d-1", i), fmt.Sprintf("784199%08d", i*10+1))
	}
	ib, err := e.d.Super.Query(ctx, `SELECT iban FROM customers.customer_accounts`)
	if err != nil {
		t.Fatal(err)
	}
	for ib.Next() {
		var s string
		if err := ib.Scan(&s); err != nil {
			t.Fatal(err)
		}
		pii = append(pii, s)
	}
	ib.Close()
	if len(pii) < 20 {
		t.Fatalf("only %d values to look for", len(pii))
	}
	for _, env := range got {
		// The guard P4.3 is meant to use: no personal-data field name, no
		// personal-data shaped value, in any payload.
		body, err := env.GetPayload().UnmarshalNew()
		if err != nil {
			t.Fatal(err)
		}
		if err := piiguard.CheckMessage(body); err != nil {
			t.Errorf("%s: %v", env.GetEventType(), err)
		}
		wire, err := proto.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		low := bytes.ToLower(wire)
		for _, v := range pii {
			if v != "" && bytes.Contains(low, bytes.ToLower([]byte(v))) {
				t.Errorf("%s event carries %q", env.GetEventType(), v)
			}
		}
	}
}
