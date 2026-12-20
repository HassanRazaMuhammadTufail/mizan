# Payments service: schema, idempotency and state machine

**Status:** proposed, for review at the phase 3 gate · task P3.1 (#25)

This note covers the first payments migration
(`migrations/payments/00001_payments_schema.sql`), its bootstrap
(`deploy/postgres/init/04-payments-roles.sql`), the sqlc store in
`internal/payments/store` and the test helper `internal/payments/paymentstest`.
There is no gRPC contract or service yet. The schema is built so that internal
transfers (P3.4), the outbound saga (P3.5), inbound payments and returns
(P3.6), payees and screening (P3.7), fraud rules (P3.8) and reconciliation
(P3.9) can be added without reshaping it.

## Entities

| Table | What | Notes |
|---|---|---|
| `idempotency_keys` | One row per (calling service, API client, key) | ADR-002: claim committed `in_progress` before any external call; stored response replayed |
| `payments` | One row per money movement: `internal`, `outbound`, `inbound`, `return` | State machine below; ledger ids recorded once; UETR unique |
| `payment_transitions` | Allowed state changes per kind | Seeded; the app reads it, a trigger enforces it |
| `payment_events` | History: one row per payment created and per change of state or rail status | Written only by a trigger; append-only even for the owner |
| `payees` | A customer's saved beneficiaries at other banks | IBAN, name, BIC immutable; soft delete; screening; `created_at` set by the database |
| `audit_log` | Hash-chained audit log | `audit.SQL("payments")`, pasted; `TestMigrationAuditBlockIsCurrent` keeps it equal to the package's output |

Money is `bigint` minor units with an ISO 4217 currency, as in the ledger.
Ledger transaction ids are plain `uuid` columns: the ledger is another
database, so there is no foreign key. Customer and account ids likewise.

## Idempotency (ADR-002)

The key is unique per `(service, client_id, key)`. `service` is taken from
`mizan.service` by the insert trigger (the caller's mTLS identity), so one
service cannot claim or read another's keys. `client_id` is the authenticated
API client the gateway identified (the Kong consumer) for public calls, or the
service's own name for internal callers; it is never read from the request
body. `operation` (`create_transfer`, `create_payment`, `add_payee`, ...) and
`request_hash` (SHA-256 of the canonical request, computed by the service)
are both compared on a retry.

`store.Begin` is the claim. In one transaction:

1. `INSERT ... ON CONFLICT (service, client_id, key) DO NOTHING RETURNING`
   with `payment_id` set to the new payment's id (the foreign key is
   `DEFERRABLE INITIALLY DEFERRED`), then the payment row in state `created`.
   Commit. Nothing leaves the service before this commit.
2. If the insert returned no row, the key exists. A concurrent claim's insert
   waits for the first transaction to commit, so by the time `DO NOTHING`
   returns, the row is committed and the following `SELECT` (read committed,
   new snapshot) sees it. If the operation or hash differs: `ErrIdempotencyKeyReused`
   (422 / `INVALID_ARGUMENT`). If it is `in_progress`: outcome `InProgress`
   (409 / `ABORTED`, the client retries). If it is final: outcome `Replay`
   with the stored response.

States: `in_progress` → `completed` (response code 0 and the stored response)
or `failed` (a non-zero gRPC code and body: a refusal that is itself the
answer). Both are final (trigger, MP002) and replayed verbatim; the operation
never runs again for that key. The final state is written in the same
transaction as the payment's final state (`store.TransitionPayment` with a
`Finish`). The stored response is what the API returned, which is masked: no
full IBAN or name.

A key left `in_progress` by a crash is not an error. Recovery (P3.5) finds open
payments (`ListOpenPayments`), takes over the key with `Reclaim` (moves
`locked_at` forward only if it is older than a lease), finishes the payment
from its last committed state and then completes the key. Final keys are
deleted by `ReapKeys` 24 hours after completion; a trigger refuses to delete
anything younger or still in progress (MP005).

