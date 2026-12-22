# Phase 4 gate: Outbox and Kafka

**Gate verdict: NOT PASSED, with every criterion in this document met.** The
broker, the outbox publisher, the consumer helper and the outbox wiring in
ledger (with product's contract events), cards, customers and payments are
merged and tested, and the publisher-kill scenario passes in `make prove`.
Compose runs the four publishers, and AML raises its alert in `make smoke`
from the events payments' own publisher sends. Tracing, the last open
criterion, now covers the staff API, recon, the rail and the triage worker
(PR #211), and was read in the trace viewer on the full stack. The verdict
stays NOT PASSED only because the plan ends each gate with the owner's review
of the phase, which has not happened. Issue #41 (P4.6) is open.

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code, test names
and `compose.yaml` were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
`p4-6-publisher-kill` PASS. `make smoke` passed on GitHub's Linux runners
on the same tree (`.github/workflows/stack.yml`, PR #194), and runs nightly
on develop
([how these were checked](README.md#how-these-were-checked)). The Go test
suites were not re-run here; CI runs them on every pull request.

The tracing row was checked later, on PR #211's branch: by hand on the full
stack with the viewer, and in CI (all four `stack.yml` jobs, the smoke with
`make kafka-check`, and the proof harness job).

Tasks: P4.1 to P4.6 (issues #36 to #41). Runbook:
[kafka.md](../runbooks/kafka.md). Decision:
[ADR-003](../adr/003-outbox-over-2pc.md). Design:
[tracing.md](../design/tracing.md).

## The demo, as the plan states it

Kill the publisher mid-stream; every event still arrives once.

The plan says "once". ADR-008 invariant I8 says what is actually promised:
every committed event is consumed (missing = 0), duplicates allowed. The
consumer helper's inbox makes the effect apply once.

On `develop` the demo runs only with a test aggregate, in `make prove`
(`p4-6-publisher-kill`) and in the package tests. Compose now runs the real
services' publishers (PR #195), and `make smoke` shows payments' events
reaching AML through Kafka, but no publisher is killed on the stack, so the
kill-and-redeliver demo has not been run on a real service.

## Gate criteria

ADR-008 phase 4 evidence: publisher killed, broker down: missing events = 0.

| Criterion | Status | Evidence |
|---|---|---|
| Kafka in compose: KRaft, TLS, one ACL set per service (P4.1) | MET on develop (PR #109) | `compose.yaml` (profile `events`), `deploy/kafka/`; `make kafka-check` checks TLS 1.3 only, denied writes, wrong group, no certificate, wrong CA. Since PR #211 `stack.yml` runs it after the smoke |
| Outbox publisher: protobuf envelope, advisory-lock lease, order per aggregate (P4.2) | MET on develop (PR #110) | `internal/platform/outbox`: `TestOnlyOnePublisherLeadsAndStandbyTakesOver`, `TestPerAggregateOrderUnderConcurrentWriters`, `TestPublisherKilledMidBatchRedelivers`, `TestLeaseKilledRepeatedlyUnderLoadLosesNothing` (PRs #116, #119 made the kill tests reliable) |
| A publisher that marks before the broker acknowledges loses events (negative control at test level) | MET on develop | `TestMarkBeforeAckLosesEvents` |
| Consumer helper with dedupe, inbox table (P4.4) | MET on develop (PR #118) | `internal/platform/inbox`: `TestDuplicatesAndRedeliveriesApplyOnce`, `TestKilledAfterDBCommitBeforeOffsetCommit`, `TestPoisonIsDeadLetteredAndTheStreamContinues`, `TestGapIsHeldReportedAndFilled`, `TestRebalanceAppliesEverythingOnce`, `TestEndToEndWithOutboxPublisher` |
| Broker down (ADR-008) | MET on develop (PR #164), package level | `internal/platform/inbox/brokerdown_test.go`: `TestBrokerDownOutageKeepsWritingThenDeliversAll`, `TestBrokerDownAtPublisherStartup`. PR #164 also fixed the publisher hanging when the broker froze mid-send. Not a harness scenario |
| Poison messages (ADR-008) | MET on develop, package level | `TestPoisonIsDeadLetteredAndTheStreamContinues`. Not a harness scenario |
| Wire every service's outbox (P4.3) | MET on develop (PRs #161, #167, #182) | Issue #38 closed. Events are written in the business transaction and each binary can run a publisher (`cmd/{ledger,cards,customers,payments}/publisher.go`, on when `OUTBOX_DATABASE_URL` and `KAFKA_BROKERS` are both set; `TestConfigPublisher`, `TestPublisherOffKeepsEvents`). Product's contract events go through the ledger's outbox (`internal/product/contractevents`; `internal/product` `TestContractEventsKeepInStep`). Tests: ledger `internal/ledger/store` `TestOutbox`; cards `internal/cards/processing` `TestCardProcessing`; customers `internal/customers/store` `TestEmitCommitsAndRollsBackWithTheChange`, `internal/customers/service` `TestCustomerEvents`; payments `internal/payments/store` `TestOutbox` (`payment.settled` to `payments.events.v1`, no IBAN or name in the payload). Since PR #195 compose sets both for the ledger, customers, payments and cards (`compose.yaml`, each with its own `*_outbox_database_url` secret and `KAFKA_BROKERS: kafka:9092`); see the row on real services below |
| OpenTelemetry tracing across gRPC and Kafka (P4.5) | MET on develop (PRs #149, #170, #172, #176, #179, #211) | Platform package: `internal/platform/otel` `TestGRPCSpansParentChildOverMTLS`, `TestNoPersonalDataInSpans`; `internal/platform/inbox` `TestTraceFollowsEventThroughKafka`. Every service and job is wired ([tracing.md](../design/tracing.md)); PR #211 added the last four: `internal/staffapi` `TestStaffCallIsOneTraceWithoutPersonalData`, `internal/recon` `TestReconciliationIsOneTrace`, `internal/rail` `TestRailSubmissionAndCallbacksAreOneTrace`, `internal/aml/triage` `TestOneTracePerAlertAndNoneSentToTheProvider`, and `internal/payments/service` `TestOutboundPaymentIsOneTrace`. Run by hand on the full stack with the opt-in overlay (`deploy/obs/compose.obs.yaml`, Jaeger) on 2026-12-22, with `make smoke` and `make demo-full`: an outbound payment is one trace through payments, customers, the ledger, the rail, its callback, settlement, the outbox and AML's consumer; staff API, recon, end-of-day and triage traces are there; a search of 556 spans for IBANs, account parameters and narratives found none. No automated test reads the viewer |
| Harness scenario: publisher killed under load, every event arrives, applied once and in order (P4.6) | MET on develop (PR #157) | `p4-6-publisher-kill` in `make prove`. CI's run on `23d48ae`'s tree (PR #194) reported 19/19 checks, invariants I1, I2, I5, I6, I8, control caught (a consumer without dedupe applies every record). Its producer is a test aggregate. Issue #41 is open |
| Events from real services reach Kafka | MET on develop (PRs #161, #167, #182, #195); on the stack, checked for payments only | In tests: the ledger, cards, customers and payments tests above each publish their events to a Kafka started for the test, and `internal/payments/service` `TestPaymentsToAMLEndToEnd` sends five transfers through the payments gRPC API, the outbox, Kafka and the real AML consumer and engine, raising one structuring alert, one trace id per payment, a redelivery adding nothing. In the local stack, since PR #195: compose runs all four publishers, and `make smoke` publishes nothing for payments (`deploy/smoke/run.go`, step 7): five transfers and an outbound payment go through payments' outbox and publisher to `payments.events.v1`, AML raises one structuring alert with them as evidence, and the triage worker drafts on it. That passed on GitHub's Linux runners on `23d48ae`'s tree (`stack.yml`, PR #194). Only payments' events are checked on the stack: the ledger's, customers' and cards' publishers run, but nothing in the smoke checks their topics, and nothing consumes `cards.events.v1` (phase 7). `make kafka-ui` (PR #195) shows topics and messages read-only |
| README says what is true | MET on this branch (PR #115 and this change) | PR #115 put the status table on `develop`, but on `23d48ae` its phase 4 row still said compose turns no publisher on and the smoke publishes `payment.settled` itself. This change corrects that row |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed; the tests start their own Postgres and Kafka):

```bash
go test -race ./internal/platform/outbox/... ./internal/platform/inbox/... ./internal/platform/otel/...
go test -race ./internal/ledger/store/... ./internal/cards/processing/... ./internal/customers/... ./internal/payments/...
make prove        # p4-6-publisher-kill
make kafka-up kafka-init kafka-check
make up && make smoke   # payments' publisher feeds AML over Kafka
make kafka-ui           # read-only view of the topics, after make up
```

## What is simulated

- The package tests and the harness scenario use a single-node Kafka started
  for the test. The package tests use a plaintext listener; the compose broker
  uses mutual TLS. The TLS path is checked separately by `make kafka-check`.
- In the harness scenario the producer is a test aggregate, not a service.
- "Kill the publisher" means terminating the leader's Postgres session, which
  releases its lease. It does not kill an operating system process.
- In the local stack the services' own publishers send the events (PR #195).
  Nothing kills a publisher there.

## Known gaps and open decisions

- The owner's review of the phase is the only open item.
- Payments starts a new, linked trace for every caller, internal ones too, so
  a staff call that reaches payments shows as two traces. The ISO 8583 card
  exchange is not traced ([tracing.md](../design/tracing.md)). Trace ids sent
  by outside callers are removed by Kong (PR #213).
- Only payments' events are checked end to end on the stack; nothing
  consumes `cards.events.v1`, `ledger.events.v1` or `customers.events.v1`
  there.
- Tracing to a viewer is opt-in (`deploy/obs/compose.obs.yaml`, Jaeger, in memory, plaintext OTLP inside the compose network); no collector, and `make up` does not start it.
- Single broker, no replication, laptop only (the runbook says so).
- Issue #41 (P4.6) is open.
