# ADR-003 — Outbox pattern over two-phase commit

**Status:** accepted · **Date:** 2026-12-17

## Context

When a transfer commits, other parts of the system need to know: AML monitoring
scores it, reporting ingests it, the customer gets a notification. That means
writing to Postgres **and** publishing to Kafka.

Those are two systems. There is no shared transaction. So there is a window:

```
BEGIN; INSERT entries; COMMIT;     ← committed
                                   ← crash here
kafka.Publish(event)               ← never runs
```

The money moved and nothing downstream knows. AML never scored it. Reporting
undercounts. Reverse the order and it is worse — an event published for a
transfer that then fails to commit, and consumers act on money that never moved.

This is the dual-write problem, and it has no solution that keeps the two
writes independent.

## Decision

**Transactional outbox.** The event is written to Postgres, in the same
transaction as the ledger entries:

```sql
CREATE TABLE outbox (
  id            BIGSERIAL PRIMARY KEY,
  aggregate_id  UUID        NOT NULL,
  event_type    TEXT        NOT NULL,
  payload       JSONB       NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  published_at  TIMESTAMPTZ
);
```

```
BEGIN;
  INSERT INTO ledger_entries ...;
  INSERT INTO outbox ...;
COMMIT;                            ← one atomic unit, no window
```

A separate publisher process reads unpublished rows in `id` order, publishes to
Kafka, and marks them published. If it crashes mid-flight it republishes on
restart.

**Consumers must therefore be idempotent**, because this guarantees *at least
once*, never *exactly once*. Exactly-once delivery across a process boundary
does not exist; what exists is at-least-once delivery plus idempotent
consumers, which is observationally equivalent and actually achievable. Event
IDs are stable, so a consumer that has seen an ID can skip it (see
[ADR-002](002-idempotency.md)).

## Alternatives considered

**Two-phase commit (XA) across Postgres and Kafka.** Rejected. Kafka's
transaction support does not participate in an XA coordinator with Postgres in
any way worth running in production. Beyond that, 2PC blocks: if the
coordinator dies between prepare and commit, participants hold locks
indefinitely. Trading a rare lost event for a system-wide stall under
coordinator failure is a bad trade when the ledger is the thing being locked.

**Publish first, then commit.** Rejected, and worse than the problem.
Downstream consumers would act on transfers that never happened — AML alerts
for phantom payments, notifications for money that did not move. A missing
event is recoverable; a fabricated one is not.

**Change data capture off the WAL (Debezium).** A genuinely good alternative,
and the one I would reach for at larger scale — it needs no outbox table and no
publisher process. Rejected *here* for two reasons: it couples the event schema
to the physical table schema, so a column rename becomes a downstream breaking
change; and it adds Kafka Connect as operational surface for a system that does
not yet need it. The outbox keeps the event contract explicit and separate from
storage layout. Worth revisiting if publisher throughput ever becomes the
bottleneck.

**Dual writes with retry and a reconciliation job.** Rejected. This is the
original problem plus a cron job that notices it afterwards. It makes the
window narrower, not absent, and "eventually we detect the discrepancy" is not
a guarantee — it is an apology.

## Consequences

**Good.** No lost events and no phantom events, under any crash. The event
schema is explicit and decoupled from table layout. Ordering per aggregate is
preserved by reading in `id` order.

**Bad.** Added latency — events appear downstream after the publisher polls,
not at commit. Polling every 100ms bounds this acceptably for AML and
reporting. Anything needing true real-time delivery would need a different
mechanism, and nothing in scope does.

**Bad.** The outbox table is write-heavy and needs reaping; published rows are
deleted after 7 days.

**Bad.** The publisher is a single point of failure for event flow. It runs
with multiple replicas using `SELECT ... FOR UPDATE SKIP LOCKED` so replicas do
not duplicate work, while accepting that `SKIP LOCKED` relaxes strict global
ordering. Per-aggregate ordering, which is what consumers actually depend on,
is preserved by partitioning on `aggregate_id`.
