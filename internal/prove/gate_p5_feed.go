package prove

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/consumer"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/engine"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/rules"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
)

// The phase 5 feed: payment.settled events as payments would publish them
// (proto/mizan/events/v1), with one planted instance of each typology the
// rules implement (internal/aml/rules: structuring, rapid in-and-out to a
// new payee, velocity, a round-amount ring, dormant reactivation) and clean
// traffic, including look-alikes the rules are designed to let through.
// The labels (which customers make up which pattern) are the harness's
// own, not the rules' output.

// amlPlant is one planted pattern instance: the rule that must raise it,
// the customers it involves, and the movements that may be its evidence.
type amlPlant struct {
	Rule      string
	Customers []string
	movements map[string]bool
}

// amlFeed is the stream and its labels.
type amlFeed struct {
	prefix string
	envs   []*eventsv1.Envelope
	plants []*amlPlant
	clean  []string            // customers that must raise nothing
	byCust map[string][]string // customer -> movement ids
	ids    []string            // every customer, account and payment id in the feed
	seq    int
}

// amlBase is when the feed's stream time starts: well in the past.
var amlBase = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

func (f *amlFeed) cust(name string) string { return f.prefix + "-c-" + name }
func (f *amlFeed) acct(name string) string { return f.prefix + "-a-" + name }

func (f *amlFeed) own(name string) *eventsv1.PaymentParty {
	return &eventsv1.PaymentParty{CustomerId: f.cust(name), AccountId: f.acct(name)}
}

func (f *amlFeed) ext(name string) *eventsv1.PaymentParty {
	return &eventsv1.PaymentParty{ExternalRef: "ext-" + f.prefix + "-" + name}
}

func at(d int, hh, mm int) time.Time {
	return amlBase.AddDate(0, 0, d).Add(time.Duration(hh)*time.Hour + time.Duration(mm)*time.Minute)
}

// pay adds one settled payment of aed dirhams.
func (f *amlFeed) pay(debtor, creditor *eventsv1.PaymentParty, aed int64, when time.Time, ch eventsv1.PaymentChannel,
	payee string, payeeAt time.Time) {
	f.seq++
	pid := fmt.Sprintf("%s-p-%04d", f.prefix, f.seq)
	p := &eventsv1.PaymentSettled{PaymentId: pid, AmountMinor: aed * 100, Currency: currency, SettledAt: timestamppb.New(when),
		Channel: ch, Debtor: debtor, Creditor: creditor}
	if payee != "" {
		p.PayeeId, p.PayeeCreatedAt = f.prefix+"-payee-"+payee, timestamppb.New(payeeAt)
	}
	payload, err := anypb.New(p)
	if err != nil {
		panic(err) // a fixed, valid message
	}
	f.envs = append(f.envs, &eventsv1.Envelope{EventId: uuid.Must(uuid.NewV7()).String(), AggregateType: "payment",
		AggregateId: pid, Sequence: 1, EventType: consumer.EventPaymentSettled, OccurredAt: p.GetSettledAt(),
		Producer: "payments", SchemaVersion: consumer.SchemaVersion, Payload: payload})
	f.ids = append(f.ids, pid)
	if c := debtor.GetCustomerId(); c != "" {
		f.byCust[c] = append(f.byCust[c], pid+":out")
	}
	if c := creditor.GetCustomerId(); c != "" {
		f.byCust[c] = append(f.byCust[c], pid+":in")
	}
}

const (
	chTransfer = eventsv1.PaymentChannel_PAYMENT_CHANNEL_TRANSFER
	chPayroll  = eventsv1.PaymentChannel_PAYMENT_CHANNEL_PAYROLL
	chCard     = eventsv1.PaymentChannel_PAYMENT_CHANNEL_CARD
)

