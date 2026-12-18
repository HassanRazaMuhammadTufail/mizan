# ADR-006 — Hot accounts: batched balance updates for internal accounts

**Status:** accepted · **Date:** 2026-12-19

> Designed, not built. Nothing here has run yet; the throughput claims below are
> what the proof harness will measure, not results.

## Context

Account balances are stored on the account row and updated in the same
database transaction as the entries (the entries stay the source of truth).
Accounts that a balance limit applies to are locked with `SELECT ... FOR UPDATE`
in account-id order before the funds check.

Some internal accounts appear in a large share of all transactions:

- the **fee income** account, credited by almost every transfer that charges a fee;
- the **rail settlement** account, touched by every payment to or from the mock rail.

In Postgres, updating a row's balance holds that row's lock until commit, even
without `FOR UPDATE`. Every transaction touching a hot account therefore queues
behind one row, and system-wide throughput is capped by how fast that single
row can be updated. This is the "hot account" (热点账户) problem, and it is
well documented: Modern Treasury names the bank settlement account as its
canonical hot account, and Chinese bank-core practice treats it as a standard
design concern.

## Decision

**Hot internal accounts have their balance updated in batches, not in the
transfer's transaction.**

1. Accounts are flagged `hot`. The database rejects a balance limit on any hot
   account, so no funds check ever depends on a hot account's balance.
2. A transfer touching a hot account writes its entries in its own transaction,
   as always, plus one row per hot account in a `balance_deltas` queue table.
   It does not update the hot account's balance row, so it takes no lock on it.
3. A background worker claims waiting deltas with `FOR UPDATE SKIP LOCKED`,
   adds them to the account's stored balance and deletes them, in one
   transaction. The queue is working state, not ledger history, so deleting
   from it does not break the append-only rule on entries.
4. A hot account's current balance is its stored balance plus the sum of its
   waiting deltas. That is exact at any moment, not eventually.
5. Customer accounts are unchanged: locked in id order, balance updated in the
   same transaction as the entries.

**Why a queue table rather than a watermark on entry ids.** Entries are
append-only, so they cannot be marked "applied". A watermark ("everything after
entry N is unapplied") is wrong under concurrency: sequence values are assigned
at insert but transactions commit out of order, so an entry with a smaller id
can commit after the worker has moved past it and would never be counted. An
explicit queue row, written in the same transaction as the entry, cannot be
skipped.

## What others do

- **Modern Treasury** routes each entry: entries with a balance condition take
  the account lock and run serially; all others go to a queue and a job applies
  them in batches, targeting 60 seconds with p90 around 1 second. This decision
  is the same split, kept inside Postgres.
- **Chinese bank cores** pick a strategy by the account's direction of change.
  Mostly-credited hot accounts: write detail rows immediately, aggregate into
  the balance on a schedule. Mostly-debited: split into sub-accounts. Both: a
  combination. Our fee and settlement accounts are the first kind.
- **Uber** batches each hot account's operations into 250 ms windows, one read
  and one write per batch, and explicitly rejected sub-accounts because they
  break the single-balance concept.
- **TigerBeetle** avoids row locks entirely by processing all writes on a single
  core, and argues that sharding fails because hot accounts make their own
  shards the bottleneck. That is a different database, not an option here.

## Alternatives considered

**Lock the hot account like any other.** Correct and simple, and it caps the
whole bank at one row's update rate. Rejected for the fee and settlement
accounts; kept for everything else.

**Split the hot account into sub-accounts.** Credit a random one of N rows and
sum them for reads. Works, and is the standard answer for hot accounts that are
*debited* and need a funds check. Rejected here: our hot accounts need no funds
check, and sub-accounts complicate reporting and reconciliation for no gain.

**Rate-limit transfers.** Protects the database by refusing customers.
Rejected; industry write-ups list it as the option not used in production.

## Consequences

**Good.** Transfers no longer serialise on internal accounts. The zero-sum
invariant and append-only entries are untouched: only the timing of a balance
cache changes, and the cache is still exact on read.

**Bad.** One more moving part: a worker, a queue table, and a read path that
adds waiting deltas. If the worker stops, hot-account reads get slower as the
queue grows, but stay correct.

**Bad.** The rule "no limit on a hot account" must be enforced, or a future
change could quietly make a funds check depend on a batched balance.

**Verification.** The proof harness runs the same load with the fee account in
normal mode and in batch mode and reports both throughputs, and checks that
every hot account's balance equals the sum of its entries after the queue
drains.

## Out of scope for v1

**Hot customer accounts.** A large merchant that is debited as often as it is
credited needs a funds check, so batching its balance is not safe. The known
options are Uber-style per-account batching windows, or sub-accounts with
top-ups between them as in Chinese bank cores. Neither is in v1; this is the
next hot-account problem to pick up.
