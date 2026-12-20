# Ledger schema v2

**Status:** approved; applied by migration `00001` · **Date:** 2026-12-19 · replaces v1 (same day; v1 is in git history)

The ledger service's PostgreSQL schema:
[`migrations/ledger/00001_ledger_schema_v2.sql`](../../migrations/ledger/00001_ledger_schema_v2.sql).
It implements [ADR-001](../adr/001-double-entry-ledger.md),
[ADR-005](../adr/005-why-not-blockchain.md) (tamper evidence),
[ADR-006](../adr/006-hot-accounts.md) (hot accounts) and the ledger's part of
[ADR-007](../adr/007-security-baseline.md) (identity, roles). After approval
it became the ledger's first migration with its behaviour unchanged: the roles
moved to a bootstrap run once by a superuser
([`02-ledger-roles.sql`](../../deploy/postgres/init/02-ledger-roles.sql)), and
everything else runs as `mizan_ledger_owner`
([`migrations/README.md`](../../migrations/README.md)).

v2 was written from the requirements below, after a review by five reviewers
(security and compliance, product, engineering, SRE, QA) that found real bugs
in v1: the service could set `created_xid`, `posted_at` and `effective_date`
itself (so it could backdate or add legs to an old transaction), releasing a
hold could take locks out of order, and the rule tests passed on any error.

## Requirements

Each section of the SQL names the requirements it serves.

| # | Requirement | Source |
|---|---|---|
| R1 | Every transaction balances per currency and has at least two entries | ADR-001 |
| R2 | Ledger history, audit log, seals and approvals are append-only, even for the table owner | ADR-001, ADR-005 |
| R3 | Balances are a cache of the entries (four counters and a version), never written directly | ADR-001 |
| R4 | Funds limits are database constraints; pending debits count against funds | ADR-001 |
| R5 | Holds are pending transfers: settled (fully or partly) or voided once, never above the hold, not after expiry; expired holds are released | ADR-001 |
| R6 | One currency per account; ISO 4217 codes and minor units | ADR-001 |
| R7 | Hot internal accounts use the delta queue, have no limit and are never frozen | ADR-006 |
| R8 | Idempotency keys are unique per calling service and kept forever, with the request hash | ADR-002 |
| R9 | Locks are always taken in account id order, including a hold's accounts and batches | review |
| R10 | Business date, timestamps and transaction id are set by the database, not the caller | review |
| R11 | Every transaction records the calling service and the person or system acting | ADR-007 |
| R12 | Each service may post only its own transaction codes, kinds and account classes | ADR-007 |
| R13 | Account status with reason codes: debit blocked, frozen (sanctions: at once), closed (only when empty); inflows to frozen accounts are accepted | compliance review |
| R14 | Maker-checker on account changes: restrictions apply at once; lifting, closing and limit changes need a different person | compliance review |
| R15 | Postings go only into the open business day; closing a day waits for postings in flight | product, engineering review |
| R16 | Tamper evidence: a chained seal per closed day, and a hash-chained audit log | ADR-005 |
| R17 | Account and administrative actions are written to the audit log | ADR-005 |
| R18 | Statement and reconciliation fields: description, external reference (indexed), counterparty reference | product review |
| R19 | No personal data in the ledger: counterparty is a masked IBAN or an id | data protection |
| R20 | Outbox rows carry an event id, topic and trace headers; only published rows may be deleted | ADR-003, SRE review |
| R21 | Separate roles: owner, service, read-only reporting, auditor; privileged functions have a fixed search path and no public execute | ADR-007 |
| R22 | Time can be moved in tests but not by the service | QA review |
| R23 | Entries are keyed for monthly partitioning later | engineering review |
| R24 | Verification runs as a read-only auditor, not as the writer | QA, security review |

## Tables

All in schema `ledger`, owned by `mizan_ledger_owner`, which no service logs in as.

| Table | What it holds | Can change? |
|---|---|---|
| `currencies` | ISO 4217 code and minor units | Migration only |
| `accounts` | Type, class, currency, customer id, product code, limit, hot flag, status and reason, four balance counters, version | Counters and status only through database functions |
| `txn_codes` | Which services may post which kinds, touching which account classes | Migration only |
| `transactions` | One row per business event: kind, code, idempotency key, hold or reversal link, statement fields, business date, who initiated it | Never |
| `entries` | Two or more legs per transaction; key `(id, effective_date)` | Never |
| `balance_deltas` | Hot-account changes waiting to be applied | Deleted once applied |
| `business_days` | One open day at a time; closed days | Day close function only |
| `day_seals`, `seal_signatures` | A chained digest of each closed day; its signature from the key service | Never |
| `account_change_requests`, `account_change_approvals` | Maker-checker on account status and limits | Never |
| `audit_log` | Hash-chained record of account and administrative actions | Never |
| `outbox` | Events for Kafka, with `event_id`, `topic`, `headers` | `published_at`; published rows may be deleted |
| `test_clock` | Empty in production; tests set it as the owner | Owner only |