// buildAMLFeed plants one instance of each typology among clean traffic.
// Amounts and spacing sit inside DefaultConfig's thresholds for the
// planted patterns and outside them for the clean ones.
func buildAMLFeed(prefix string) *amlFeed {
	f := &amlFeed{prefix: prefix, byCust: map[string][]string{}}
	none := time.Time{}

	// Structuring: six inbound transfers of 9,500 (threshold 10,000, lower
	// bound 8,000), three hours apart.
	for i := range 6 {
		f.pay(f.ext(fmt.Sprintf("smurf%d", i)), f.own("struct"), 9500, at(1, 8+3*i/2, 0).Add(time.Duration(i%2)*90*time.Minute), chTransfer, "", none)
	}
	// Rapid in and out: 40,000 in, 95% out 90 minutes later to a payee
	// created an hour before.
	f.pay(f.ext("funder"), f.own("rapid"), 40000, at(2, 10, 0), chTransfer, "", none)
	f.pay(f.own("rapid"), f.ext("mule"), 38000, at(2, 11, 30), chTransfer, "mule", at(2, 10, 30))
	// Velocity: one small payment a day for ten days, then forty in forty
	// minutes.
	for d := range 10 {
		f.pay(f.own("velo"), f.ext("shop"), 20, at(d, 12, 0), chTransfer, "", none)
	}
	for i := range 40 {
		f.pay(f.own("velo"), f.ext(fmt.Sprintf("v%d", i)), 20, at(10, 9, i), chTransfer, "", none)
	}
	// Round-amount ring among three Mizan customers: 5,000 A -> B -> C -> A
	// within three hours.
	f.pay(f.own("ringa"), f.own("ringb"), 5000, at(3, 9, 0), chTransfer, "", none)
	f.pay(f.own("ringb"), f.own("ringc"), 5000, at(3, 10, 0), chTransfer, "", none)
	f.pay(f.own("ringc"), f.own("ringa"), 5000, at(3, 11, 0), chTransfer, "", none)
	// Dormant reactivation: one small credit, fifty quiet days, then
	// 10,000 in and 80% out within two hours.
	f.pay(f.ext("gift"), f.own("dormant"), 100, at(0, 9, 0), chTransfer, "", none)
	f.pay(f.ext("wake"), f.own("dormant"), 10000, at(50, 10, 0), chTransfer, "", none)
	f.pay(f.own("dormant"), f.ext("out"), 8000, at(50, 12, 0), chTransfer, "", none)

	// Clean traffic.
	// Salary, then most of it to a new landlord: payroll is excluded by design.
	f.pay(f.ext("employer"), f.own("salary"), 15000, at(1, 9, 0), chPayroll, "", none)
	f.pay(f.own("salary"), f.ext("landlord"), 14000, at(1, 11, 0), chTransfer, "landlord", at(1, 8, 0))
	// Three transfers just under the threshold: below the count.
	for d := range 3 {
		f.pay(f.ext(fmt.Sprintf("client%d", d)), f.own("trader"), 9500, at(1+2*d, 14, 0), chTransfer, "", none)
	}
	// Card spending.
	for i := range 10 {
		f.pay(f.own("shopper"), f.ext("merchant"), 200, at(2, 10+i/2, 10*(i%2)), chCard, "", none)
	}
	// A large credit and a quarter of it to a new payee: below the share.
	f.pay(f.ext("buyer"), f.own("seller"), 20000, at(4, 9, 0), chTransfer, "", none)
	f.pay(f.own("seller"), f.ext("supplier"), 5000, at(4, 10, 0), chTransfer, "supplier", at(4, 9, 30))
	// Ordinary monthly life.
	f.pay(f.ext("pension"), f.own("retiree"), 3000, at(0, 8, 0), chTransfer, "", none)
	f.pay(f.own("retiree"), f.ext("utility"), 1000, at(5, 8, 0), chTransfer, "", none)
	f.pay(f.own("retiree"), f.ext("grocer"), 500, at(9, 8, 0), chCard, "", none)

	plant := func(rule string, names ...string) {
		p := &amlPlant{Rule: rule, movements: map[string]bool{}}
		for _, n := range names {
			p.Customers = append(p.Customers, f.cust(n))
			for _, m := range f.byCust[f.cust(n)] {
				p.movements[m] = true
			}
		}
		sort.Strings(p.Customers)
		f.plants = append(f.plants, p)
	}
	plant(rules.RuleStructuring, "struct")
	plant(rules.RuleRapidInOut, "rapid")
	plant(rules.RuleVelocity, "velo")
	plant(rules.RuleRing, "ringa", "ringb", "ringc")
	plant(rules.RuleDormant, "dormant")
	for _, n := range []string{"salary", "trader", "shopper", "seller", "retiree"} {
		f.clean = append(f.clean, f.cust(n))
	}
	// Payments publishes as payments settle: in time order.
	sort.SliceStable(f.envs, func(i, j int) bool {
		return f.envs[i].GetOccurredAt().AsTime().Before(f.envs[j].GetOccurredAt().AsTime())
	})
	for c := range f.byCust {
		f.ids = append(f.ids, c, strings.Replace(c, "-c-", "-a-", 1))
	}
	return f
}

