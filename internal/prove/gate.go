package prove

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"
)

// The phase 2 to 8 gate scenarios (ADR-008, "Evidence before a phase is
// called built"; plan tasks P2.9, P3.11, P4.6, P5, P6, P7.5 and P8.4). Each
// drives the services it is about (Services) through their APIs, checks what it is about
// from outside (gRPC answers, the rail's own records, and plain SELECTs as
// each database's auditor role), and then re-checks the ledger-wide
// invariants I1, I2, I5 and I6 as the ledger auditor. Where a check can be
// shown to fail, the scenario also runs a negative control: the same check
// over a case where it must fail. A scenario whose subject is not built yet
// reports NOT BUILT, never PASS.

// NotBuilt is a gate scenario whose subject is not built yet (Pass and
// Fail are shared with the main run).
const NotBuilt = "NOT BUILT"

// GateCheck is one fact a scenario checked.
type GateCheck struct {
	Name string `json:"name"`
	// Invariant is the ADR-008 invariant it evidences, or "" for a
	// scenario-specific fact.
	Invariant string `json:"invariant,omitempty"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
}

// GateControl is a scenario's negative control: its check, run where it
// must fail. Caught means it failed.
type GateControl struct {
	What   string      `json:"what"`
	Caught bool        `json:"caught"`
	Checks []GateCheck `json:"checks"`
}

// GateScenario is one scenario's result.
type GateScenario struct {
	ID       string       `json:"id"`
	Phase    int          `json:"phase"`
	Title    string       `json:"title"`
	Status   string       `json:"status"`
	NotBuilt string       `json:"not_built,omitempty"`
	Error    string       `json:"error,omitempty"`
	Checks   []GateCheck  `json:"checks"`
	Control  *GateControl `json:"negative_control,omitempty"`
	Duration string       `json:"duration"`
}

// GateReport is every gate scenario's result.
type GateReport struct {
	Transport string         `json:"transport"`
	Scenarios []GateScenario `json:"scenarios"`
	Verdict   string         `json:"verdict"`
}

// sc collects one scenario's checks.
type sc struct {
	checks []GateCheck
}

func (s *sc) check(name, inv string, ok bool, format string, a ...any) bool {
	d := ""
	if !ok || format != "" {
		d = fmt.Sprintf(format, a...)
	}
	s.checks = append(s.checks, GateCheck{Name: name, Invariant: inv, OK: ok, Detail: d})
	return ok
}

func (s *sc) failed() bool {
	for _, c := range s.checks {
		if !c.OK {
			return true
		}
	}
	return false
}

// gateScenario is a scenario body. It records checks in s, may return a
// control, and returns notBuilt != "" when its subject is not built.
type gateScenario struct {
	id    string
	phase int
	title string
	run   func(ctx context.Context, sv *Services, s *sc) (ctl *GateControl, notBuilt string, err error)
}

func gateScenarios() []gateScenario {
	return []gateScenario{
		{"p2-onboarding", 2, "onboarding to a KYC-verified customer with an opened ledger account", scenarioOnboarding},
		{"p2-screening", 2, "sanctions and PEP screening outcomes; a confirmed match freezes the ledger account", scenarioScreening},
		{"p2-maker-checker", 2, "maker-checker on a staff limit change: four eyes enforced, self-approval refused", scenarioMakerChecker},
		{"p2-customer-isolation", 2, "a customer actor (login subject, resolved by customers) cannot read or pay for another customer", scenarioIsolation},
		{"p3-3-transfer-retries", 3, "internal transfer under concurrent retries with one key: one posting", scenarioTransferRetries},
		{"p3-7-rail-timeout", 3, "outbound payment: rail timeout, unknown with the hold kept, recovery settles once", scenarioRailTimeout},
		{"p3-8-rail-duplicate", 3, "outbound payment: the rail confirms twice, applied once", scenarioRailDuplicate},
		{"p3-6-crash-after-hold", 3, "a crash between the ledger hold and recording it: one hold", scenarioCrashAfterHold},
		{"p3-daily-limit-race", 3, "concurrent payments that each fit the daily limit but not together: the limit holds, refusals move nothing, a failed payment gives its share back", scenarioDailyLimitRace},
		{"p3-kyc-expiry", 3, "KYC expires while a payment waits: one not sent is voided, one the rail has finishes, one unknown keeps its hold", scenarioKycExpiry},
		// Phases 4, 7 and 8 (gate_p4.go, gate_p7.go, gate_p8*.go). The
		// two phase 8 scenarios run last, p8-4 after p8-midnight: they move the
		// ledger's business date for good.
		{"p4-6-publisher-kill", 4, "outbox publisher's leader killed under load: every event delivered, inbox applies each once, in order", scenarioPublisherKill},
		// Phases 5 and 6 (gate_p5.go, gate_p6.go). p5-str uses the AML
		// service p5-aml sets up.
		{"p5-aml-typologies", 5, "planted typologies through Kafka, the inbox and the rules engine: one alert per pattern, none on clean traffic, redelivery changes nothing", scenarioAMLTypologies},
		{"p5-str-four-eyes", 5, "STR from an alert: drafter cannot approve, a second officer does, goAML export holds the case and nothing more, invisible to customer APIs", scenarioSTRFourEyes},
		{"p6-staff-roles", 6, "staff API in front of the real backends: the role table per RPC, actor from the token, audit line per call, maker-checker", scenarioStaffRoles},
		{"p7-5-card-journey", 7, "card journey cardnet -> cards -> ledger: auth, partial captures, reversal, refund, chargeback, and cardnet's faults", scenarioCardJourney},
		{"p7-5-no-pan", 7, "token vault, and no card number in any table, log or simulator record", scenarioNoPAN},
		{"p8-midnight", 8, "outbound payments in flight across the day close: held on D, answered after it, settled or released once on D+1; what reconciliation says", scenarioMidnight},
		{"p8-4-eod-crash-rerun", 8, "end of day for two dates, orchestrator killed after each step in turn: everything once", scenarioEODCrashRerun},
	}
}

// RunGate runs the gate scenarios (phases 2 to 8), re-checking the ledger-wide
// invariants after each.
func RunGate(ctx context.Context, sv *Services, progress func(string)) *GateReport {
	rep := &GateReport{Verdict: Pass, Transport: "customers and payments in process over gRPC, mutual TLS with CustomersPolicy and PaymentsPolicy " +
		"and certificate identity; the ledger as in the main run; the rail simulator over mutual TLS (HTTP)"}
	for _, g := range gateScenarios() {
		if ctx.Err() != nil {
			break
		}
		if progress != nil {
			progress("[gate] " + g.id + ": " + g.title)
		}
		t0 := time.Now()
		s := &sc{}
		res := GateScenario{ID: g.id, Phase: g.phase, Title: g.title}
		ctl, nb, err := g.run(ctx, sv, s)
		if err != nil {
			res.Error = err.Error()
		}
		// The ledger-wide invariants hold after every scenario.
		s.checks = append(s.checks, sv.ledgerInvariants(ctx)...)
		res.Checks, res.Control, res.NotBuilt = s.checks, ctl, nb
		switch {
		case err != nil || s.failed() || (ctl != nil && !ctl.Caught):
			res.Status = Fail
		case nb != "":
			res.Status = NotBuilt
		default:
			res.Status = Pass
		}
		if res.Status == Fail {
			rep.Verdict = Fail
		}
		res.Duration = time.Since(t0).Round(time.Millisecond).String()
		rep.Scenarios = append(rep.Scenarios, res)
	}
	if ctx.Err() != nil {
		rep.Verdict = Fail
	}
	return rep
}

// control runs checks over a case where they must fail.
func control(what string, run func(s *sc)) *GateControl {
	s := &sc{}
	run(s)
	return &GateControl{What: what, Caught: s.failed(), Checks: s.checks}
}

// ledgerInvariants re-checks I1, I2, I5 and I6 over the whole ledger as
// the auditor role, from the entries rather than the ledger's counters, and
// runs verify_ledger() as a second opinion.
func (sv *Services) ledgerInvariants(ctx context.Context) []GateCheck {
	s := &sc{}
	db := sv.LedgerAuditor
	if db == nil {
		s.check("ledger_auditor_connection", "", false, "no auditor connection")
		return s.checks
	}
	count := func(name, inv, q string, args ...any) {
		var n int64
		if err := db.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			s.check(name, inv, false, "query: %v", err)
			return
		}
		s.check(name, inv, n == 0, "%d rows break it", n)
	}
	// I1.
	count("I1 every transaction nets to zero per currency", "I1", `
		SELECT count(*) FROM (SELECT transaction_id FROM ledger.entries GROUP BY transaction_id, currency
		  HAVING sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) <> 0) x`)
	count("I1 the whole ledger nets to zero per currency", "I1", `
		SELECT count(*) FROM (SELECT currency FROM ledger.entries GROUP BY currency
		  HAVING sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) <> 0) x`)
	// I2: after the hot-account queue drains, every account's four
	// counters equal its entries.
	deadline := time.Now().Add(30 * time.Second)
	for {
		var q int64
		if err := db.QueryRow(ctx, `SELECT count(*) FROM ledger.balance_deltas`).Scan(&q); err != nil || q == 0 || time.Now().After(deadline) {
			s.check("I2 hot-account queue drained", "I2", err == nil && q == 0, "%d deltas still queued (%v)", q, err)
			break
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			break
		}
	}
	count("I2 every account's counters equal its entries", "I2", `
		WITH e AS (
		  SELECT en.account_id,
		    sum(CASE WHEN t.kind IN ('posted','post_pending') AND en.side = 'debit'  THEN en.amount ELSE 0 END) AS dp,
		    sum(CASE WHEN t.kind IN ('posted','post_pending') AND en.side = 'credit' THEN en.amount ELSE 0 END) AS cp,
		    sum(CASE WHEN t.kind = 'pending' AND r.id IS NULL AND en.side = 'debit'  THEN en.amount ELSE 0 END) AS dpe,
		    sum(CASE WHEN t.kind = 'pending' AND r.id IS NULL AND en.side = 'credit' THEN en.amount ELSE 0 END) AS cpe
		  FROM ledger.entries en
		  JOIN ledger.transactions t ON t.id = en.transaction_id
		  LEFT JOIN ledger.transactions r ON r.pending_id = t.id
		  GROUP BY en.account_id)
		SELECT count(*) FROM ledger.accounts a LEFT JOIN e ON e.account_id = a.id
		WHERE (a.debits_posted, a.credits_posted, a.debits_pending, a.credits_pending)
		  IS DISTINCT FROM (coalesce(e.dp, 0), coalesce(e.cp, 0), coalesce(e.dpe, 0), coalesce(e.cpe, 0))`)
	// I5.
	count("I5 every hold resolved at most once", "I5", `
		SELECT count(*) FROM (SELECT pending_id FROM ledger.transactions WHERE pending_id IS NOT NULL
		  GROUP BY pending_id HAVING count(*) > 1) x`)
	count("I5 settled never exceeds the hold, per account", "I5", `
		SELECT count(*) FROM ledger.transactions r
		JOIN ledger.entries re ON re.transaction_id = r.id
		WHERE r.kind = 'post_pending'
		  AND re.amount > coalesce((SELECT sum(he.amount) FROM ledger.entries he
		    WHERE he.transaction_id = r.pending_id AND he.account_id = re.account_id AND he.side = re.side), 0)`)
	count("I5 no hold open past its expiry plus the worker bound", "I5", `
		SELECT count(*) FROM ledger.transactions t
		WHERE t.kind = 'pending' AND t.expires_at IS NOT NULL AND t.expires_at + $1::interval < now()
		  AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)`,
		fmt.Sprintf("%d milliseconds", sv.holdBound.Milliseconds()))
	// I6.
	count("I6 no limited account beyond its limit", "I6", `
		SELECT count(*) FROM ledger.accounts
		WHERE (balance_limit = 'debits_within_credits' AND debits_posted + debits_pending > credits_posted + overdraft_limit)
		   OR (balance_limit = 'credits_within_debits' AND credits_posted + credits_pending > debits_posted + overdraft_limit)`)
	// Second opinion.
	count("verify_ledger() finds no problem (the ledger's own check, second opinion)", "", `SELECT count(*) FROM ledger.verify_ledger()`)
	return s.checks
}

// withActor names the actor on an outgoing call; the service is the client
// certificate's.
func withActor(ctx context.Context, actor string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, actorHeader, actor)
}

// asCustomerAPI is the api service calling on a customer's behalf, with the
// customer's login subject as Kong would forward it.
func (sv *Services) asCustomerAPI(ctx context.Context, cid uuid.UUID) context.Context {
	return metadata.AppendToOutgoingContext(ctx, actorHeader, sv.customerActor(cid), "x-mizan-client-id", "prove-app")
}

// SummariseGate writes the gate scenarios' lines.
func SummariseGate(p func(string, ...any), g *GateReport) {
	p("")
	p("== gate scenarios (phases 2 to 8): %s", g.Verdict)
	p("transport: %s", g.Transport)
	for _, s := range g.Scenarios {
		passed, inv := 0, map[string]bool{}
		for _, c := range s.Checks {
			if c.OK {
				passed++
			}
			if c.Invariant != "" {
				inv[c.Invariant] = true
			}
		}
		invs := sortedKeys(inv)
		ctl := "no negative control"
		if s.Control != nil {
			ctl = "control NOT CAUGHT"
			if s.Control.Caught {
				ctl = "control caught"
			}
		}
		p("  %-9s phase %d %-24s checks %d/%d  invariants %s  %s  (%s)", s.Status, s.Phase, s.ID, passed, len(s.Checks),
			strings.Join(invs, ","), ctl, s.Duration)
		if s.NotBuilt != "" {
			p("       NOT BUILT: %s", s.NotBuilt)
		}
		if s.Error != "" {
			p("       error: %s", s.Error)
		}
		for _, c := range s.Checks {
			if !c.OK {
				p("       FAILED %s: %s", c.Name, c.Detail)
			}
		}
		if s.Control != nil {
			p("       control: %s", s.Control.What)
			if !s.Control.Caught {
				for _, c := range s.Control.Checks {
					p("         %s ok=%v %s", c.Name, c.OK, c.Detail)
				}
			}
		}
	}
}