Transaction codes seeded: `transfer`, `payment_out`, `payment_in`,
`payment_return`, `card_auth`, `card_refund`, `chargeback`, `profit_accrual`,
`hold_expiry`. Internal accounts seeded: rail and card settlement, fee income
(hot), profit expense, suspense. Product accounts (Murabaha deferred profit,
charity) arrive with the product engine.

## Rules the database enforces

| Rule | How | Error |
|---|---|---|
| Debits equal credits per currency; at least two entries | Deferred trigger, at commit | `ML001`, `ML002` |
| No legs added later | Entry trigger compares the transaction's creating xid, which the database sets | `ML007` |
| Dates, xid and identity cannot be supplied | Column-level `INSERT` grant; trigger overwrites them | `42501` |
| Service, actor present and well formed | `mizan.service`, `mizan.actor` settings | `ML017` |
| Code allowed for this service and kind; account class allowed for this code | Transaction and entry triggers, against `txn_codes` | `ML010`, `ML011` |
| Account status | Entry trigger, with the account row locked | `ML009` |
| Funds limit; pending debits count | `CHECK` on the account row | `23514` |
| Hold settled or voided once; not above the hold; not after expiry | Partial unique index; commit trigger; insert trigger | `23505`, `ML003`, `ML005` |
| Only posted money reversed, once | Insert trigger; unique `reverses_id` | `ML006`, `23505` |
| Idempotency key once per service | Unique `(initiated_service, idempotency_key)` | `23505` |
| Closed accounts are empty; hot accounts stay active with no limit | `CHECK` | `23514` |
| Maker is not the checker; no system approvals; approved once | Approval function; primary key | `ML013`, `23505` |
| Postings only into the open day | Shared advisory lock per posting, exclusive for the day close | `ML012` |
| History cannot be edited | No grants, plus triggers that reject even the owner | `42501`, `ML014` |
| Only published events deleted | Delete trigger | `ML016` |
| Counterparty is a masked IBAN or an id | `CHECK` | `23514` |

### Account status

"Outflow" means money leaving the account: a debit on a credit-normal account
such as a customer deposit.

| Status | Outflows | Settle an earlier hold | Inflows | Release a hold | Who can set it | Who can lift it |
|---|---|---|---|---|---|---|
| `active` | yes | yes | yes | yes | | |
| `debit_blocked` | no | yes | yes | yes | anyone, at once | a second person; or the customers service, when the reason is `kyc_expired` |
| `frozen` | no | no | yes | yes | anyone, at once (sanctions: without delay) | a second person |
| `closed` | no | no | no | n/a | a second person approves; only if empty | not reopened |

### Tamper evidence (R16)

Closing a business day writes a digest of that day's transactions and
entries, chained to the previous day's digest. Nothing can post into a closed
day, so the digest never needs recomputing. The ledger service signs each
digest with a key held outside the database (OpenBao transit, ADR-007) and
stores the signature. The audit log is chained row by row, under a lock, in
commit order. `verify_ledger()` recomputes both. This **detects** tampering by
someone with owner rights; it does not prevent it. The signature, held
outside, is what stops an owner from rewriting the chain and its digests
together; signing is not built yet.

## How the service writes a transfer

```sql
BEGIN;
SET LOCAL mizan.service = 'payments';      -- from the caller's mTLS certificate
SET LOCAL mizan.actor   = 'customer:8812'; -- from the verified token (ADR-007)
SELECT ledger.lock_accounts(ARRAY[from_id, to_id, fee_id]);           -- id order
INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash,
                                 description, external_ref, counterparty_ref) VALUES (...);
INSERT INTO ledger.entries (transaction_id, account_id, currency, side, amount) VALUES (...), (...), (...);
INSERT INTO ledger.outbox (event_id, topic, aggregate_id, event_type, payload, headers) VALUES (...);
COMMIT;   -- balance check runs here
```

To settle or void a hold, pass its id: `lock_accounts(ids, pending_id)`.

## Tested

Run on PostgreSQL 17.12 in throwaway Docker containers on 2026-12-19, and
again on 2026-12-20 against a database built the way every environment is:
the bootstrap as a superuser, then the goose migrations (up, down, up) as
`mizan_ledger_owner`. Same results.

**Rule tests** ([`ledger-schema-tests.sql`](ledger-schema-tests.sql)): each
check asserts the exact SQLSTATE and the constraint or message. Ids replaced
with `<id>`.

<details><summary>94 checks, 94 passed</summary>

