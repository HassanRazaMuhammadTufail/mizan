# Phase 4 gate: Outbox and Kafka

**Gate verdict: NOT PASSED.** The broker, the outbox publisher and the
consumer helper are merged and tested, including broker outages, and the
publisher-kill scenario passes in `make prove` on `develop`. But no service on
`develop` publishes an event: wiring the outbox into services (P4.3) is in open
pull requests for ledger, cards, product (#161), customers (#167) and
payments (#182, stacked on #179). Tracing is merged as a platform package only; wiring
it into services is in open pull requests.

Last verified: 2026-12-21, against `develop` at `46225da`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS`
(output in [README.md](README.md#make-prove-on-develop-at-46225da)). Results
for open pull requests are as their descriptions report them.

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
(`p4-6-publisher-kill`) and in the package tests. It cannot run on a real
service yet.

## Gate criteria

ADR-008 phase 4 evidence: publisher killed, broker down: missing events = 0.

| Criterion | Status | Evidence |
|---|---|---|
| Kafka in compose: KRaft, TLS, one ACL set per service (P4.1) | MET on develop (PR #109) | `compose.yaml` (profile `events`), `deploy/kafka/`; `make kafka-check` checks TLS 1.3 only, denied writes, wrong group, no certificate, wrong CA. CI does not run it |
| Outbox publisher: protobuf envelope, advisory-lock lease, order per aggregate (P4.2) | MET on develop (PR #110) | `internal/platform/outbox`: `TestOnlyOnePublisherLeadsAndStandbyTakesOver`, `TestPerAggregateOrderUnderConcurrentWriters`, `TestPublisherKilledMidBatchRedelivers`, `TestLeaseKilledRepeatedlyUnderLoadLosesNothing` (PRs #116, #119 made the kill tests reliable) |
| A publisher that marks before the broker acknowledges loses events (negative control at test level) | MET on develop | `TestMarkBeforeAckLosesEvents` |
| Consumer helper with dedupe, inbox table (P4.4) | MET on develop (PR #118) | `internal/platform/inbox`: `TestDuplicatesAndRedeliveriesApplyOnce`, `TestKilledAfterDBCommitBeforeOffsetCommit`, `TestPoisonIsDeadLetteredAndTheStreamContinues`, `TestGapIsHeldReportedAndFilled`, `TestRebalanceAppliesEverythingOnce`, `TestEndToEndWithOutboxPublisher` |
| Broker down (ADR-008) | MET on develop (PR #164), package level | `internal/platform/inbox/brokerdown_test.go`: `TestBrokerDownOutageKeepsWritingThenDeliversAll`, `TestBrokerDownAtPublisherStartup`. PR #164 also fixed the publisher hanging when the broker froze mid-send. Not a harness scenario |
| Poison messages (ADR-008) | MET on develop, package level | `TestPoisonIsDeadLetteredAndTheStreamContinues`. Not a harness scenario |
| Wire every service's outbox (P4.3) | PARTIAL | Issue #38 (open). On `develop` the ledger has an outbox table and an insert query (`InsertOutboxEvent`), but no `cmd/` starts a publisher and no service writes events. PR #161 (open) wires ledger, cards and product; PR #167 (open) wires customers; PR #182 (open, stacked on #179) wires payments: `payment.settled` written in the transaction that settles the payment, published to `payments.events.v1`, no IBAN or name in the payload |
| OpenTelemetry tracing across gRPC and Kafka (P4.5) | PARTIAL | Platform package merged (PR #149): `internal/platform/otel` `TestGRPCSpansParentChildOverMTLS`, `TestNoPersonalDataInSpans`; `internal/platform/inbox` `TestTraceFollowsEventThroughKafka`. No service or `cmd` on `develop` uses it. Wiring is in PRs #170 (ledger, cards, product, AML, statements, cardnet), #172 (eod), #176 (customers) and #179 (payments), all open. Issue #40 is open |
| Harness scenario: publisher killed under load, every event arrives, applied once and in order (P4.6) | MET on develop (PR #157) | `make prove` on `46225da`: `p4-6-publisher-kill` 19/19 checks, invariants I1, I2, I5, I6, I8, control caught (a consumer without dedupe applies every record) |
| Events from real services reach Kafka | NOT BUILT on develop; PR #182 (open) for payments | Depends on #38. On `develop` the AML end-to-end test publishes synthetic payment events itself. PR #182's `TestPaymentsToAMLEndToEnd` reports five transfers through the payments gRPC API, the outbox, Kafka and the real AML consumer and engine raising one structuring alert, one trace id per payment, and a redelivery adding nothing. PR #183 (open) runs Kafka and AML in `make up`, but its smoke publishes `payment.settled` itself until #182 merges |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 4 as planned |

## Reproduce

On `develop` (Docker needed; the tests start their own Postgres and Kafka):

```bash
go test -race ./internal/platform/outbox/... ./internal/platform/inbox/... ./internal/platform/otel/...
make prove        # p4-6-publisher-kill
make kafka-up kafka-init kafka-check
```

## What is simulated

- The package tests and the harness scenario use a single-node Kafka started
  for the test. The package tests use a plaintext listener; the compose broker
  uses mutual TLS. The TLS path is checked separately by `make kafka-check`.
- In the harness scenario the producer is a test aggregate, not a service,
  because no service writes an outbox on `develop`.
- "Kill the publisher" means terminating the leader's Postgres session, which
  releases its lease. It does not kill an operating system process.

## Known gaps and open decisions

- #38 (P4.3): no service publishes on `develop`. Until PRs #161, #167 and
  #182 merge, the demo cannot run on real services.
- Single broker, no replication, laptop only (the runbook says so).
- No trace viewer is configured on `develop`.
- Issue #41 (P4.6) is open.
