# Phase 4 gate: Outbox and Kafka

**Gate verdict: NOT PASSED.** The broker, the outbox publisher, the consumer
helper and the outbox wiring in ledger (with product's contract events),
cards, customers and payments are merged and tested, and the publisher-kill
scenario is in `make prove`. Three things stand in the way: compose starts no
outbox publisher, so in the local stack every service's events stay in its
outbox and `make smoke` publishes `payment.settled` itself; tracing reaches a
trace viewer only through an opt-in overlay that `make up` does not start, and
the staff API and recon are not traced;
and the README update is in PR #115 (open).

Last verified: 2026-12-21, against `develop` at `4f8592f`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS` ([output](README.md#make-prove-on-develop-at-4f8592f))
(output in [README.md](README.md)). `make up && make smoke` was run on the
same tree and printed `smoke run: OK` and `smoke verify: OK`. The Go test
suites were not re-run here; CI runs them on every pull request.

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
(`p4-6-publisher-kill`) and in the package tests. The services now write
outbox events and their binaries can run a publisher, but the scenario still
uses a test aggregate as its producer, and compose runs no publisher, so the
demo has not been run on a real service.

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
| Wire every service's outbox (P4.3) | MET on develop (PRs #161, #167, #182) | Issue #38 closed. Events are written in the business transaction and each binary can run a publisher (`cmd/{ledger,cards,customers,payments}/publisher.go`, on when `OUTBOX_DATABASE_URL` and `KAFKA_BROKERS` are both set; `TestConfigPublisher`, `TestPublisherOffKeepsEvents`). Product's contract events go through the ledger's outbox (`internal/product/contractevents`; `internal/product` `TestContractEventsKeepInStep`). Tests: ledger `internal/ledger/store` `TestOutbox`; cards `internal/cards/processing` `TestCardProcessing`; customers `internal/customers/store` `TestEmitCommitsAndRollsBackWithTheChange`, `internal/customers/service` `TestCustomerEvents`; payments `internal/payments/store` `TestOutbox` (`payment.settled` to `payments.events.v1`, no IBAN or name in the payload). Compose sets neither variable for any service: see the row on real services below |
| OpenTelemetry tracing across gRPC and Kafka (P4.5) | PARTIAL | Platform package (PR #149): `internal/platform/otel` `TestGRPCSpansParentChildOverMTLS`, `TestNoPersonalDataInSpans`; `internal/platform/inbox` `TestTraceFollowsEventThroughKafka`. Wired into ledger, cards, customers, payments, AML, product, statements and eod by PRs #170, #172, #176 and #179 (table in [tracing.md](../design/tracing.md); e.g. `internal/payments/service` `TestNoPersonalDataInPaymentsSpans`, `cmd/eod` `TestRunIsOneTrace`). Issue #40 is closed. An opt-in overlay, `deploy/obs/compose.obs.yaml` (profile `obs`), adds Jaeger and sets `TRACING_ENDPOINT` on the wired services; `make up` does not use it, so the default stack exports no spans. The overlay was not run for these documents. The staff API, recon and the triage worker are not traced; cardnet loads the configuration only |
| Harness scenario: publisher killed under load, every event arrives, applied once and in order (P4.6) | MET on develop (PR #157) | `p4-6-publisher-kill` in `make prove`. On `4f8592f` it reported 19/19 checks, invariants I1, I2, I5, I6, I8, control caught (a consumer without dedupe applies every record); `internal/prove/gate_p4.go` is unchanged since. Its producer is a test aggregate. Issue #41 is open |
| Events from real services reach Kafka | PARTIAL | In tests: the ledger, cards, customers and payments tests above each publish their events to a Kafka started for the test, and `internal/payments/service` `TestPaymentsToAMLEndToEnd` sends five transfers through the payments gRPC API, the outbox, Kafka and the real AML consumer and engine, raising one structuring alert, one trace id per payment, a redelivery adding nothing. In the local stack: no. `compose.yaml` sets `OUTBOX_DATABASE_URL` and `KAFKA_BROKERS` for no service, so events stay in each outbox, and `make smoke` publishes `payment.settled` to `payments.events.v1` itself as the `payments` certificate ([services.md](../runbooks/services.md), "When something lands") |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists every phase as planned |

## Reproduce

On `develop` (Docker needed; the tests start their own Postgres and Kafka):

```bash
go test -race ./internal/platform/outbox/... ./internal/platform/inbox/... ./internal/platform/otel/...
go test -race ./internal/ledger/store/... ./internal/cards/processing/... ./internal/customers/... ./internal/payments/...
make prove        # p4-6-publisher-kill
make kafka-up kafka-init kafka-check
```

## What is simulated

- The package tests and the harness scenario use a single-node Kafka started
  for the test. The package tests use a plaintext listener; the compose broker
  uses mutual TLS. The TLS path is checked separately by `make kafka-check`.
- In the harness scenario the producer is a test aggregate, not a service.
- "Kill the publisher" means terminating the leader's Postgres session, which
  releases its lease. It does not kill an operating system process.
- In the local stack `make smoke` publishes the `payment.settled` events that
  payments' publisher would, because compose does not turn the publisher on.

## Known gaps and open decisions

- Compose runs no outbox publisher. Turning payments' on needs the publisher
  login's DSN, the brokers, and `make smoke` no longer publishing, or AML
  would see each payment twice ([services.md](../runbooks/services.md)). The
  producers' Write ACLs on their own topics are already in
  `deploy/kafka/init.sh`.
- Tracing to a viewer is opt-in (`deploy/obs/compose.obs.yaml`, Jaeger, in memory, plaintext OTLP inside the compose network); no collector, and `make up` does not start it.
- Single broker, no replication, laptop only (the runbook says so).
- Issue #41 (P4.6) is open.