// records are the feed as Kafka records, keyed by payment id as payments
// keys them.
func (f *amlFeed) records(topic string) ([]*kgo.Record, error) {
	out := make([]*kgo.Record, 0, len(f.envs))
	for _, env := range f.envs {
		v, err := proto.Marshal(env)
		if err != nil {
			return nil, err
		}
		out = append(out, &kgo.Record{Topic: topic, Key: []byte(env.GetAggregateId()), Value: v})
	}
	return out, nil
}

// obsAlert is an alert as the harness saw it.
type obsAlert struct {
	ID        string
	Rule      string
	Customers []string
	Evidence  []string
	Version   int
}

// checkTypologies: each planted pattern raised exactly one alert, with its
// rule, its customers and evidence from its own movements; clean traffic
// raised none; and nothing else was raised.
func checkTypologies(s *sc, f *amlFeed, alerts []obsAlert) {
	for _, p := range f.plants {
		var got []obsAlert
		for _, a := range alerts {
			for _, c := range a.Customers {
				if slices.Contains(p.Customers, c) {
					got = append(got, a)
					break
				}
			}
		}
		ok := len(got) == 1
		detail := fmt.Sprintf("%d alerts involve the planted customers: %+v", len(got), got)
		if ok {
			a := got[0]
			cs := slices.Clone(a.Customers)
			sort.Strings(cs)
			var foreign []string
			for _, ev := range a.Evidence {
				if !p.movements[ev] {
					foreign = append(foreign, ev)
				}
			}
			ok = a.Rule == p.Rule && slices.Equal(cs, p.Customers) && len(a.Evidence) > 0 && len(foreign) == 0
			detail = fmt.Sprintf("alert %s rule %s customers %v; %d evidence ids not from the pattern %v", a.ID, a.Rule, cs, len(foreign), foreign)
		}
		s.check("planted "+p.Rule+": exactly one alert, rule "+p.Rule+", its customers, its evidence", "", ok, "%s", detail)
	}
	var dirty []string
	for _, a := range alerts {
		for _, c := range a.Customers {
			if slices.Contains(f.clean, c) {
				dirty = append(dirty, a.ID)
			}
		}
	}
	s.check("clean traffic (look-alikes included) raises no alert", "", len(dirty) == 0, "alerts on clean customers: %v", dirty)
	s.check("no alert beyond the planted patterns", "", len(alerts) == len(f.plants), "%d alerts for %d planted patterns", len(alerts), len(f.plants))
}

// directRun is the rules over the feed's movements, outside the service:
// the negative control's stand-in for a build that disables a rule or
// loses an event.
func directRun(f *amlFeed, cfg rules.Config, drop string) ([]obsAlert, error) {
	var ms []store.Movement
	for _, env := range f.envs {
		if env.GetAggregateId() == drop {
			continue
		}
		m, err := consumer.Movements(env)
		if err != nil {
			return nil, err
		}
		ms = append(ms, m...)
	}
	sort.Slice(ms, func(i, j int) bool {
		if !ms[i].OccurredAt.Equal(ms[j].OccurredAt) {
			return ms[i].OccurredAt.Before(ms[j].OccurredAt)
		}
		return ms[i].ID < ms[j].ID
	})
	evs := make([]rules.Event, len(ms))
	for i, m := range ms {
		evs[i] = engine.Event(m)
	}
	as, _, err := rules.Run(cfg, evs)
	if err != nil {
		return nil, err
	}
	out := make([]obsAlert, len(as))
	for i, a := range as {
		out[i] = obsAlert{ID: a.ID, Rule: a.Rule, Customers: a.Customers, Evidence: a.EventIDs, Version: a.Version}
	}
	return out, nil
}

// plantPayment returns a payment of the planted pattern for rule, for the
// dropped-event control.
func (f *amlFeed) plantPayment(rule string) string {
	for _, p := range f.plants {
		if p.Rule == rule {
			for m := range p.movements {
				if strings.HasSuffix(m, ":out") {
					return strings.TrimSuffix(m, ":out")
				}
			}
		}
	}
	return ""
}