```
PASS  R1 unbalanced transaction                            ML001 transaction <id> does not balance in AED
PASS  R1 one-leg transaction                               ML002 transaction <id> has 1 entries; at least 2 required
PASS  R1 transaction with no entries                       ML002 transaction <id> has 0 entries; at least 2 required
PASS  R1 entry added to an earlier transaction             ML007 entries can only be added in the transaction that created <id>
PASS  R4 overdraft                                         23514 debits_within_credits
PASS  R4 pending debit counts against funds                23514 debits_within_credits
PASS  R5 settle a hold in full                             00000 ok
PASS  R5 settle the same hold twice                        23505 one_resolution_per_pending
PASS  R5 settle more than the hold                         ML003 post of <id> exceeds the pending amount on account <id>
PASS  R5 partial capture                                   00000 ok
PASS  R5 partial capture releases the remainder            00000 ok
PASS  R5 void a hold that is not pending                   ML004 transaction <id> is not a pending transfer
PASS  R22 the service cannot move the clock                42501 permission denied for table test_clock
PASS  R5 an expired hold cannot be settled                 ML005 pending transfer <id> has expired
PASS  R5 the expiry worker voids it                        00000 ok
PASS  R5 expired hold is released                          00000 ok
PASS  R6 USD entry on an AED account                       23503 entries_account_id_currency_fkey
PASS  R7 hot account with a limit                          23514 hot_accounts_have_no_limit
PASS  R8 first use of a key                                00000 ok
PASS  R8 same key, same service                            23505 idempotency_per_service
PASS  R8 same key, another service                         00000 ok
PASS  reverse a pending transfer                           ML006 only posted money can be reversed; <id> is pending
PASS  reverse a payment                                    00000 ok
PASS  reverse the same payment twice                       23505 transactions_reverses_id_key
PASS  reverse a reversal                                   00000 ok
PASS  R2 service UPDATEs an entry                          42501 permission denied for table entries
PASS  R2 service DELETEs a transaction                     42501 permission denied for table transactions
PASS  R3 service writes a balance                          42501 permission denied for table accounts
PASS  R3 service opens an account with a balance           42501 permission denied for table accounts
PASS  R13 service opens an account already frozen          42501 permission denied for table accounts
PASS  R10 service sets created_xid                         42501 permission denied for table transactions
PASS  R10 service backdates effective_date                 42501 permission denied for table transactions
PASS  R11 service sets initiated_actor                     42501 permission denied for table transactions
PASS  R21 service calls the balance function               42501 permission denied for function apply_to_account
PASS  R21 service applies an account change directly       42501 permission denied for function apply_account_change
PASS  R17 service writes the audit log directly            42501 permission denied for table audit_log
PASS  R24 service runs verify_ledger                       42501 permission denied for function verify_ledger
PASS  R19 counterparty name instead of an id               23514 counterparty_ref_is_masked
PASS  R19 masked IBAN as counterparty                      00000 ok
PASS  R11 no calling service                               ML017 mizan.service is not set or invalid
PASS  R11 actor without a type                             ML017 mizan.actor is not set or invalid
PASS  R12 product engine posts a transfer                  ML010 service product may not post code transfer
PASS  R12 profit paid from a settlement account            ML011 code profit_accrual may not touch settlement accounts
PASS  R12 transfer as a hold                               ML010 code transfer does not allow kind pending
PASS  R11 who posted is recorded                           00000 ok
PASS  R14 KYC expiry blocks debits at once                 00000 ok
PASS  R13 debit from a debit-blocked account               ML009 account <id> is debit_blocked
PASS  R13 credit to a debit-blocked account                00000 ok
PASS  R13 settle a hold made before the block              00000 ok
PASS  R14 customers service lifts its own KYC block        00000 ok
PASS  R14 KYC block lifted without a second person         00000 ok
PASS  R13 sanctions match freezes at once                  00000 ok
PASS  R13 debit from a frozen account                      ML009 account <id> is frozen
PASS  R13 credit to a frozen account                       00000 ok
PASS  R13 settle a hold on a frozen account                ML009 account <id> is frozen
PASS  R13 release a hold on a frozen account               00000 ok
PASS  R14 customers service asks to lift a sanctions freeze 00000 ok
PASS  R14 the freeze stays until approved                  00000 ok
PASS  R14 a system cannot approve                          ML013 the approver must be a different person from the requester
PASS  R14 request an unfreeze                              00000 ok
PASS  R14 approve your own request                         ML013 the approver must be a different person from the requester
PASS  R14 a second person approves                         00000 ok
PASS  R14 the account is active again                      00000 ok
PASS  R14 approve the same request twice                   23505 account_change_approvals_pkey
PASS  R14 a limit change waits for approval                00000 ok
PASS  R14 limit unchanged before approval                  00000 ok
PASS  R7 freeze a hot account                              23514 hot_accounts_stay_active
PASS  R13 request to close an account with money           00000 ok
PASS  R13 request to close an empty account                00000 ok
PASS  R13 closing an account with money                    23514 closed_accounts_are_empty
PASS  R13 closing an empty account                         00000 ok
PASS  R13 credit to a closed account                       ML009 account <id> is closed
PASS  R15 close the business day                           00000 ok
PASS  R15 postings go to the next day                      00000 ok
PASS  R16 the closed day is sealed                         00000 ok
PASS  R17 actions are in the audit log                     00000 ok
PASS  R20 publish an event                                 00000 ok
PASS  R20 delete an unpublished event                      ML016 outbox event <id> has not been published
PASS  R20 delete a published event                         00000 ok
PASS  R20 reap it                                          00000 ok
PASS  R21 reporting role inserts                           42501 permission denied for table accounts
PASS  R21 reporting role reads balances                    00000 ok
PASS  R2 owner UPDATEs an entry                            ML014 entries is append-only: UPDATE is not allowed
PASS  R2 owner DELETEs a transaction                       ML014 transactions is append-only: DELETE is not allowed
PASS  R2 owner TRUNCATEs entries                           ML014 entries is append-only: TRUNCATE is not allowed
PASS  R2 owner edits the audit log                         ML014 audit_log is append-only: UPDATE is not allowed
PASS  R2 owner deletes a seal                              ML014 day_seals is append-only: DELETE is not allowed
PASS  R2 owner deletes an approval                         ML014 account_change_approvals is append-only: DELETE is not allowed
PASS  R24 verify_ledger finds nothing                      00000 ok
PASS  R7 apply hot-account deltas                          00000 ok
PASS  R24 verify_ledger after applying deltas              00000 ok
PASS  R3 hand-checked balances                             00000 ok
PASS  R16 tampering with a sealed day is detected          00000 ok
PASS  R16 tampering with the audit log is detected         00000 ok
94 checks, 94 passed, 0 failed
```
</details>

