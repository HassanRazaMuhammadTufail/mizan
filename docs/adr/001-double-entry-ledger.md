# ADR-001 — Double-entry ledger with immutable entries

**Status:** proposed (revised) · **Date:** 2026-12-17 · **Revised:** 2026-12-19

> Revised after review. The first draft said balances are "never stored"; this
> version stores them as a cache of the entries, adds currencies and pending
> transfers, and closes a hole in the zero-sum check. The schema that
> implements it is [`migrations/ledger/00001_ledger_schema_v2.sql`](../../migrations/ledger/00001_ledger_schema_v2.sql),
> explained in [`docs/design/ledger-schema.md`](../design/ledger-schema.md).

## Context

The system has to answer two questions at any moment, for any account, and be
believed: *what is the balance now*, and *how did it get there*. Those are not
the same question, and the second one is the one auditors, disputes and
regulators actually care about.

The obvious design is a `balance` column you add to and subtract from, with
nothing underneath it. It is fast and simple, and it loses the history. Once
the balance has been changed, the arithmetic that produced it is gone: you
cannot reconstruct it, you cannot prove it, and a bug that corrupts it is
permanent and silent.

## Decision

**The entries are the source of truth. Balances are a cache of them.**

### Entries

- `ledger.transactions`: one row per business event: its kind, transaction
  code, idempotency key, statement fields, the business date, the posting
  time and who initiated it. The database sets the dates and the identity;
  the caller cannot.
- `ledger.entries`: two or more rows per transaction. Each is a positive amount
  in minor units on one side, debit or credit, against one account.
- **Append-only.** The service's database role has no `UPDATE` or `DELETE`
  rights on either table, and triggers reject `UPDATE`, `DELETE` and
  `TRUNCATE` even from the table owner.
- **Debits equal credits, per currency, in every transaction.** Checked by a
  deferred trigger on the transaction row, which fires once at commit. It also
  rejects a transaction with fewer than two entries. Entries can only be added
  in the database transaction that created their parent, so legs cannot be
  added later to a transaction that has already been checked.
- **Corrections are new entries**, never edits. A reversal points at the
  transaction it reverses, and a transaction can be reversed only once.

### Currencies

Every account has exactly one currency. Every entry carries the currency of
its account, enforced by a foreign key on `(account_id, currency)`, and the
debits-equal-credits rule holds separately for each currency. A currency
exchange is a transaction with legs in two currencies, each balanced through a
position account for that currency.

### Account types

Each account is an asset, liability, equity, revenue or expense. Assets and
expenses grow with debits; the others grow with credits. A customer's deposit
is a liability of the bank, so it grows with credits.

### Balances

Each account row holds four running counters, in the TigerBeetle layout:
`debits_posted`, `credits_posted`, `debits_pending`, `credits_pending`, plus a
`version` that increases on every change. They are updated in the same
database transaction as the entries, by database functions that run when an
entry is inserted. The service cannot write them directly. Each entry records
the account version it produced, so the balance at any past version can be
shown.

The balance is a **cache that can always be rebuilt** from the entries.
`verify_ledger()` recomputes every account from its entries and reports any
difference; if they disagree, the entries win.

Busy internal accounts are the exception to "same transaction": see
[ADR-006](006-hot-accounts.md).

### Funds checks

An account may carry a limit: its debits may not exceed its credits (plus an
overdraft allowance), or the reverse. The limit is a `CHECK` constraint on the
account row, so it is enforced on every balance update. Pending debits count
against the limit; pending credits do not, because that money has not arrived.

Before any insert, the service locks the accounts whose limits must hold,
always in account-id order, through one function (`lock_accounts`). Two
transfers in opposite directions therefore cannot deadlock.

### Pending transfers (holds)

A hold is a `pending` transaction. Its entries fill the pending counters only.
It is resolved by a **new** transaction that points back to it:

- `post_pending` settles it, for the full amount or less, leg by leg. Whatever
  is not posted is released.
- `void_pending` cancels or expires it. It has no entries.

A pending transfer can be resolved once. A pending transfer that has passed its
expiry time cannot be posted. Nothing is ever edited: the hold, its settlement
and its release all stay in the history.

### Time

`posted_at` is when the database recorded the transaction and never changes.
`effective_date` is the business date the money counts from, in UAE time by
default, and can be set to an earlier date for a correction.

## Alternatives considered

**A balance column with no entries underneath.** Rejected. Fast reads, but
unauditable and unreconstructible.

**No stored balance: `SUM()` the entries on every read.** The first draft of
this ADR chose this. Rejected on review: a funds check needs a row to lock
anyway, and summing every entry on every debit gets slower forever.
TigerBeetle and Modern Treasury both keep running balances on the account,
updated atomically with the entries.

**Holds in a separate table.** Rejected on review. TigerBeetle and Modern
Treasury both model a hold as a pending transfer inside the ledger, so the
hold and its settlement are part of the same immutable history.

**Full event sourcing with a separate projection store.** Rejected as
over-engineering for this scope. A double-entry ledger is already an event log
with domain semantics.

**Single-entry with signed amounts.** Rejected. Without the balancing
constraint, money can be created or destroyed by a bug and nothing detects it.

## Consequences

**Good.** Every balance can be proved from the entries, and `verify_ledger()`
does exactly that. An unbalanced transaction, an overdraft, a currency
mismatch, a double settlement or an edit to history is rejected by the
database itself, not only by service code.

**Bad.** The balance is now stored, so it can in principle drift from the
entries. Mitigated by updating it only through database functions, and by
`verify_ledger()` running in the proof harness and on a schedule.

**Bad.** The table owner can still disable triggers. The append-only rule
protects against the service and against mistakes, not against a database
superuser. Signed, chained seals of each closed day make such an edit
detectable, as [ADR-005](005-why-not-blockchain.md) discusses; separation of
duties keeps owner rights away from any running service.

**Bad.** Storage grows without bound. Partitioning entries by month is the
planned answer; the entries' key already includes the business date so it can
be added without changing the key.
