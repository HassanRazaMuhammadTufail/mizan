# ADR-003 — Outbox pattern over two-phase commit

**Status:** proposed (revised) · **Date:** 2026-12-17 · Revised 2026-12-21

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
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id      UUID        NOT NULL UNIQUE,   -- consumers deduplicate on this
  topic         TEXT        NOT NULL,
  aggregate_id  UUID        NOT NULL,          -- also the Kafka message key
  event_type    TEXT        NOT NULL,
  payload       JSONB       NOT NULL,          -- ids only, no personal data
  headers       JSONB       NOT NULL DEFAULT '{}',  -- traceparent, schema version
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

A separate publisher reads unpublished rows, publishes each to Kafka keyed by
`aggregate_id`, and marks them published. If it crashes mid-flight it
republishes on restart. **Only one publisher is active at a time**: it holds a
Postgres advisory lock as a lease, and a standby takes over when the lease is
released or its session dies.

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
schema is explicit and decoupled from table layout. Trace context travels in
the headers, so one trace follows a payment from the API through Kafka to AML.

**Ordering, stated precisely.** Transactions commit out of `id` order, so `id`
order is not commit order across the table. What consumers need is order per
aggregate (per account or payment). Writes to one aggregate are serialised by
its row lock and the outbox row is written after the lock is taken, so one
aggregate's events are committed in order; one publisher sends them in order
to one Kafka partition (same key).

That order can still break on the way: a batch that fails part-way is resent
from each aggregate's first unacknowledged event, so a consumer can read
`1 2 4 3 4`; a lease handover can deliver duplicates. "Ignore anything older
than what you have seen" is therefore wrong: it applies 4 on first sight and
then drops 3 as old, losing it for good. The consumer rule
(`internal/platform/inbox`) is exact. Per consumer group and stream
(producer, aggregate type, aggregate id), with `n` the last sequence applied:

- sequence `n+1`: apply it, in the same database transaction that records it
  in the inbox and moves `n`;
- sequence `<= n`: a duplicate; skip it (counted);
- sequence `> n+1`: a gap; do not apply it and do not commit the Kafka offset
  past it. Keep reading the partition, because the resend that fills the gap
  comes after it, and close the gap once `n` reaches the highest sequence
  seen. A gap open longer than a bounded wait is reported (log and metric)
  for an operator, and is never skipped automatically.

Kafka offsets are committed only after the database commit, so a consumer
that dies in between re-reads records the inbox already holds and skips
them: the handler's effect happens once per group (effectively once), on top
of at-least-once delivery.

**Bad.** Added latency — events appear downstream after the publisher polls,
not at commit. Polling every 100ms bounds this acceptably for AML and
reporting. Anything needing true real-time delivery would need a different
mechanism, and nothing in scope does.

**Bad.** The outbox table is write-heavy and needs reaping; published rows are
deleted after 7 days. The database refuses to delete an unpublished row.

**Bad.** One active publisher limits throughput and is a single point of
failure for event flow until the standby takes the lease. An earlier draft
ran several replicas with `SKIP LOCKED`; that was wrong, because two replicas
can send one aggregate's events in either order. If one publisher ever becomes
the bottleneck, the fix is to split the outbox by aggregate hash, one lease
per slice, not to let replicas race.

## Broker outage (tested)

`internal/platform/inbox/brokerdown_test.go` freezes the Kafka container (`docker pause`, so the port stays mapped and clients see timeouts, not refusals) for longer than every producer timeout while writers keep committing. Writes are unaffected; the publisher keeps its lease, fails a round at the delivery timeout, backs off by `LeaseRetry`, marks nothing that was not acknowledged, and its lag gauge grows. On resume everything is delivered, applied once and in order per aggregate, and lag returns to 0. A publisher started while the broker is down logs and retries instead of exiting.

The test found one defect: with idempotent writes and no `AllowIdempotentProduceCancellation`, a batch whose request was in flight when the broker froze could not be failed, so the delivery timeout never fired and shutdown also hung until the broker returned. The publisher now sets that option; the price is a possible duplicate, which the at-least-once contract and the inbox already absorb.
