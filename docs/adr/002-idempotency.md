# ADR-002 — Idempotency for money movement

**Status:** proposed (revised) · **Date:** 2026-12-17 · Revised 2026-12-19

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

Idempotency works at **two levels**, because a payment crosses two services
with separate databases:

- **The public API, in the payments service.** Keys are unique per API client:
  the client id comes from Kong's authenticated identity, never from the
  request body. Kept for at least 24 hours.
- **The ledger.** Payments sends the ledger a key derived from the saga step,
  such as `pay:<payment id>:hold`, so a retried step can never post twice. The
  ledger keeps its keys forever, unique per calling service
  ([ledger schema](../design/ledger-schema.md), R8).

```sql
-- payments service database
CREATE TABLE idempotency_keys (
  client_id       TEXT        NOT NULL,           -- from Kong, not the body
  key             TEXT        NOT NULL,
  request_hash    BYTEA       NOT NULL,
  state           TEXT        NOT NULL,           -- in_progress | completed
  response_status INT,
  response_body   JSONB,
  payment_id      UUID,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (client_id, key)
);
```

No foreign key to the ledger: it is another service's database. The ledger's
transaction ids are stored on the payment as plain values.

The flow, with the ordering that matters:

1. `INSERT ... ON CONFLICT DO NOTHING` the key as `in_progress`, **and commit
   it**, together with the payment row in state `created`. **This is the
   lock.** Insert, do not check-then-insert — the gap between a `SELECT` and an
   `INSERT` is exactly where two concurrent retries both decide to proceed. It
   must be committed before anything leaves the service, because the saga calls
   the ledger and the rail, and a concurrent retry can only see a committed
   claim.
2. If the insert claimed no row, the key already exists:
   - `completed` → return the stored response verbatim.
   - `in_progress` → return **409**. A concurrent attempt holds it. Do not wait
     and do not guess; the client retries and gets the stored result.
3. If the insert won, run the saga. Each step calls the ledger with its own
   derived key, so a step retried after a crash is answered from the ledger's
   record instead of posting again. When the payment reaches a final state,
   the response is stored and the key marked `completed` in the same
   transaction as the payment's final state.
4. A key left `in_progress` by a crash is not an error: the saga recovery
   picks the payment up from its last committed state and finishes it, and
   the stored response is written then.

**`request_hash` guards against key reuse.** If the same key arrives with a
different body, that is a client bug — return **422**, never silently serve the
old response for a request that was not made.

In the ledger, every posting first locks its accounts in **account id order**
(`lock_accounts`, including the accounts of a hold being settled), because two
simultaneous transfers between the same pair of accounts in opposite
directions would otherwise deadlock.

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

**Rely on database unique constraints alone.** Insufficient at the API. A
constraint prevents the duplicate write but gives the client an error instead
of the original result, so the client cannot tell "already done" from
"failed". Inside the ledger, where the caller is our own saga, the unique key
is enough: payments looks the transaction up by its key.

**One global key space.** Rejected: two API clients could collide on a key, or
one could replay another's. Keys are scoped per client.

## Consequences

**Good.** Retries are safe by construction, not by convention. Kafka
redelivery, client timeouts and load-balancer retries all become harmless.

**Bad.** Clients must participate — a client that omits the header is rejected,
and that is a deliberate hard failure rather than a silent fallback.

**Bad.** The payments key table grows and needs reaping. Completed keys
older than 24 hours are deleted on a schedule; the window is a judgement call,
long enough to outlive any realistic retry and short enough to stay cheap. The
ledger's keys are never deleted: they are part of the transaction record.

**Note on terminology.** "Idempotent" here means *the operation happens exactly
once and later attempts observe that first outcome*. It does not mean the
handler is a pure function — it manifestly is not.
