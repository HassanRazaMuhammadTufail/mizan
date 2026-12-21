# Phase 4 gate: Outbox and Kafka

**Gate verdict: NOT PASSED.** The broker, the outbox publisher and the
consumer helper are merged and tested, and the publisher-kill scenario exists
in open PR #157. But only the ledger writes to an outbox, no binary on
`develop` runs the publisher, and tracing is in an open pull request. Task P4.3
(wire every service's outbox) is not built.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, test
names and pull request text; nothing was re-run for this document.

Tasks: P4.1 to P4.6 (issues #36 to #41). Runbook:
[kafka.md](../runbooks/kafka.md). Decision:
[ADR-003](../adr/003-outbox-over-2pc.md).

## The demo, as the plan states it

Kill the publisher mid-stream; every event still arrives once.

The plan says "once". ADR-008 invariant I8 says what is actually promised:
every committed event is consumed (missing = 0), duplicates allowed. The
consumer helper's inbox makes the effect apply once.

## Gate criteria

ADR-008 phase 4 evidence: publisher killed, broker down: missing events = 0.

| Criterion | Status | Evidence |
|---|---|---|
| Kafka in compose: KRaft, TLS, one ACL set per service (P4.1) | MET on develop (PR #109) | `compose.yaml` (profile `events`), `deploy/kafka/`; `make kafka-check` checks TLS 1.3 only, denied writes, wrong group, no certificate, wrong CA. This check is not part of CI |
| Outbox publisher: protobuf envelope, advisory-lock lease, order per aggregate (P4.2) | MET on develop (PR #110) | `internal/platform/outbox`: `TestOnlyOnePublisherLeadsAndStandbyTakesOver`, `TestPerAggregateOrderUnderConcurrentWriters`, `TestPublisherKilledMidBatchRedelivers`, `TestLeaseKilledRepeatedlyUnderLoadLosesNothing` (PRs #116, #119 made the kill tests reliable) |
| A publisher that marks before the broker acknowledges loses events (negative control at test level) | MET on develop | `TestMarkBeforeAckLosesEvents` |
| Consumer helper with dedupe, inbox table (P4.4) | MET on develop (PR #118) | `internal/platform/inbox`: `TestDuplicatesAndRedeliveriesApplyOnce`, `TestKilledAfterDBCommitBeforeOffsetCommit`, `TestPoisonIsDeadLetteredAndTheStreamContinues`, `TestGapIsHeldReportedAndFilled`, `TestEndToEndWithOutboxPublisher` |
| Wire every service's outbox (P4.3) | NOT BUILT | Issue #38 (open). Only the ledger inserts into an outbox (`ledger.outbox`, `InsertOutboxEvent`). Customers, payments and cards write none. No `cmd/` starts the publisher |
| OpenTelemetry tracing across gRPC and Kafka, `obs` profile (P4.5) | PARTIAL, PR #149 (open) | PR text: platform package only; `TestTraceFollowsEventThroughKafka` passes; no service or `cmd` is wired, off unless `TRACING_ENDPOINT` is set. The compose `obs` profile name appears in `compose.yaml`'s header; no trace viewer is configured on develop |
| Harness scenario: publisher killed under load, every event arrives, applied once and in order (P4.6) | MET in PR #157 (open) | `p4-6-publisher-kill` in `internal/prove/gate_p4.go` on branch `p8/gate-scenarios-4-7-8`; PR text reports 19 of 19 checks, with a control caught (a consumer without dedupe double-applies) |
| Broker down and poison messages scenario | PARTIAL | Poison handling is a package test (above). No broker-down test exists; ADR-008 lists it |
| Events from real services reach Kafka | NOT BUILT | Depends on #38. The AML end-to-end test publishes synthetic payment events itself |
| README and pages say what is true | NOT BUILT | The README still lists phase 4 as planned |

## Reproduce

On `develop` (Docker needed; the tests start their own Postgres and Kafka):

```bash
go test -race ./internal/platform/outbox/... ./internal/platform/inbox/...
go test -race -run 'TestPublisherKilledMidBatchRedelivers|TestLeaseKilledRepeatedlyUnderLoadLosesNothing' \
  ./internal/platform/outbox/
make kafka-up kafka-init kafka-check
```

From PR #157's branch: `make prove` (scenario `p4-6-publisher-kill`).

## What is simulated

- The package tests and the harness scenario use a single-node Kafka started
  for the test. The package tests use a plaintext listener; the compose broker
  uses mutual TLS. The TLS path is checked separately by `make kafka-check`.
- In the harness scenario the producer is a test aggregate, not a service,
  because no service writes an outbox yet (PR #157's own description).
- "Kill the publisher" means terminating the leader's Postgres session, which
  releases its lease. It does not kill an operating system process.

## Known gaps and open decisions

- #38 (P4.3): the outbox is not wired into customers, payments, cards or the
  AML service. Until it is, the demo cannot run on real services.
- Single broker, no replication, laptop only (the runbook says so).
- Publisher process: nothing starts it in compose.
