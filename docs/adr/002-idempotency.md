# ADR-002 — Idempotency for money movement

**Status:** proposed · **Date:** 2026-12-17

## Context

A client sends `POST /transfers`. The server commits. The response is lost to a
timeout. The client retries.

If that retry moves money a second time, the system is broken — and this is not
an edge case, it is the **normal behaviour of every network**. Mobile clients
retry aggressively. Load balancers time out mid-request. Kafka consumers
redeliver on rebalance. Any of these produces a duplicate attempt at a
money-moving operation.

The system must make the second attempt a no-op that returns the first
attempt's result. Not an error — the *same answer*, because from the client's
perspective nothing new happened.

## Decision

Every money-moving endpoint requires an **`Idempotency-Key` header**, supplied
by the client, unique per logical operation.

```sql
CREATE TABLE idempotency_keys (
  key             TEXT PRIMARY KEY,
  request_hash    BYTEA       NOT NULL,
  state           TEXT        NOT NULL,  -- in_progress | completed
  response_status INT,
  response_body   JSONB,
  transaction_id  UUID        REFERENCES ledger_transactions(id),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

The flow, with the ordering that matters:

1. `INSERT ... ON CONFLICT DO NOTHING` the key as `in_progress`. **This is the
   lock.** Insert, do not check-then-insert — the gap between a `SELECT` and an
   `INSERT` is exactly where two concurrent retries both decide to proceed.
2. If the insert claimed no row, the key already exists:
   - `completed` → return the stored response verbatim.
   - `in_progress` → return **409**. A concurrent attempt holds it. Do not wait
     and do not guess; the client retries and gets the stored result.
3. If the insert won, do the work and write the ledger entries **and** the
   completed idempotency record **in one database transaction**. Either both
   land or neither does.

**`request_hash` guards against key reuse.** If the same key arrives with a
different body, that is a client bug — return **422**, never silently serve the
old response for a request that was not made.

The transfer itself takes row locks in **deterministic account order** (sorted
by account ID), because two simultaneous transfers between the same pair of
accounts in opposite directions will otherwise deadlock.

## Alternatives considered

**Server-generated keys.** Useless. The client cannot send a key it does not
have on the retry — which is the entire scenario.

**Deduplicate on `(account, amount, timestamp)`.** Rejected. A customer paying
the same merchant the same amount twice in a minute is a real transaction, not
a duplicate. Natural-key dedupe cannot distinguish a retry from a repeat, and
guessing wrong means silently swallowing a genuine payment.

**Redis for the key store.** Rejected. The key record and the ledger entries
must commit atomically. Split across two systems, a crash between them leaves a
key marked complete with no money moved, or money moved with no key — both
worse than the problem being solved. Postgres holds both.

**Rely on database unique constraints alone.** Insufficient. A constraint
prevents the duplicate write but gives the client an error instead of the
original result, so the client cannot tell "already done" from "failed".

## Consequences

**Good.** Retries are safe by construction, not by convention. Kafka
redelivery, client timeouts and load-balancer retries all become harmless.

**Bad.** Clients must participate — a client that omits the header is rejected,
and that is a deliberate hard failure rather than a silent fallback.

**Bad.** The key table grows and needs reaping. Keys older than 24 hours are
deleted on a schedule; the window is a judgement call, long enough to outlive
any realistic retry and short enough to stay cheap.

**Note on terminology.** "Idempotent" here means *the operation happens exactly
once and later attempts observe that first outcome*. It does not mean the
handler is a pure function — it manifestly is not.