**Negative control.** The same tests were run against a copy of the schema
with two rules removed (the overdraft check and the frozen-account rule).
They failed as they should: `94 checks, 88 passed, 6 failed`, and the run
ended with an error.

**Concurrency** ([`ledger-concurrency-test.sh`](ledger-concurrency-test.sh)):
8 clients send 20,000 seeded requests (transfers with a fee to the hot fee
account, card holds that expire in 300 ms, captures racing the expiry worker)
while the expiry worker, the hot-account worker and business-day closes run
alongside. Then two targeted races, and the checks, with `verify_ledger()`
run as the auditor role.

```
== postgres (PostgreSQL) 17.12 (Debian 17.12-1.pgdg13+1)
== load: 8 clients x 2500 requests, seed 42
number of transactions actually processed: 20000/20000
number of failed transactions: 0 (0.000%)
number of transactions retried: 0 (0.000%)
total number of retries: 0
latency average = 3.206 ms
tps = 2495.707072 (without initial connection time)
worker errors (expiry, deltas, day close): 0
== outcomes
capture: 1308
capture_after_expiry: 378
capture_lost_race: 91
hold: 2667
no_open_hold: 286
rejected_no_funds: 5393
skipped: 1375
transfer: 8502
business days closed during the run: 16
== race: settle and void the same hold
settle: committed
void: rejected (ERROR:  duplicate key value violates unique constraint "one_resolution_per_pending")
resolutions of the hold: 1
== crash: delta worker killed mid-batch
deltas waiting before: 2, after the kill: 2 (nothing applied, nothing lost)
== checks
net of all entries (must be 0): 0
customer accounts below their limit (must be 0): 0
holds resolved more than once (must be 0): 0
expired holds still open (must be 0): 0
verify_ledger() as auditor, problems: 0
```

The first run of this test found a bug: `expire_holds()` locked each hold's
accounts one hold at a time inside one transaction, so its locks were out of
order across the batch and it deadlocked with postings. It now locks every
account in the batch at once, in id order (R9). The counts vary slightly
between runs because the interleaving depends on the machine; the checks must
be zero every time. This is a schema test on a laptop, not a performance
claim and not the proof harness ([ADR-008](../adr/008-proof-harness.md)),
which checks the same invariants from outside with its own record of what
it sent.

## Still open

1. **Signing day seals** with the key service: designed (ADR-007), not built.
2. **Corrections to a closed day** post into the open day with a reversal.
   A separate adjustment kind with its own approval comes with the
   operations console.
3. **Manual postings and reversals by staff** need maker-checker on the
   posting itself; they come with the operations console (phase 6), with a
   code of their own.
4. **Partitioning** entries by month: the key is ready; built when volume needs it.
5. **Changing the hot flag** needs a migration: the account's deltas must be
   drained first.
6. **The database trusts the service** to set `mizan.service` and
   `mizan.actor` to what it verified. A compromised ledger service could lie
   about both; ADR-007 covers this.
