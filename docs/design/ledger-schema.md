# Ledger schema

**Status:** proposed, under review · **Date:** 2026-12-19

The ledger service's PostgreSQL schema: [`ledger-schema.sql`](ledger-schema.sql).
It implements [ADR-001](../adr/001-double-entry-ledger.md) (revised) and
[ADR-006](../adr/006-hot-accounts.md). It is a design document, not a migration
yet: once agreed, it becomes the ledger service's first migration.

## Tables

| Table | What it holds | Can change? |
|---|---|---|
| `currencies` | ISO code and minor units (AED: 2) | Reference data |
| `accounts` | Type, currency, limit, hot flag, four running balance counters, version | Balances only, and only through database functions |
| `ledger_transactions` | One row per business event: kind, idempotency key, pending or reversal link, dates | Never: append-only |
| `ledger_entries` | Two or more legs per transaction: account, currency, side, positive amount | Never: append-only |
| `balance_deltas` | Balance changes waiting to be applied to hot accounts (ADR-006) | Rows deleted once applied |
| `outbox` | Events to publish to Kafka (ADR-003, still under review) | `published_at` only |

Transaction kinds: `posted` (ordinary movement), `pending` (a hold),
`post_pending` (settles a hold, fully or partly), `void_pending` (cancels or
expires a hold, no entries).

## Rules the database enforces

The service connects as `mizan_ledger_app`, which can insert transactions and
entries and read everything, and nothing else. Balances change only through
`SECURITY DEFINER` functions that run when entries are inserted.

| Rule | How |
|---|---|
| Debits equal credits, per currency | Deferred trigger on the transaction row, once at commit |
| At least two entries (none for a void) | Same trigger |
| No legs added to a transaction later | Entry trigger compares the parent's creating transaction id with the current one |
| Entry currency matches its account | Foreign key on `(account_id, currency)` |
| No overdraft beyond the limit | `CHECK` constraint on the account row, evaluated on every balance update; pending debits count |
| Hot accounts carry no limit | `CHECK` constraint |
| History cannot be edited | No `UPDATE`/`DELETE` grant, plus triggers that reject `UPDATE`, `DELETE`, `TRUNCATE` even from the owner |
| Balances cannot be written directly | No `UPDATE` grant on `accounts`; balance columns not grantable on insert |
| A hold is settled or voided once | Partial unique index on `pending_id` |
| A settlement cannot exceed the hold, leg by leg | Commit-time trigger |
| An expired hold cannot be settled | Insert trigger |
| Only posted money can be reversed, once | Insert trigger plus unique `reverses_id` |
| An idempotency key is used once | Unique constraint, kept forever |

## How the service writes a transfer

```sql
BEGIN;
SELECT lock_accounts(ARRAY[from_id, to_id, fee_id]);   -- id order; hot accounts skipped
INSERT INTO ledger_transactions (id, kind, idempotency_key, request_hash) VALUES (...);
INSERT INTO ledger_entries (transaction_id, account_id, currency, side, amount) VALUES (...), (...), (...);
INSERT INTO outbox (aggregate_id, event_type, payload) VALUES (...);
COMMIT;   -- the balance check runs here
```

Balances are read from the `account_balances` view, which adds waiting hot
account deltas, so it is exact for every account. `verify_ledger()` recomputes
every balance from the entries and returns one row per problem.

## Tested

Run on PostgreSQL 17.12 in a throwaway Docker container on 2026-12-19. Rule
tests: [`ledger-schema-tests.sql`](ledger-schema-tests.sql).

```
PASS  unbalanced transaction  -> rejected: ... does not balance in AED
PASS  one-leg transaction  -> rejected: ... has 1 entries; at least 2 required
PASS  transaction with no entries  -> rejected: ... has 0 entries; at least 2 required
PASS  overdraft  -> rejected: ... violates check constraint "debits_within_credits"
PASS  pending debit counts against funds  -> rejected: ... "debits_within_credits"
PASS  posting a pending transfer twice  -> rejected: ... "one_resolution_per_pending"
PASS  post larger than the hold  -> rejected: post of ... exceeds the pending amount
PASS  USD entry on an AED account  -> rejected: ... foreign key constraint
PASS  adding an entry to an old transaction  -> rejected: entries can only be added in the transaction that created ...
PASS  UPDATE an entry  -> rejected: permission denied for table ledger_entries
PASS  DELETE a transaction  -> rejected: permission denied for table ledger_transactions
PASS  writing a balance directly  -> rejected: permission denied for table accounts
PASS  opening an account with a balance  -> rejected: permission denied for table accounts
PASS  hot account with a limit  -> rejected: ... "hot_accounts_have_no_limit"
PASS  reusing an idempotency key  -> rejected: ... "ledger_transactions_idempotency_key_key"
PASS  reversing a pending transfer  -> rejected: only posted money can be reversed
PASS  calling the balance function directly  -> rejected: permission denied for function apply_to_account
PASS  reversing the same transaction twice  -> rejected: ... "ledger_transactions_reverses_id_key"
PASS  owner UPDATE of an entry  -> rejected: ledger_entries is append-only: UPDATE is not allowed
PASS  owner DELETE of a transaction  -> rejected: ledger_transactions is append-only: DELETE is not allowed
PASS  owner TRUNCATE of entries  -> rejected: ledger_entries is append-only: TRUNCATE is not allowed
verify_ledger(): no rows, before and after applying hot-account deltas
```

A one-off concurrency smoke test, not yet part of the repo: 8 parallel sessions
sent 2,000 random transfers between 10 customer accounts, most with a fee to
the hot fee account, while the delta worker ran every 200 ms. Result: 1,824
committed, 176 rejected as overdrafts, 0 deadlocks, 0 other errors, and
`verify_ledger()` found 0 problems. The proof harness will replace this with a
repeatable, larger test.

## Open questions for review

1. **Expiring holds.** Settling an expired hold is refused, but its pending
   amount stays reserved until something writes a `void_pending`. Proposal: a
   small worker voids expired holds every few seconds.
2. **Idempotency at two levels.** The ledger keeps its keys forever on the
   transaction row. The public API's keys live in the payments service
   (ADR-002, still to be reviewed).
3. **Hash chain.** ADR-005 promises tamper evidence through a hash chain. It
   is not in this schema; a single global chain would serialise every write.
   To be decided with ADR-005.
4. **Partitioning** entries by month is deferred.
5. **Changing an account's limit or hot flag** needs the database owner in v1;
   there is no API for it.
