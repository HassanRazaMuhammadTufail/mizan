# ADR-001 — Double-entry ledger with immutable entries

**Status:** accepted · **Date:** 2026-12-17

## Context

The system has to answer two questions at any moment, for any account, and be
believed: *what is the balance now*, and *how did it get there*. Those are not
the same question, and the second one is the one auditors, disputes and
regulators actually care about.

The obvious design is a `balance` column you add to and subtract from. It is
fast, it is simple, and it loses the history. Once a balance has been mutated,
the arithmetic that produced it is gone — you cannot reconstruct it, you cannot
prove it, and a bug that corrupts it is permanent and silent.

## Decision

Balances are **derived, never stored as mutable truth.**

Two tables:

- `ledger_transactions` — one row per business event, carrying the idempotency
  key, a reference, and a timestamp.
- `ledger_entries` — two or more rows per transaction, each a signed `int64`
  amount against an account. **Append-only. No `UPDATE`, no `DELETE`.**

Every transaction's entries must sum to zero. This is enforced in the database,
not only in application code, because application code is where the bugs live:

```sql
-- enforced per transaction, in the same transaction that writes the entries
CREATE CONSTRAINT TRIGGER ledger_entries_balance_check
  AFTER INSERT ON ledger_entries
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION assert_transaction_balances();
```

Corrections are **new entries that reverse the old ones**, never edits. A
mistaken transfer produces a reversing pair, and both remain visible forever.
The history is the record; it is not a log *about* the record.

## Alternatives considered

**Mutable balance column.** Rejected. Fast reads, but unauditable and
unreconstructible. The thing it optimises — read speed — is solvable (below);
the thing it destroys is not.

**Full event sourcing with a separate projection store.** Rejected as
over-engineering for this scope. A double-entry ledger is already an event log
with domain semantics; adding a generic event store on top buys replay
machinery we do not need and costs eventual-consistency bugs we would.

**Single-entry with signed amounts.** Rejected. Without the balancing
constraint, money can be created or destroyed by a bug and nothing detects it.
The zero-sum invariant is the whole point: it makes a class of error impossible
rather than merely unlikely.

## Consequences

**Good.** Every balance is provable from first principles. A bug produces a
visibly unbalanced transaction rather than silent corruption. Reconciliation
against an external statement becomes a comparison of two derived figures
instead of an argument about which mutable column is right.

**Bad — and this is the real cost.** `SUM()` over an account's entries gets
slower forever. Mitigation is a `account_balance_snapshots` table holding a
periodic checkpoint; a current balance is the latest snapshot plus the entries
written since. The snapshot is a **cache that can always be rebuilt** from the
entries, never a source of truth. If a snapshot disagrees with its entries, the
entries win and the snapshot is wrong.

**Also bad.** Storage grows without bound, since nothing is ever deleted. This
is accepted deliberately: in a banking context the history *is* the asset.
Partitioning by month, with older partitions moved to cheaper storage, handles
the cost without changing the model.
