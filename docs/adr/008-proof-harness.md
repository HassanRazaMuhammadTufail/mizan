# ADR-008: The proof harness

**Status:** proposed · **Date:** 2026-12-19 · built so far: `cmd/prove` with scenarios 1–5 and 9, invariants I1–I6 and both negative controls (phase 1 evidence); the gate scenarios of phases 2, 3, 4, 5 (AML typologies and the STR four-eyes workflow; not the agent), 6 (staff API roles; not Kong or the browser), 7 and 8, each with a negative control ([docs/design/proof-harness.md](../design/proof-harness.md))

## Context

Mizan's central claim is that every dirham is accounted for, even when
requests are retried, raced and interrupted by crashes. A claim like that is
only worth what checks it. The harness must be able to fail, must check from
outside the system rather than ask the system about itself, and must report
in a form a reviewer can trust without taking anyone's word.

## Decision

The harness is a separate Go program. It drives the running stack through
its public APIs, injects faults, records every request it sent and every
response it got, and at the end checks invariants against its **own record**,
using a read-only connection as the auditor role. The ledger's own
`verify_ledger()` is a second opinion, not the judge: it runs as part of the
system being tested.

### Invariants

| # | Invariant |
|---|---|
| I1 | Every transaction nets to zero per currency, and so does the whole ledger. |
| I2 | Every stored balance equals the sum of its entries (hot accounts after their queue drains). |
| I3 | Every acknowledged request is in the ledger exactly once. A rejected or unanswered request is there at most once, never twice. |
| I4 | Replaying an idempotency key returns an identical response. The same key with a different body returns 422. |
| I5 | Settled plus released never exceeds the hold. No hold stays open past its expiry plus the worker interval. |
| I6 | No limited account is ever below its limit, sampled during the run, not only at the end. |
| I7 | Every payment reaches settled, failed or returned within a bound, through allowed transitions only. |
| I8 | Every committed outbox event is consumed: missing = 0; duplicates allowed. |
| I9 | Reconciliation against the rail's statement: every planted break is found, and there are no unexplained ones. |

I1, I2, I5 and I6 are recomputed by the harness from its own record of
intended movements, not read from the ledger's counters.

### Faults

- **Network:** Toxiproxy on every hop: latency, timeouts, resets, and a
  connection cut after `COMMIT` so the caller never sees the answer.
- **Crashes:** `docker kill -s KILL` at random moments, and **named
  failpoints** compiled in only for tests (for example: after the hold, before
  the pacs.008 is sent). Random kills mostly land on idle time; failpoints
  guarantee the dangerous moment is hit.
- **The mock rail** answers late, twice, or out of order.
- **Time:** the ledger's test clock, and libfaketime for services.
- **Database restarts.**

### Scenarios for phases 1 to 3

1. Concurrent transfers on shared accounts (I1, I2, I6).
2. Client retry with the same key; same key with a different body (I3, I4).
3. The same key sent concurrently: 409 to one, posted once.
4. Connection cut after `COMMIT` (I3).
5. Ledger killed in the middle of a transfer.
6. Payments crashes between the hold and the pacs.008 (failpoint).
7. Rail times out: nothing is released while the outcome is unknown.
8. Rail confirms twice, or out of order.
9. Hold expiry racing a capture (I5).
10. Negative controls (below).

Later phases add their own: Kafka broker down and poison messages (phase 4);
the daily-limit race and KYC expiring while a payment waits (phase 3, once
payments checks limits); agent faults and the injection corpus (phase 5);
refund then chargeback (phase 7); an end-of-day crash and rerun, and payments
in flight across midnight (phase 8); tamper detection.

### Negative controls

Each run also runs the harness against a deliberately broken build: the
idempotency check disabled, and the outbox publisher skipping events. The
harness must **fail** both. A harness that has never failed proves nothing.

### Report

A JSON file per run, published as a CI artifact and linked from the README:
git commit, image digests, random seed, machine, run length; how many of each
fault **actually landed** (for example "kills during an in-flight transfer:
37"); each invariant's result with counterexample ids on failure; and the
negative controls' results. A short text summary is generated from the JSON.

### Load

Load is measured, not promised: k6 at a constant arrival rate, so that slow
responses do not hide queueing. Results are labelled with the machine and
"laptop, not production", with p50, p95, p99, error classes, and what happens
at twice the saturation rate: clean rejections, and invariants still holding.
Targets (SLOs) belong to a later record.

### Evidence before a phase is called built

| Phase | Evidence |
|---|---|
| 1 Ledger | Rule tests asserting error codes, property tests, harness scenarios 1–5 and 9, a failing negative control |
| 2 Customers | KYC, tier, IBAN and screening table tests with a published list fixture; log search showing no raw ID numbers |
| 3 Payments | Model-based saga test, failpoint crashes, contract checks, mTLS refusal of an unknown caller, scenarios 6–8, reconciliation finding planted breaks |
| 4 Outbox and Kafka | Publisher killed, broker down: missing events = 0 |
| 5 AML and agent | Replayed event streams raise one alert per pattern; agent precision and recall on a labelled set; injection pass/fail table |
| 6 Console and Kong | Negative API tests (no auth, rate limit, malformed, no stack trace); maker-checker in the browser |
| 7 Cards | Partial, multiple and expired captures; refund then chargeback |
| 8 End of day | A rerun after a crash changes nothing; planted reconciliation breaks found |
| 9 Products | Profit and Murabaha schedules match a hand-worked spreadsheet |

## Alternatives considered

**Trust `verify_ledger()` alone.** Rejected: it runs inside the system it
checks.

**Random fault injection only.** Rejected: kills rarely land in the narrow
windows that matter, so the dangerous cases would go untested while the
report looked busy.

**Jepsen itself.** Not used: it targets distributed databases and would cost
more to adapt than a purpose-built harness. Its ideas (a recorded history
checked against a model) are what this design borrows.

## Consequences

**Good.** The project's main claim is backed by a check that can fail and has
been seen to fail.

**Bad.** Failpoints mean a test-only build of each service, which must never
ship.

**Bad.** The harness is real work in every phase, not a one-off.

## Running it (#106)

`make prove` runs the harness in the pinned Go container on the Docker host's
own network (`--network host`, #113), so it reaches the Postgres container's
published port inside the Docker VM and not through Docker Desktop's macOS
port forwarder, which stalls under memory pressure. On Linux CI the same
command runs on the runner's network.

`--idle-in-tx-timeout` (`make prove PROVE_IDLE_IN_TX=5s`) sets
`idle_in_transaction_session_timeout` on the ledger's database login for the
run. It is off by default; it is a safety net, not a fix, because it only
bounds how long a transaction abandoned by a broken network holds its locks.