If inserting the payment fails inside `Begin` (for example the payee is not
the customer's), the whole transaction rolls back, the key included: nothing
left the service, and a corrected retry with a new key proceeds.

Inside the ledger the saga uses derived keys (`pay:<payment id>:hold`,
`:settle`, `:void`, `:post`), so a retried step is answered from the ledger's
record. Those keys live in the ledger, not here.

## Payment state machine

| Kind | Transitions |
|---|---|
| internal | `created` → `settled` (one `transfer` posting) · `created` → `rejected` |
| outbound | `created` → `held` → `sent` → `settled`; `created` → `rejected`; `held` → `unknown` / `voided` / `settled`; `sent` → `unknown` / `voided`; `unknown` → `sent` / `settled` / `voided`; `settled` → `returned` |
| inbound | `created` → `settled` (one `payment_in` posting) · `created` → `rejected` · `settled` → `returned` |
| return | `created` → `settled` (one `payment_return` posting) · `created` → `rejected` |

`rejected`, `voided` and `returned` are final: no column of the row changes
afterwards (trigger, MP001). A payment is inserted only as `created`, even by
the owner. Updates are compare-and-set on the state (`WHERE state = from`), so
two workers cannot both advance one payment (`ErrStaleState`).

Rules the database enforces beyond the table:

- `held` and later carry `ledger_hold_id`; `settled`/`returned` carry
  `ledger_txn_id` (the posting, or the hold's settlement); `voided` carries
  `ledger_void_id`. Each is set once (MP008).
- `rail_status` is the last pacs.002 status (`ACCP`, `PDNG`, `ACSC`, `RJCT`),
  outbound only, recorded only in `held`, `sent` or `unknown`. `ACSC` and
  `RJCT` are final. `RJCT` needs its reason code.
- An outbound payment settles only with `ACSC`, and is **never voided after
  `ACSC`**.
- From `sent` or `unknown`, `voided` needs `RJCT`. From `held` (the rail
  refused the submission outright, so it never had it) a void needs only a
  reason code.
- `rejected` and `voided` need a `reason` code (never free text).
- An outbound payment's hold is placed only for a live payee screened `clear`
  (MP006).
- `returned` needs a settled `return` row for it (MP007).

### Unknown outcomes

`unknown` means the send, or its answer, was lost: a timeout, a reset, a 5xx,
or no status report before the deadline. The hold is kept. Only the rail's own
answer resolves it: a pacs.002 callback, a resubmission of the same UETR (the
rail is idempotent per UETR and re-delivers the final status), or the
camt.053 statement in reconciliation. `ACSC` → settle the hold → `settled`;
`RJCT` → void the hold → `voided`; `202` on resubmission → `sent`. The schema
makes the unsafe move impossible: there is no path from `unknown` to `voided`
without `RJCT`.

Because the ledger voids expired holds by itself (`hold_expiry`), the saga must
create outbound holds without an expiry, or with one far beyond the rail's
resolution window; P3.5 decides which (decision 4).

The two-step settle (rail ACSC, then the ledger `SettleHold`) is crash-safe:
`SetRailStatus` records `ACSC` first if needed; recovery sees `sent` (or
`unknown`) with `rail_status = ACSC` and calls `SettleHold` with the derived
key, then moves to `settled`.

## How each later phase-3 task uses the schema

- **P3.4 internal transfers.** `Begin` with an `internal` payment; KYC and
  limit checks; ledger `Post` (`transfer`, key `pay:<id>:post`);
  `TransitionPayment` → `settled` or `rejected` with `Finish`. The
  `(customer_id, created_at)` index serves daily and monthly limit sums.
- **P3.5 outbound saga.** `Begin` with an `outbound` payment to a payee (the
  counterparty is copied from the payee by the insert trigger); screening;
  `CreateHold` → `held`; submit pacs.008 → `sent` or `unknown`; pacs.002 →
  `SetRailStatus`, then `settled` or `voided`. Recovery after restart:
  `ListOpenPayments` plus `Reclaim`.
- **P3.6 inbound and returns.** An inbound pacs.008 is `CreatePayment`
  (`inbound`): the unique UETR makes a duplicate delivery `ErrDuplicateUETR`,
  answered from the stored row, so it is credited once. A pacs.004 is a
  `return` row against the original: at most one live return per payment
  (`ErrReturnExists`), same currency, amount not above the original; then the
  original moves to `returned`.
- **P3.7 payees and screening.** `AddPayee`, `RecordPayeeScreening`,
  `DeletePayee`, all audited. A `confirmed_match` is final.
- **P3.8 fraud rules.** The 24-hour new-payee cap sums outbound payments
  (not `rejected` or `voided`) to payees whose `created_at` is under 24 hours
  old. `created_at` is set by the database and cannot be inserted or updated by
  the app, and deleting and re-adding a payee makes a new row, so the window
  cannot be reset or backdated. The velocity rule counts a customer's payments
  over `payments_customer_recent`.
- **P3.9 reconciliation.** Joins camt.053 entries to `payments.uetr`, amount
  and currency; breaks are settled payments missing from the statement,
  statement entries with no payment, and amount mismatches. Its own statement
  and break tables come in that task's migration.
- **Phase 4 outbox (ADR-003).** A new migration adds `payments.outbox`;
  `TransitionPayment` then writes the event in the same transaction.
  `payment_events` is history, not the outbox: it is never published or
  deleted.

## Personal data (ADR-007)

Payments must hold some third-party personal data: a pacs.008 carries the
creditor's name and IBAN, and an inbound one the debtor's. ADR-007 says
personal data lives only in the customers service; this is the exception, kept
as small as the rail allows.

| Field | Where | Who reads it |
|---|---|---|
| Payee IBAN and name | `payees.iban`, `payees.name` | app only |
| Counterparty IBAN and name | `payments.counterparty_iban`, `counterparty_name` (outbound: copied from the payee; inbound: from the pacs.008) | app only |
| Remittance text | `payments.remittance_info`: payer-written, attacker-controlled | app only |
| Masked copies | `*_iban_masked` (`AE07****3456`, the ledger's `counterparty_ref` format), `*_name_masked` (`M*** A*** H***`), generated by the database so they cannot drift | app, reader, auditor |

- Column grants: the reader and auditor roles cannot select the full IBAN,
  name, remittance text, stored API responses or request hashes.
- `payment_events`, audit details and errors carry ids and codes only.
  Store errors name a constraint at most; Postgres error messages raised here
  quote states, never values.
- The ledger, events and logs get the masked IBAN (`iban.Masked`), never the
  name.
- No raw ISO 20022 message is stored: it would duplicate every field above.
- Retention: payment records with originator and beneficiary details are kept
  at least five years (ADR-007, wire transfer rule). Erasure after that is
  design only.

## Roles

Bootstrap mirrors customers: `mizan_payments_owner` (owns everything,
NOLOGIN), `mizan_payments_app`, `mizan_payments_reader`,
`mizan_payments_auditor` (NOLOGIN groups), `mizan_payments_migrate` (goose's
login, NOINHERIT, every session becomes the owner) and
`mizan_payments_app_login` (the local service login). The migration refuses to
run as anyone but the owner, grants `CONNECT` to the three groups, and its
Down revokes it and drops the schema.

| Role | payments | payees | idempotency_keys | payment_events, transitions | audit_log |
|---|---|---|---|---|---|
| app | SELECT; INSERT of the fields it supplies; UPDATE of state, ledger ids, rail status, reason | SELECT; INSERT; UPDATE of screening and `deleted_at` | SELECT; INSERT; UPDATE of state, response, payment id, `locked_at`; DELETE (expired only) | SELECT | SELECT; rows only through `audit()` |
| reader | masked columns only | masked columns only | no hash or response | SELECT | none |
| auditor | as reader | as reader | as reader | SELECT | SELECT, `verify_audit()` |

The app never updates amounts, accounts, counterparties, UETRs or timestamps,
never writes `payment_events` (a `SECURITY DEFINER` trigger does), and never
deletes a payment or payee.

SQLSTATEs (domain `payments.mizan`): MP001 transition not allowed or final;
MP002 idempotency key final or set-once; MP003 identity missing; MP004
`payment_events` append-only; MP005 key not yet expired; MP006 payee not
usable; MP007 return not allowed; MP008 set-once field.

## Decisions for review

1. **Third-party PII in payments, plaintext behind column grants.** Payee and
   counterparty IBANs and names are stored in full (the pacs.008 needs them),
   readable only by the app; masked copies are generated columns. This is an
   exception to ADR-007's "PII only in customers". Alternative: envelope
   encryption per row like the Emirates ID (one OpenBao call per send and per
   screening).
2. **Keys scoped by `(service, client_id, key)`**, service from
   `mizan.service`. ADR-002 sketches `(client_id, key)`; adding the service
   stops one service reading or claiming another's keys.
3. **`failed` is replayed, not retried.** A failed key returns its stored
   error; the client needs a new key to try again. Errors before the claim
   commits (including a payment insert that fails inside `Begin`) leave no key.
4. **Outbound holds must not expire while a payment can be `unknown`.** The
   ledger's `hold_expiry` would release a hold the rail may have settled. P3.5
   should create outbound holds without `expires_at` (or with a long one and
   reconciliation as the backstop).
5. **No `rejected` step between `sent` and `voided`.** The rail's RJCT is
   recorded as `rail_status` and the payment goes straight to `voided` once
   the hold is released; `rejected` always means "nothing moved, nothing to
   undo".
6. **Outbound payments only to saved payees**, with the counterparty copied by
   the database, so what was screened is what is sent. One-off payments to an
   unsaved IBAN would need a payee created first.
7. **UAE IBANs only** (domestic instant rail), mod-97 checked in the database.
8. **UETR unique across all kinds**, so a payment can never meet its own UETR
   coming back. A payment to another Mizan IBAN should be routed as an internal
   transfer (P3.4/P3.5), not through the rail.
9. **One live return per payment, amount up to the original.** Partial returns
   are allowed but only one; a rejected return does not block a later one.
10. **Payment state changes are recorded in `payment_events`, not the audit
    log**, so the payment path does not take the audit chain lock on every
    step. Payee changes (and later, PII reads by staff) are audited.
11. **No reconciliation tables yet**; P3.9 adds them. No outbox table; phase 4
    adds it.
