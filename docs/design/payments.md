# Payments service: schema, idempotency and state machine

**Status:** proposed, for review at the phase 3 gate · tasks P3.1 (#25), P3.4 (#28), P3.5 (#29), P3.8 wiring (#32)

This note covers the first payments migration
(`migrations/payments/00001_payments_schema.sql`), its bootstrap
(`deploy/postgres/init/04-payments-roles.sql`), the sqlc store in
`internal/payments/store` and the test helper `internal/payments/paymentstest`.
P3.4 adds the gRPC contract (`proto/mizan/payments/v1/payments.proto`), the
service (`internal/payments/service`, `cmd/payments`) and internal transfers
end to end; see "Internal transfers (P3.4)" below. P3.5 adds the outbound
payment saga (`CreateOutboundPayment`, the rail client
`internal/payments/railclient`, the rail's pacs.002 callback and recovery);
see "Outbound payments (P3.5)". The schema is built so that internal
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
| `payment_approvals` | One row per payment that passed the debtor's limits (00002, P3.4) | Written before the ledger call; limits checked by the insert trigger under a per-customer lock; append-only; from 00005 only after a fraud `allow` |
| `fraud_decisions` | One row per internal or outbound payment the fraud rules decided (00005, P3.8) | Outcome, reason codes, numbers-only reasons, config fingerprint, the step-up it spent; first decision wins; append-only |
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
  refused the submission outright, so it never had it, or customers refused
  the originator) a void needs the refusal on record first (`refused_reason`,
  00007, MP015), and a payment with one can only be voided. A `created`
  payment whose hold was placed and then refused because the payee changed
  has the refusal recorded with the hold (00008), and can only be rejected.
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

Because the ledger voids expired holds by itself (`hold_expiry`), outbound
holds are created **without an expiry** (decision 4, settled by P3.5).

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
  original moves to `returned`. Built as described in "Inbound payments and
  returns (P3.6)" below (migration 00004).
- **P3.7 payees and screening.** `AddPayee`, `RecordPayeeScreening`,
  `DeletePayee`, all audited. A `confirmed_match` is final. Built as
  described in "Payees (P3.7)" below.
- **P3.8 fraud rules.** The 24-hour new-payee cap sums outbound payments
  (not `rejected` or `voided`) to payees whose `created_at` is under 24 hours
  old. `created_at` is set by the database and cannot be inserted or updated by
  the app, and deleting and re-adding a payee makes a new row, so the window
  cannot be reset or backdated. The velocity rule counts a customer's payments
  over `payments_customer_recent`. Built as described in "Fraud rules (P3.8)"
  below (migration 00005).
- **P3.9 reconciliation.** Joins camt.053 entries to `payments.uetr`, amount
  and currency; breaks are settled payments missing from the statement,
  statement entries with no payment, and amount mismatches. Its statement
  and break tables are in its own database (docs/design/reconciliation.md).
  It reads payments only through `ListPaymentsForReconciliation` (below),
  never the payments database.
- **Phase 4 outbox (ADR-003).** Built (P4.3, migration 00006): a move to
  `settled`, in `TransitionPayment` or `SettleReturn`, writes
  `payment.settled` to `payments.outbox` in the same transaction; nothing
  else is published. See "Events (P4.3)" below and `docs/design/events.md`.
  `payment_events` is history, not the outbox: it is never published or
  deleted.

## Internal transfers (P3.4)

### Contract

`mizan.payments.v1.PaymentService`: `CreateInternalTransfer`, `GetPayment`,
`ListPayments`. `Payment` carries the kind and state enums for every kind
already, and leaves field numbers 14 to 29 for outbound and inbound details;
`ErrorReason` values from 21 are for outbound payments, payees, returns and
fraud rules. Those RPCs are added later (P3.5 `CreateOutboundPayment`, P3.7
`AddPayee`/`ListPayees`/`DeletePayee`); inbound payments and returns come from
the rail adapter, not from clients. ErrorInfo domain `payments.mizan`;
refusals of a payment carry `payment_id` in the metadata, `LIMIT_EXCEEDED`
names the limit, `ACCOUNT_NOT_FOUND` names `debtor` or `creditor`.

The creditor is a ledger account id. `creditor_iban` is in the contract, but
answers `CREDITOR_IBAN_NOT_SUPPORTED` (UNIMPLEMENTED) for a Mizan IBAN and
`NOT_A_MIZAN_IBAN` for any other bank's: resolving an IBAN needs a customers
RPC that does not exist (see "Needed from customers").

### Callers

| RPC | api | console | prove |
|---|---|---|---|
| CreateInternalTransfer | x | - | x |
| GetPayment | x | x | x |
| ListPayments | x | x | x |

`ListPaymentsForReconciliation` (issue #141 item 3) is callable by `recon`
alone, and checked again in the handler. It is the one read across customers
outside staff tools, so it returns a reduced `ReconPayment`: ids, kind, state,
amount, currency, UETR, end-to-end id, return linkage, ledger ids and the
created and first-settled times; no counterparty (not even masked), customer,
account, payee, reason or remittance text. It is asked for by UETRs and
payment ids (at most 500 each) and returns those payments, the payments they
return and their returns, keyset-paged by id (`ListPaymentsForReconciliation`
query in `internal/payments/store/queries/payments.sql`). Why keys and not a
business date: docs/design/reconciliation.md, "Needed elsewhere" 3.

Deny by default (`internal/payments/service/authz.go`, a test fails if an RPC
has no row). `api` is the customer-facing API backend behind Kong (new name,
added to `scripts/certs.sh`); it must call as `customer:<sub>`, where `sub`
is the customer's login subject from the token (not a customer id), and send
`x-mizan-client-id` (the Kong consumer), which scopes idempotency keys. Every
other caller's keys are scoped to its own service name. Payments never reads
the actor as a customer id: it asks customers which customer the subject is
bound to (`ResolveCustomerActor`, see "Customer actors" below). A customer
actor may then only name that customer (`CUSTOMER_MISMATCH`) and only sees
payments they made or received (`PAYMENT_NOT_FOUND` otherwise); a payment
they only received is shown without the sender's side (decision 65). Payments calls
the ledger (`Post`, `GetAccount`) and customers (`ResolveCustomerActor`,
`GetKycStatus`, `GetCustomerLimits`) as `payments` over mTLS, with the
request's actor (recovery: `system:payments-recovery`).

### Customer actors (issue #123)

The token's subject exists before the customer record (the person signs in,
then onboards), so it is not the customer id; customers binds it to the
customer at `CreateCustomer` and is the only service that knows the mapping
(customers.md, "Customer actors", decision 41). For a `customer:<sub>` actor
every payments RPC (transfers, outbound, reads, and the payee RPCs AddPayee,
ListPayees and DeletePayee) first resolves the subject through customers,
once per request, before anything is claimed, written or read. Inbound rail
messages carry no customer actor and are unaffected:

| Resolution | Answer | Recorded |
|---|---|---|
| bound to the customer the request names | the RPC proceeds with the existing ownership checks (debtor account in the customer's accounts, payment made or received) | as before |
| bound to another customer | `PERMISSION_DENIED` `CUSTOMER_MISMATCH` (`GetPayment`: `PAYMENT_NOT_FOUND`) | nothing |
| bound to nobody (not onboarded) | `NOT_FOUND` `CUSTOMER_NOT_FOUND` | nothing |
| customers does not answer | `UNAVAILABLE` `DEPENDENCY_UNAVAILABLE`; retry the same request | nothing (no key claimed) |

Staff and job actors are not resolved (no call). The customers calls that
follow (`GetKycStatus`, `GetCustomerLimits`) still carry the customer actor,
so customers checks the same binding a second time on its side.

**The token behind the actor (phase 10, defence in depth).** Before any of
this, `CertIdentity` accepts a `customer:<sub>` actor, from whatever
certificate (`api`, `prove`, `console`...), only with the customer's token
in `authorization` whose subject is `sub`, verified against the pinned key
Kong also holds (`internal/platform/usertoken`, including the audience Kong
cannot check). Every call from the `api` certificate (Kong's customer
plane) must be such a customer actor. Anything else (no token, a forged,
expired, wrong-issuer or wrong-audience one, someone else's, or a `user:`
or `system:` actor from `api`) is `UNAUTHENTICATED` `IDENTITY_MISSING`
before a key is claimed or anything is read. Staff and job actors of other
services need no token.

Payments' calls to customers for a customer request carry that request's
token with the customer actor (`customersclient` copies `authorization`
from the incoming metadata, which detached contexts keep), because
customers accepts a customer actor from no certificate without it. Work
with no live request already runs as system actors and sends no token:
recovery (`system:payments-recovery`: stale payments, keys and unknown
outbound payments, including the originator re-read for a resubmission)
and the rail (`system:rail`: callbacks, inbound payments, returns).
Customers' policy allows those actors what they need (GetKycStatus,
GetCustomerLimits and GetPaymentOriginator by `payments`, unscoped for
non-customer actors). Payments' calls to the ledger carry the actor, not
the token. `CUSTOMER_TOKEN_ISSUER`, `CUSTOMER_TOKEN_AUDIENCE` and
`CUSTOMER_TOKEN_KEY_FILE` are required under mutual TLS
(`docs/runbooks/edge.md`, "The customer token, checked twice").

### Flow

1. **Validate** the request and the caller (nothing written on a refusal here).
2. **Begin** (ADR-002): claim `(service, client_id, key)` with operation
   `create_transfer` and the SHA-256 of the request without its key, and insert
   the payment `created`, in one committed transaction. An existing key is a
   replay (stored response or stored error), `IDEMPOTENCY_KEY_REUSED`, or in
   progress: if the holder's lease (`IDEMPOTENCY_LEASE`, 30 s) has expired the
   call takes the key over (`Reclaim`) and continues from step 3, otherwise
   `IDEMPOTENCY_KEY_IN_PROGRESS` (ABORTED).
3. **Decide**, only if the payment has no approval: customers `GetKycStatus`
   (closed, KYC not verified, not active, debtor account not the customer's or
   other currency), ledger `GetAccount` on the creditor (must be a customer
   account in the currency, not closed), customers `GetCustomerLimits`, then
   **approve** (migration 00002): the database records the approval only if the
   payment is within the single, daily and monthly limits. Any refusal moves the
   payment to `rejected` (reason code) and fails the key with the stored error,
   in one transaction.
4. **Post**: ledger `Post`, code `transfer`, key `pay:<payment id>:post`,
   debit debtor / credit creditor, fixed description, external ref = payment
   id. The request depends only on the payment row, so every attempt is the same
   ledger request. INSUFFICIENT_FUNDS, ACCOUNT_NOT_ACTIVE, CURRENCY_MISMATCH and
   ACCOUNT_NOT_FOUND reject the payment as in step 3 (the ledger refused, so
   nothing was posted under the key).
5. **Record**: `created → settled` with the ledger transaction id, and the key
   completed with the response, in one transaction. The database refuses to
   settle an internal payment without an approval (MP012).

Work after the claim runs on a context detached from the client's
(`CALL_TIMEOUT`, 15 s, shorter than the lease), so a client hanging up does not
stop a payment half-way. `RecoverStale` (every `RECOVERY_INTERVAL`) finishes
internal payments left `created` for longer than the lease: it takes the key
over as the service that claimed it and runs steps 3 to 5.

**The invariant that makes retries safe:** no ledger `Post` without a committed
approval, and a payment with an approval is never decided again. A retry
without an approval re-decides (nothing has reached the ledger); a retry with
one only posts (the ledger answers from its record if it already posted). So a
KYC change, a limit filled by other payments, or a new day between a crash and
its retry can never turn a posted payment into a rejected one.

### Daily and monthly limits

"Daily" is the calendar day in Asia/Dubai by the payments database's clock
(`(now() AT TIME ZONE 'Asia/Dubai')::date`, no DST); "monthly" the calendar
month. The sum is payments' own: every approved payment of the customer in
that currency (internal now; outbound will use the same table) whose payment
is not `rejected` or `voided`, so in-flight approved payments count and refused
ones stop counting. The approval insert takes a per-customer advisory lock
(held to commit) before summing, so approvals of one customer are serial:
**there is no race window**, concurrent payments cannot together pass a limit
(a test runs 20 concurrent approvals against a limit of 10). The approval row
keeps the limits applied and the totals seen, so each decision can be audited.
Limits come from the customers service at decision time (tier limits; per
customer overrides are P2.7). The max-balance limit of the creditor is not
checked here.

### Failure table

| Crash or failure after | Left behind | What a retry (same key) or recovery does | Postings |
|---|---|---|---|
| validation / authz refusal | nothing | the same refusal; no key | 0 |
| Begin rolled back | nothing | starts again | 0 |
| Begin committed | key `in_progress`, payment `created`, no approval | after the lease: decides, posts, records | 1 |
| customers or ledger read fails (UNAVAILABLE) | same | same | 1 |
| a check refuses | payment `rejected`, key `failed` (one transaction) | stored error replayed, nothing re-run | 0 |
| approval committed | approval, payment `created` | posts with `pay:<id>:post` (no new decision) | 1 |
| ledger `Post` sent, no answer (timeout, crash) | approval; posting maybe made | posts again; the ledger replays its record or posts now | 1 |
| ledger refuses (funds, frozen) | payment `rejected`, key `failed` | stored error replayed | 0 |
| ledger posted, before recording | posting, payment `created` | posts again → ledger replay (same txn id) → `settled` | 1 |
| recorded | payment `settled`, key `completed` (one transaction) | stored response, `replayed = true` | 1 |
| two attempts race after a takeover | both may post | the ledger key makes the second a replay; the CAS on the state lets one record; the other answers from the key | 1 |

Tests run the real ledger and the real customers service in process (each on
its own Postgres) with payments on a third: happy path; replay; 8 concurrent
identical requests (one ledger transaction); key reuse; KYC not verified and
suspended (nothing posted); account checks; single and daily limits;
insufficient funds (payment rejected, key failed, replayed); a crash injected
after the ledger posted, finished by a retry after the lease and by
`RecoverStale` (one posting each); authorisation refusals; paging; and the
captured logs searched for IBANs, names, contact data and the reference text.

### An IBAN as the creditor of an internal transfer

Not built. customers' `ResolveAccount` exists since P3.6 but refuses a
customer actor, and an internal transfer acts as the customer, so a creditor
IBAN is still UNIMPLEMENTED (decision 20). Building it means deciding what one
customer may learn about another from an IBAN. Payments would resolve it
before Begin (a read), store the creditor account id, and put the IBAN in
neither the payment row (internal payments have no counterparty columns) nor
the logs.

## Outbound payments (P3.5)

### Contract

`CreateOutboundPayment(idempotency_key, customer_id, debtor_account_id,
payee_id, amount_minor, currency, reference)`, callers `api` (as
`customer:<sub>`) and `prove`, like `CreateInternalTransfer`. The issue calls
it CreateOutboundTransfer; the contract had already announced
`CreateOutboundPayment`, so that name is used. Additions to `payments.proto`
are additive only: `Payment` fields 14 to 23 (payee id, masked counterparty
IBAN and name, BIC, UETR, end-to-end id, `RailStatus` enum, rail reason
code, ledger hold and void ids; 24 to 29 stay free), `ErrorReason`
`PAYEE_NOT_FOUND` (21), `PAYEE_NOT_SCREENED` (22), `RAIL_NOT_CONFIGURED`
(23).

Refusals before the hold (validation, authz, KYC, status, account, payee,
limits, insufficient funds at the hold) are errors, exactly as for internal
transfers: the payment is `rejected` and the key `failed`. Once the money is
held the call answers OK with the payment as it stands when the send step
ends, usually `SENT`, or `UNKNOWN` (answer lost), or `VOIDED` (the rail
refused the message outright), rarely already `SETTLED`. The key is
completed with that answer and replays it verbatim (decision 3); the
current state is `GetPayment`.

### Payees (as P3.5 left them; see "Payees (P3.7)")

Outbound needs a payee, and `payments.payees` with its screening columns has
existed since 00001. No payee RPC is added here: the tests create payees
through the store (`AddPayee`, then `RecordPayeeScreening`), which is what
P3.7's RPCs will call. The saga uses payees minimally: `Begin` inserts the
payment and the 00001 trigger refuses a payee that is unknown, another
customer's or deleted (`PAYEE_NOT_FOUND`, nothing written, no key); the
decision refuses a payee not screened `clear` (`PAYEE_NOT_SCREENED`, metadata
`screening`); and the database refuses `created -> held` unless the payee is
live and clear (MP006). If that last check fails after the ledger hold was
made (the payee changed in between), the hold is voided under `pay:<id>:void`
and the payment rejected. AddPayee, ListPayees, DeletePayee, the IBAN check
and the screening flow remain P3.7.

### The rail, as checked in `internal/rail`

- Participant API over mutual TLS; payments is the participant named
  `payments`, the rail presents `simulators`.
- `POST /v1/pacs008` answers 202 and processes asynchronously. The pacs.002
  comes **only by callback** (the rail POSTs to the participant's callback
  URL, also mutual TLS). There is **no status query**: the documented way to
  ask again is to resubmit the same pacs.008.
- **The rail dedupes by UETR** (checked: `Rail.submit`). A known UETR with
  the same content (end-to-end id, amount, IBANs, BICs; not the message id)
  is never settled twice: final → 202 and the final pacs.002 re-delivered;
  in flight → 202 only; dropped → processed again. Different content → 409.
  Payments builds the same message for every attempt (message id and
  creation time derive from the payment), so a retry is never a 409.
- Callbacks are not retried by the rail; a lost callback is resolved by the
  poll below.
- Fault modes as used by the tests: `fail` (RJCT), `timeout` (no HTTP answer,
  settles silently, no pacs.002), `duplicate` (pacs.002 twice), `out_of_order`
  (PDNG after the final status), `drop` (202, never settled or answered
  until resubmitted), `late_acsc` (ACSC after a delay), `delay`.

### Saga state table

Every step is committed before the next external call. Ledger keys are
`pay:<id>:hold`, `:settle`, `:void`; the UETR is generated once and stored
with the payment in `Begin`.

| State | What is true | Next step (who) | Outcome |
|---|---|---|---|
| `created`, no approval | key claimed, payment row committed | KYC, status, account, payee clear, limits → approval (request, retry, recovery) | refusal → `rejected` + key `failed` |
| `created`, approved | approval committed (00003: no hold without it) | `CreateHold` (no `expires_at`), then record `held` | funds/frozen → `rejected` + key `failed`; ok → `held`; the database refuses `held` because the payee changed since the check → refusal recorded with the hold (`payee_not_screened`, 00008) |
| `created` + refusal recorded (00008) | refused after its hold; the hold may already be released | `VoidHold`, then `rejected` (`payee_not_screened`) + key `failed` (request, retry, recovery); nothing is asked again, even if the payee is clear by now | `rejected` |
| `held` | hold in the ledger, maybe at the rail (crash after send) | customers `GetPaymentOriginator`, then submit pacs.008 | customers silent → stays `held`, nothing sent (`UNAVAILABLE`); originator refused → refusal recorded (`originator_<cause>`), nothing sent; 202 → `sent`; no answer/5xx/408/429/409 → `unknown`; other 4xx or unbuildable → refusal recorded (`rail_refused` / `message_invalid`) |
| `held` + refusal recorded | refused; the hold may already be released | `VoidHold`, then record `voided` with that reason (request, retry, recovery); neither customers nor the rail is asked again | `voided` |
| `held`/`sent`/`unknown` + ACSC recorded | rail settled | `SettleHold` into the settlement account → `settled` (callback, retry, recovery) | `settled` |
| `held`/`sent`/`unknown` + RJCT recorded | rail rejected | `VoidHold` → `voided` (`rail_rejected`) | `voided` |
| `sent` | rail acknowledged | wait for pacs.002; after the lease with no final status → `unknown` (recovery) | |
| `unknown` | outcome not known; **hold kept** | ask the originator again, resubmit the same pacs.008 each recovery pass | 202 → `sent` (rail re-delivers or produces the pacs.002); no answer or customers silent → stays; 4xx or originator refused → stays, incident |
| `settled`, `voided`, `rejected` | final for the saga (`settled → returned` is P3.6) | none | |

The key is completed (OK, payment as it stands) as soon as the payment is
past `held`. Nothing ever voids from `sent` or `unknown` without RJCT (the
schema refuses it), nothing voids after ACSC, and the hold never expires.

### pacs.002 handling

`ApplyStatusReport` (from `RailCallbackHandler`; only the `simulators`
certificate is heard) finds the payment by UETR, checks the end-to-end id,
and acts on (current state, current rail status, reported status). A
status is recorded with `SetRailStatus` (compare-and-set on the state)
before any ledger call; ACSC and RJCT are set once by the database (MP008),
so two concurrent reports serialise and the loser re-reads.

| Current | Reported ACSC | Reported RJCT | Reported ACCP / PDNG |
|---|---|---|---|
| `created`, `rejected` (never sent) | incident | incident | incident |
| `held` / `sent` / `unknown`, no final status | record, settle → `settled` (late ACSC after `unknown` settles) | record, void → `voided` | record; `held`/`unknown` → `sent` |
| `held`, refusal recorded | **incident** (`acsc_after_refusal`), not applied | ignored | ignored |
| `held` / `sent` / `unknown`, ACSC recorded | duplicate; finish the settle if a crash left it | **incident** (conflicting final), not applied | stale, ignored |
| same, RJCT recorded | **incident**, not applied | duplicate; finish the void if left | stale, ignored |
| `settled` / `returned` | duplicate, ignored | **incident: RJCT after ACSC**, refused and logged | stale (out of order), ignored |
| `voided` after RJCT | **incident: ACSC after void** | duplicate | stale |
| `voided` after an outright refusal | incident | ignored | ignored |
| no payment with the UETR | ignored, logged | ignored, logged | ignored, logged |

Incidents are logged at error level with `"incident":"<kind>"`, the payment
id, UETR, state and statuses (no PII) and change nothing; they need a person
(and P3.9's reconciliation). Answers to the rail: 200 with the result, 400
unreadable, 403 not the rail, 500 not applied (left to recovery). Inbound
pacs.008 and pacs.004 are handled since P3.6 (below).

### Recovery

`RecoverStale` (every `RECOVERY_INTERVAL`) takes payments untouched for
longer than the lease:

- outbound `created`/`held`: take the key over as the service that claimed it
  (as for internal) and run the same steps a retry runs, with the same ledger
  keys and UETR;
- outbound `sent`/`unknown`: `poll` (no key needed): a recorded final status
  is finished; `sent` becomes `unknown`; `unknown` is resubmitted;
- outbound keys still in progress whose payment is past `held` (crash between
  the payment step and completing the key): completed with the payment.

P3.9 owns reconciliation against camt.053; the poll here is the status
inquiry the rail offers (resubmission).

### Failure table

| Crash or failure after | Left behind | Retry (same key) or recovery | Holds | At the rail |
|---|---|---|---|---|
| validation / authz / payee not the customer's | nothing (no key) | same refusal | 0 | 0 |
| Begin committed | key in progress, `created` | decide, hold, send | 1 | 1 |
| a check or limit refuses | `rejected`, key `failed` | stored error | 0 | 0 |
| approval committed | approval, `created` | hold (no new decision), send | 1 | 1 |
| ledger hold made, not recorded (test point `after_hold`) | hold in ledger, `created` | `CreateHold` replays the same hold, then `held`, send | 1 | 1 |
| ledger refuses the hold (funds, frozen) | `rejected`, key `failed` | stored error | 0 | 0 |
| payee changed after the hold: refusal recorded with the hold, not released (`after_refusal`) | `created`, refused, hold open | releases the hold, `rejected`, key `failed`; nothing asked, nothing sent | 1 (voided) | 0 |
| hold released after that refusal, not recorded | `created`, refused | `VoidHold` replays, then `rejected`; nothing asked, nothing sent | 1 (voided) | 0 |
| `held` recorded, not sent (`before_send`) | `held`, key in progress | recovery or retry sends once | 1 | 1 |
| customers does not answer `GetPaymentOriginator` | `held`, key in progress, nothing sent | retry or recovery asks again, then sends | 1 | 0, then 1 |
| customers refuses the originator (account not theirs, frozen, suspended, closed, KYC lapsed) | `voided` (`originator_<cause>`), hold released, key completed | answer replayed | 1 (voided) | 0 |
| sent, answer not recorded (`after_send`) | `held`; rail has the UETR | resubmits the same UETR: rail answers 202 without processing again; its pacs.002 settles. **Known risk:** if customers refuses the originator before that resubmission, the payment is voided although the rail has it: the bank pays and the customer is not charged (decision 68, #219) | 1 | 1 (one record, position debited once) |
| submission timed out / 5xx | `unknown`, hold kept | poll resubmits until the rail answers | 1 | ≤1 |
| rail refused the message (4xx, not 409) from `held` | `voided` | answer replayed | 1 (voided) | 0 |
| refusal recorded, hold not released (`after_refusal`) | `held`, refused | releases the hold, `voided`; nothing sent or asked | 1 (voided) | 0 |
| hold released after a refusal, not recorded | `held`, refused | `VoidHold` replays, then `voided`; nothing sent or asked | 1 (voided) | 0 |
| pacs.002 recorded, ledger step not done | final rail status in `held`/`sent`/`unknown` | callback re-delivery, retry or recovery finishes with the same settle/void key | 1 | 1 |
| ledger settled, not recorded | as above | `SettleHold` replays, then `settled` | 1 settle | 1 |
| payment past `held`, key not completed | key in progress | retry or recovery completes it | 1 | 1 |
| hold-expiry worker runs while `unknown` | nothing changes: the hold has no `expires_at` | | 1 | |

### Tests

`internal/payments/service/outbound_integration_test.go` runs the real ledger
and customers in process (each on its own Postgres) as P3.4 does, payments on
a third, and the **real rail simulator** in process over mutual TLS (test CA,
`payments` and `simulators` certificates) calling the real callback handler.
Cases: happy path (one hold, one settle, debtor and rail position, hold has
no expiry, replay); RJCT (void, funds back; repeated RJCT duplicate, ACSC
after it an incident); timeout (`UNKNOWN`, the rail settled silently, the
hold is kept while `ledger.expire_holds` releases a control hold with an
expiry, recovery resubmits and the re-delivered ACSC settles once);
duplicate pacs.002 (applied once); out of order (PDNG after ACSC ignored;
RJCT after ACSC refused and logged); late ACSC after `unknown` settles; drop
(`sent` → `unknown` with the hold → resubmission settles, one record);
crashes before the send, after the ledger hold and after the send (one hold,
one rail record, position debited once); insufficient funds (rejected,
nothing at the rail); limits (single, and outbound counted in the daily
total); payee unscreened / potential match / another customer's; authz,
including the callback refusing a non-rail certificate; and the logs
searched for payee and customer IBANs, names and the reference. The store
test checks the 00003 rule. Issue #128 added: the pacs.008 the rail holds
names the customer (name, IBAN, `CUST` reference issued by Mizan's BIC), not
the bank, with one audited originator read and nothing of it in
`payments.payments`; customers down at the send (held, nothing at the rail,
recovery sends once); and the originator refused after the hold (customer
suspended: `voided`, `originator_customer_suspended`, hold voided, nothing at
the rail, the refusal audited). The no-PII log check now includes every
customer's name.

#### Model-based saga test

`TestSagaModel` plays random sequences against the real payments service over
gRPC, the real ledger and customers services and their databases, with a
scripted rail, and after every step compares them with a small model
(`saga_model_test.go`). The model is written from the tables of this note, not
from the code or the migrations.

- **Steps**: outbound payments and internal transfers (one or four copies at
  once), retries, a key reused for another request, pacs.002 (ACSC, RJCT,
  PDNG, ACCP; repeated, late, contradicting, or never delivered), pacs.004,
  the clock passing every lease, recovery passes, an ACSC racing a recovery
  pass, and the payee's screening changing (potential match, then clear
  again).
- **Faults**, for one step: the ledger down, refusing writes, committing and
  losing the answer, or losing only a release's answer; customers down or
  refusing the originator; the rail
  refusing, dropping, or timing out with or without having taken the payment;
  a crash at four points of the saga.
- **After every step**: state, rail status, recorded refusal, key, approval,
  return, holds, settlements, releases and postings of every payment; posted,
  held and available balance of both customers; the recorded history, only
  through allowed transitions; at most one charge; no open hold on a finished
  payment; one settlement for a settled one; one UETR and amount at the rail,
  and never a released hold for a payment the rail has.
- **At rest**: faults stop, the rail answers, recovery runs. Every payment and
  key is final, the rail and Mizan agree on each payment, and the ledger nets
  to zero.

A failure prints the seed and a shortened sequence. The normal run is 20
sequences of 40 steps; `SAGA_MODEL_SEED`, `SAGA_MODEL_SEQUENCES`,
`SAGA_MODEL_STEPS` and `SAGA_MODEL_FIRST` change it. Three permanent controls
must be caught: a saga that repeats its ledger requests under new ids, one
that releases a held payment's hold without having recorded the refusal, and
one that does the same for a created payment whose payee changed after its
hold. Random sequences reach decision 69's path rarely (it needs an approved
payment left `created`, the payee blocked, a lost release and the payee
cleared again), so six fixed sequences play it every run: the release's
answer lost or a crash before it, by recovery or a retry, then finished by
recovery or a retry.

The model plays the known risk of decision 68 (#219) and does not hide it: a
payment refused after a crashed send is marked, must end `voided`, is excused
only from the two checks it breaks (no released hold for a payment the rail
has, and agreement with the rail at rest), and is counted in the test's output
as `KNOWN RISK #219`.

Left out: the fraud rules (switched off), inbound payments, KYC changes, a
payee deleted (only its screening changes), the rail simulator and the HTTP
callback, and other currencies.

### Configuration (cmd/payments)

Optional: without `RAIL_URL` outbound answers `RAIL_NOT_CONFIGURED`, so
existing deployments start unchanged (compose is not touched here).
`RAIL_URL`, `RAIL_SERVER_NAME` (simulators), `RAIL_BIC`,
`RAIL_SETTLEMENT_ACCOUNT_ID` (the ledger id of `settlement:aani:AED`; the
ledger seeds it with a random id, so it is configuration),
`RAIL_SUBMIT_TIMEOUT` (5s, below `CALL_TIMEOUT`), `RAIL_CALLBACK_ADDR`
(:8443, mutual TLS), `RAIL_PEER_NAME` (simulators). The rail is always mutual
TLS, also under `GRPC_INSECURE_FOR_TESTS`. `RAIL_ORIGINATOR_NAME` and
`RAIL_ORIGINATOR_IBAN` are gone (issue #128): the debtor is the customer.

### The originator (issue #128, FATF Recommendation 16)

A cross-border or domestic wire must carry the originator's name, account
number, and one of: address, national identity number, customer
identification number, or date and place of birth (FATF R.16 and its
interpretive note; the UAE wire transfer rule in Cabinet Decision 10 of 2019
follows it). Until #128 the pacs.008 named the bank (`RAIL_ORIGINATOR_*`),
because payments holds no customer PII (ADR-007).

**What is sent.** `Dbtr/Nm` the customer's full name as on the Emirates ID,
shortened by customers to 140 characters (`Max140Text`) when longer: the
stored name may be up to 200, and the fixed rule is in customers.md,
"Rail-safe name" (issue #168). Payments sends it as given and keeps its
`Max140Text` validation as a backstop (`message_invalid`);
`DbtrAcct/Id/IBAN` the debit account's IBAN; `Dbtr/Id/PrvtId/Othr` the
**customer identification number**: `Id` the customer id without hyphens (32
characters, Max35Text), `SchmeNm/Cd` `CUST`, `Issr` Mizan's BIC. The bank stays
the instructing party as `DbtrAgt/FinInstnId/BICFI`. Not sent: an address
(customers holds none), the Emirates ID (national identity number: the
customer reference meets the rule without putting the most sensitive
identifier on the wire) and date of birth (no place of birth is held).

**Where it comes from.** customers `GetPaymentOriginator(customer_id,
ledger_account_id, payment_id)`, policy `{payments}` only, with the
request's actor (`customer:<sub>`, scoped to their own customer) or
recovery's `system:payments-recovery`. customers checks the account is the
customer's (`ACCOUNT_NOT_FOUND`), the customer is active with a verified,
unlapsed KYC record (`ORIGINATOR_NOT_ALLOWED`, `cause`
`kyc_not_verified`/`customer_pending`/`customer_suspended`/`customer_frozen`/`customer_closed`),
and writes a `pii.payment_originator` audit row (purpose, payment, account,
outcome; never the data) for every call, refusals included.

**When.** Immediately before each pacs.008 is built: the first send from
`held`, and each resubmission of an `unknown` payment. Not before the hold:
the decision's `GetKycStatus` already refuses a customer who may not pay, and
asking only when a message is about to leave keeps disclosures to payments
that really go out (a refusal at the hold or limits discloses nothing).

| At | customers answers | Payment |
|---|---|---|
| send (`held`) | originator | pacs.008 built and sent as before |
| send | `UNAVAILABLE`, timeout, other transient | stays `held`, nothing sent, `DEPENDENCY_UNAVAILABLE`; retry or recovery asks again |
| send | `CUSTOMER_NOT_FOUND`, `ACCOUNT_NOT_FOUND`, `ORIGINATOR_NOT_ALLOWED` | hold voided, `held → voided`, reason `originator_<cause>` (e.g. `originator_customer_frozen`, `originator_account_not_found`); key completed with the voided payment |
| send | anything else (INTERNAL, PERMISSION_DENIED) | stays `held`, `INTERNAL`, left to retry |
| resubmission (`unknown`) | not answering | stays `unknown`, nothing resubmitted |
| resubmission | refused | stays `unknown` (the first submission may be at the rail; only RJCT voids), logged as incident `resubmission_originator_refused` |

**Stored nowhere in payments.** The originator lives in memory for one
build; payments has no message archive (no pacs.008 body is stored in its
database, encrypted or not), and logs carry ids and reason codes only (the
outbound no-PII test now searches for every customer's name and IBAN). The
rail simulator keeps what it receives in memory, as a real rail would; that
is outside Mizan. Every resubmission rebuilds the same message: the name is
not changeable through any RPC and the IBAN belongs to the account, and the
rail's duplicate fingerprint uses IBANs, not names, anyway.

### KYC expiring while a payment waits

What happens today, as the harness scenario p3-kyc-expiry asserts it. KYC runs
out at its record's `expires_at`; the customers service's expiry job then
suspends the customer. The originator read looks at the date itself, so the
job does not have to have run.

| Payment when KYC runs out | What happens |
|---|---|
| outbound, held, not sent | not sent: `voided` (`originator_kyc_not_verified`, or `originator_customer_suspended` after the job), hold released (decision 52) |
| outbound, `sent` | finishes on the rail's answer: the rail has it |
| outbound, `unknown` | stays `unknown` with its hold; every recovery pass is refused the originator and logs an incident (decision 54). A late pacs.002 still finishes it, and once KYC is renewed recovery asks the rail again |
| internal, approved | finishes: it is never decided again |
| internal, not decided | `rejected`, `kyc_not_verified` |
| new | refused, `KYC_NOT_VERIFIED` |

Two limits. `GetKycStatus` answers with the stored state, not the date, so
between the expiry and the job's next run (`MAINTENANCE_INTERVAL`) a new
internal transfer still goes through (read in the code, not tested). And a
payment held by a crash right after its send is voided although the rail has
it, and the customer is not charged (decision 68, #219).

### Known gaps

Reproduced by a skipped test in `saga_known_gaps_test.go`
(`SAGA_KNOWN_GAPS=1` runs it, and it fails). Not fixed.

- **Blocked payments can starve recovery.** A pass takes the 100 open payments
  unchanged longest. An `unknown` payment whose originator is refused, or whose
  resubmission the rail refuses, is looked at and not changed, so it stays at
  the front. A hundred of them keep recovery from every other payment.

### Migration 00007: the refusal before the release

`payments.payments.refused_reason` (a reason code, set once, MP008): a held
outbound payment was refused, and why. Written before `VoidHold` is called.
A trigger enforces the order (MP015):

- it is recorded only in `held`, and only while the rail has given no status;
- a payment that has it takes no rail status and moves only to `voided`, with
  the same reason;
- `held -> voided` without it is refused, except on a recorded RJCT.

It is a column and not a state: a state would change the public
`PaymentState`, and until its hold is released the payment is held as far as
the customer can tell. It is not the `reason` column, which by its constraint
only a rejected or voided payment has. App: UPDATE of the column; reader and
auditor SELECT. The API does not return it; `reject_reason` appears when the
payment is `voided`, as before.

**What it fixes.** The hold used to be released first and the void recorded
second. If the ledger's answer was lost, or the process died, between the
two, the payment stayed `held` and recovery decided again. When the refusal
had gone away meanwhile (KYC renewed, a freeze lifted, a rail that now takes
the message) it sent a payment whose hold was gone: the rail settled,
`SettleHold` answered HOLD_NOT_OPEN, and the customer was never charged.

**Two attempts at once.** The key's lease normally keeps one attempt per
payment. If a slow one overlaps another, whoever records first decides: a
rail status recorded first stops the refusal (the payment goes on from that
status), and a refusal recorded first stops the status. An attempt that got a
202 for a payment refused meanwhile logs the incident `sent_after_refusal`
and finishes the void, and an ACSC then is `acsc_after_refusal` or, once
voided, `acsc_after_void`: the money has left, the customer is not charged,
and a person must act.

**What it does not fix.** It stops a refused payment from being sent later. A
payment that was already sent, by an attempt that died before recording it,
can still be refused and voided: decision 68.

A payment left `held` by the old code with its hold already released is not
found by the migration (the hold is the ledger's to know).

### Migration 00008: the refusal before the release, when the payee changed

The same rule as 00007, one step earlier (decision 69). `CreateHold`
succeeds, then the payee's screening changes (or the payee is deleted), so
the database refuses `created -> held` (MP006). The saga used to release the
hold and then reject the payment. If the ledger's answer to the release was
lost, or the process died between the two, the payment stayed `created` and
approved; if the payee was cleared again before the next attempt,
`CreateHold` replayed the same, released, hold and the payment was sent with
nothing held: the rail settled and the customer was never charged.

Now `RecordHoldRefusal` writes `refused_reason` (`payee_not_screened`) and the
hold's id on the `created` payment in one update, before `VoidHold`. The
trigger of 00007 is replaced (MP015):

- on a `created` payment a refusal is recorded only together with the hold
  it is about to release, and the payment stays `created`;
- a refused `created` payment moves only to `rejected`, for that reason: never
  to `held`, so never to the rail; a refused `held` one only to `voided`, as
  before.

Two checks change: `payments_refused_shape` allows a refusal on a `created`
or `rejected` payment that has a hold id, and `payments_hold_refused` allows
a hold id on a `created` or `rejected` payment only with a refusal. The
rejected payment keeps the hold's id (the API's `ledger_hold_id` shows it),
so its history names the hold that was placed and released. The release's own
id is not stored: by `payments_voided_has_void` only a voided payment has one,
and the ledger has it under the payment's void key. The client's answer is
unchanged: `FAILED_PRECONDITION PAYEE_NOT_SCREENED` (`screening: changed`),
the key `failed`. Any later attempt (retry or recovery) finds the refusal,
releases the hold again (idempotent) and finishes the rejection, asking
nobody.

What the database does not see: that a hold exists before it is recorded. A
saga that released first would still pass the database; the order is the
service's, and the tests and the model's control check it.

Tested in `TestReleasedHoldOfAChangedPayeeIsNeverSent`
(`refusal_integration_test.go`: the release's answer lost, finished by
recovery or by the client's retry, and a crash before the release), the store
test of 00008, and the saga model.

### A suspension racing the send (issue #169, item 2)

The originator read and the send are two steps. customers checks the
customer's status in the read's own transaction and commits; payments then
builds the pacs.008 and submits it with no second check. A sanctions case
that opens (customer `suspended`, accounts `debit_blocked`) or a freeze that
commits **after the read commits and before the rail takes the message**
does not stop that payment. The window is one request's time between the
two calls: milliseconds normally, up to the rail client's timeout when the
submission hangs. Recovery and resubmission ask for the originator again, so
a payment that did not leave in that first attempt is refused (`voided`, or
`unknown` with incident `resubmission_originator_refused`); only the first
send can slip. One case looks stopped but is not: a crash right after the
send (`after_send` in the failure table) leaves the payment `held` although
the rail has it, and recovery's second read, refused after the freeze, voids
it (`originator_<cause>`) while the money still leaves. In that case the hold
is released, so when the rail settles **the bank has paid and the customer is
never charged**. The rail's ACSC is then an incident (`acsc_after_refusal` or
`acsc_after_void`), which shows the loss and does not prevent it. It is a
known risk of its own: decision 68,
[issue #219](https://github.com/HassanRazaMuhammadTufail/mizan/issues/219).

**Accepted, not closed** (decision 66). Closing it needs a lease that
customers honours until payments reports the send (customers refuses to
suspend a customer with a payment in flight, or the freeze waits for it),
or a re-check after the send that can no longer unsend. Either ties every
outbound payment, and every freeze, to the other service being up and
answering: a freeze must apply at once (customers.md, "Tamper evidence"),
and payments must not stall on customers' locks. The exposure is one
payment per customer per race, of an amount already approved under the
limits before the freeze.

**After the race.** What happens to a slipped payment depends on when the
rail's ACSC arrives. If it settles while the accounts are only
`debit_blocked` (case open), the hold settles normally and the payment is
`settled`. If the freeze (`frozen`) is already in place, the ledger refuses
to settle the hold (ledger-schema.md, R13) and the payment stays `sent`
(ACSC recorded) with its hold, retried by recovery until a person acts;
the money has left at the rail either way.

**Recovery path.** Staff list the payments to check: the console's
screening queue has "Payments to check" on every open or confirmed case, and
shows it after "Confirm match" (console.md). It reads the customer's
payments through the staff API's ListPayments (no new RPC) and lists the
**outbound** payments created from **15 minutes** before the case opened
(when the customer was suspended) onwards that may have left: every state
but `created` and `rejected`, and `voided` only with an `originator_*`
reason (the crash case above). 15 minutes is far wider than the window,
so clock differences and a slow submission are covered; a list longer than
10 pages of 100 says so. For each payment that left, compliance asks the
beneficiary bank to return the funds. Mizan has no outgoing recall message
(camt.056); the request goes out of band. The bank's answer is a pacs.004,
which `ApplyPaymentReturn` already books ("Returns of our outbound
payments"): the original becomes `returned` and the money is credited to the
customer's account, which a freeze accepts (inflows are allowed). A return
for a payment still `sent` because its settle was refused is an incident
(`return_for_unsettled_payment`, decision 43) and needs a person in the
ledger and payments both. Not built: an automatic flag or incident from the
freeze flow itself (customers would have to call payments).

## Inbound payments and returns (P3.6)

### Flow

The rail settles an inbound transfer on its books before it delivers the
pacs.008 to payments' callback (`X-Rail-Message: pacs.008`), and it never
retries a callback. So the money is already Mizan's at the rail; the only
question is whose it is here, and the record must be durable before the rail
hears 2xx.

1. **Read and check** (`checkInbound`): the creditor agent is Mizan's BIC,
   both IBANs are valid UAE IBANs (mod-97, 23 characters), the debtor agent
   is a BIC, texts within limits. Anything else is 400 and nothing is stored
   (decision 45).
2. **Store first** (`CreatePayment`, kind `inbound`, state `created`): the
   debtor (counterparty) name, IBAN and agent, the creditor IBAN (app-only
   column, masked copy for readers), amount, UETR, end-to-end id and
   remittance. The UETR is unique in the database: a second delivery gets
   `ErrDuplicateUETR`, re-reads the row and answers from its state
   (`credited`, `held`, `returned`), so it is never credited twice. A
   different message with a known UETR is an incident (`inbound_uetr_conflict`).
3. **Decide** (`decideInbound`): screen the debtor name against the UN list
   (`internal/payments/sanctions`, same engine and bands as customers'
   screening); resolve the creditor IBAN to a customer and account
   (`AccountResolver`, customers' `ResolveAccount`, below); check the ledger
   account (exists, customer class, open, currency). A refusal rejects (step
   5); otherwise `RecordInboundDecision` stores the customer, account and
   screening result, once (trigger, MP008), before any ledger call.
4. **Post**: `clear` posts `payment_in` (key `pay:<id>:post`) from the
   settlement account to the customer and moves `created -> settled` with
   the transaction id. `potential_match` posts `payment_suspense` (key
   `pay:<id>:suspense`) from settlement to the suspense account and moves
   `created -> held` (new transition) with the suspense transaction id; it
   waits there for compliance (release or return is a later task, decision
   36). The database refuses `settled` without `clear` and `held` without
   `potential_match` (MP013).
5. **Return** (`RejectInbound`): the payment moves `created -> rejected`
   with a reason and, in the same transaction, a row in
   `payments.inbound_returns` records the pacs.004 Mizan owes (reason code).
   Then the pacs.004 is built from the stored row (message id derived from
   the payment id, so every attempt is the same message) and sent to the
   rail's `/v1/pacs004`; the answer is recorded once (`sent_at`, or
   `rail_refused_status` for a 4xx, logged as incident `return_refused`). An
   unanswered send stays due and recovery sends it again; the rail treats a
   repeated return of the same amount as the same return. **Nothing is
   posted for a returned inbound payment** (decision 33).
6. Answer 200 with the result word only after step 2 committed; if step 2
   failed, 500 (the rail does not retry, so this is also in the log and on
   the rail's camt.053 for P3.9).

### State and decision table

| Situation | Screening | Payment | Ledger | pacs.004 | Answer |
|---|---|---|---|---|---|
| clear, open AED customer account | `clear` | `settled` | `payment_in` settlement → customer | none | 200 `credited` |
| potential match (or unscreenable name, decision 37) | `potential_match` | `held` | `payment_suspense` settlement → suspense | none | 200 `held` |
| sanctions match | `confirmed_match` | `rejected` `sanctions_match` | none | RR04 | 200 `returned` |
| IBAN not Mizan's customer, or its ledger account is not a customer account | clear | `rejected` `account_not_found` | none | AC01 | 200 `returned` |
| customer closed, or ledger account closed | clear | `rejected` `account_closed` | none | AC04 | 200 `returned` |
| the ledger refuses the credit as not active (frozen) | clear | `rejected` `account_not_active` | none | AC06 | 200 `returned` |
| other currency than the account | clear | `rejected` `currency_mismatch` | none | CURR | 200 `returned` |
| account lookup, ledger or screening unavailable | none yet | `created` | none | none | 200 `stored`; recovery decides later |
| redelivered | as stored | unchanged | unchanged | not resent | 200 with the stored result |
| same UETR, different message | unchanged | unchanged | none | none | 200 `incident` |
| not for Mizan, invalid IBAN, unreadable | none | not stored | none | none | 400 |
| store write failed | none | none | none | none | 500 |

A ledger refusal on the credit after the decision is a return
(`ACCOUNT_NOT_ACTIVE` AC06, `ACCOUNT_NOT_FOUND` AC01, `CURRENCY_MISMATCH` CURR);
other ledger errors leave the payment `created` for recovery.

### Returns of our outbound payments (inbound pacs.004)

The rail books a return from the creditor bank and delivers its pacs.004 to
us (`X-Rail-Message: pacs.004`). `ApplyPaymentReturn`:

| Situation | Effect | Answer |
|---|---|---|
| outbound `settled`, same end-to-end id, amount ≤ original, same currency | `return` payment created (customer, credited account = original debtor account, reason), `payment_return` posted settlement → customer (key `pay:<return id>:post`), return `settled` and original `returned` in one transaction | 200 `applied` |
| delivered again / concurrently | nothing posted again (one live return per payment, index; ledger key) | 200 `duplicate` |
| ledger unavailable after the return row | return left `created`; recovery posts it | 200 `stored` |
| unknown UETR | incident `return_unknown_uetr` | 200 `incident` |
| end-to-end id differs, or not an outbound payment | incident `return_reference_mismatch` | 200 `incident` |
| outbound not settled (`held`, `sent`, `unknown`, `voided`, …) | incident `return_for_unsettled_payment` (decision 43) | 200 `incident` |
| original `returned` but no live return row | incident `returned_without_return` | 200 `incident` |
| amount above the original or other currency | incident `return_amount_mismatch` | 200 `incident` |
| a live return with another amount | incident `conflicting_return` | 200 `incident` |
| the ledger refuses the credit | incident `return_credit_refused`, left `created`, retried by recovery | 200 `stored` |

Incidents are logged at error level, change nothing and are answered 200
(decision 44).

### Recovery

`RecoverStale` now also takes inbound payments and returns left `created`
(re-running the decision and posting under the same keys) and
`inbound_returns` rows due (no answer, older than the lease) and sends their
pacs.004 again. Inbound `held` payments are not open work for recovery
(`ListOpenPayments` excludes them); they wait for compliance.

### Reconciliation (P3.9)

Every inbound payment the rail settled appears on the rail's camt.053 by
UETR. A credited or held payment matches the ledger posting; a returned
payment matches two statement entries (the credit in and the return out)
and no posting (decision 33). P3.9 joins on UETR and flags a statement entry
with no payment row (the 500 case, or a 400 for a message the rail did
settle).

### Migration 00004

New columns on `payments.payments`: `creditor_iban` (UAE mod-97 check,
app-only) with generated `creditor_iban_masked`, `screening_status`,
`screening_list_version`, `ledger_suspense_txn_id`. Checks: an inbound
payment has a creditor IBAN and no other kind does; screening columns are
inbound-only, need a list version and are never `not_screened`; a moved
inbound payment was screened; `held` inbound has its suspense transaction,
customer and account. Transition `inbound: created -> held`. Trigger
`payments_inbound_rules`: decision columns set once and only on a created
inbound payment (MP008), money moves only with the matching screening
(MP013). Table `payments.inbound_returns` (one row per rejected inbound
payment, insert only for a rejected inbound payment (MP013), answer final
(MP008), partial index of those due). Grants: app writes only the decision
columns and the two answer columns; reader and auditor read masked columns
only.

### Configuration (cmd/payments)

`SCREENING_UN_LIST` (path of the UN list XML; without it AddPayee answers
`SCREENING_NOT_CONFIGURED` and inbound payments are stored, not credited),
`RAIL_SUSPENSE_ACCOUNT_ID` (the ledger id of `suspense:AED`, seeded with a
random id), `PAYEE_COOLING_OFF` (default 1h). The account resolver is always
wired (over the customers connection). Inbound payments are credited only with
`RAIL_URL`, `RAIL_SUSPENSE_ACCOUNT_ID` and `SCREENING_UN_LIST` all set: the
command logs "inbound payments are credited" at start, or a warning naming
what is missing, and then only stores them (`TestInboundWiring`). A configured
list that cannot be read stops the start. In compose, `make service-env`
writes the suspense account id and the repository's synthetic UN list is
mounted.

### From the ledger (its migration 00004)

`payment_in` cannot touch the suspense class, so ledger migration
`00004_codes_cards_products_suspense.sql` added the code `payment_suspense`
(payments, posted; customer, settlement and suspense accounts). `customer` is
in the classes so the later release (suspense → customer) uses the same code.

### From customers: ResolveAccount

`ResolveAccount(iban)` returns the customer id, the account (ledger account
id, masked IBAN, currency, product code) and the customer's status
(customers.md, "Account by IBAN"): payments' certificate only, no customer
actor, audited and counted there. The status is needed to return money sent to
a closed customer (AC04).

`NewAccountResolver` (`internal/payments/service/resolver.go`) turns the answer
into credit, return or wait. A return cannot be undone, so only customers' own
answer causes one:

| customers answers | Payment |
|---|---|
| an account, customer pending, active or suspended | decided on the ledger account, as above |
| an account, customer closed | returned, AC04 |
| NOT_FOUND with reason `ACCOUNT_NOT_FOUND` | returned, AC01 |
| unavailable, too slow, any other status or reason, NOT_FOUND without the reason, an incomplete answer or a status this build does not know | stays `created`; recovery asks again |

### Tests

Real ledger, real customers database, real rail simulator over mutual TLS,
with a second participant ("otherbank"): an inbound payment sent through the
rail is credited, then delivered eight more times at once and credited once;
an unknown IBAN is returned (the rail shows the transfer returned with AC01,
`inbound_returns` sent); a listed sender is returned RR04; a potential match
is held in suspense and left by recovery; closed customer AC04, other
currency CURR; 400s store nothing; account lookup down then recovery credits
once; the rail down for the pacs.004 then recovery sends it once; a settled
outbound returned by the other bank through the rail credits the customer
back once, also with eight concurrent redeliveries; returns for unknown,
voided or over-amount payments are incidents; logs searched for IBANs,
names and remittance. Store tests cover the 00004 rules.
`TestInboundWithCustomersOverMTLS` runs the resolver against a customers
server set up as `cmd/customers` does (mutual TLS, caller from the
certificate): credited, eight redeliveries credited once, unknown IBAN AC01,
the customers server stopped (nothing decided, posted or returned) and started
again (recovery credits once). `TestAccountResolver` covers the table above.
`make smoke` does the first and third on the running stack.

## Payees (P3.7)

### Contract

`AddPayee(idempotency_key, customer_id, iban, name, agent_bic)`,
`ListPayees(customer_id)`, `DeletePayee(customer_id, payee_id)`. Policy:
add and delete `{api, prove}`, list also `{console}` (staff read). A
customer actor acts only for itself (`CUSTOMER_MISMATCH`); another
customer's payee is `PAYEE_NOT_FOUND`. Responses carry `iban_masked`,
`name_masked`, the agent BIC, `screening` (`CLEAR` or `PENDING_REVIEW`),
`created_at` and `available_at` (created + cooling-off). The full IBAN and
name are never returned or logged.

### AddPayee

1. Validate: idempotency key, IBAN (`internal/iban`: spaces removed, mod-97,
   country `AE`, 23 characters), not a Mizan IBAN (bank code 999: pay a
   Mizan customer with an internal transfer), name whitespace-collapsed,
   1–140 characters, letters required, no control characters, BIC.
2. Screen the name (UN list). Unscreenable (no letters) is
   `INVALID_REQUEST`.
3. In one transaction (`AddPayeeOnce`): claim the key (or replay it), insert
   the payee, audit, record the screening, audit, and for a
   `confirmed_match` soft-delete it with an audit row; finish the key.
4. Answer: `clear` and `potential_match` return the payee (a potential match
   cannot be paid, `PAYEE_NOT_SCREENED`, until compliance clears it). A
   `confirmed_match` answers `FAILED_PRECONDITION PAYEE_REFUSED` with no
   reason (decision 39); the key replays the same refusal.
   A live payee with the same IBAN is `ALREADY_EXISTS PAYEE_ALREADY_EXISTS`
   (metadata `payee_id`), and the key is not kept.

### Cooling-off

An outbound payment to a payee younger than `PAYEE_COOLING_OFF` is recorded
and rejected (`payee_cooling_off`, `FAILED_PRECONDITION
PAYEE_COOLING_OFF`, metadata `payment_id`, `available_at`), before any
hold. Default 1h in cmd/payments, 0 in tests (decision 40). `created_at` is
the database's, so it cannot be backdated.

### DeletePayee

Soft delete, audited; repeating it on an already-deleted own payee answers
the same payee. A payee refused as a sanctions match cannot be "deleted" by
the customer (it was never theirs to see): `PAYEE_NOT_FOUND`.

### Tests

Add (spaces in IBAN and name accepted), replay, key reuse, duplicate IBAN,
pay the new payee; cooling-off refuses a payment; potential match listed as
pending review and not payable; match refused without a reason, replayed,
never listed, kept deleted with `confirmed_match`; validation (checksum,
non-UAE, Mizan IBAN, empty name, bad BIC, no letters); another customer's
payees invisible, staff list but cannot add or delete; delete idempotent
and not payable; no names or IBANs in the logs.

## Fraud rules (P3.8)

`internal/fraud` (docs/design/fraud-rules.md) decides every internal
transfer and outbound payment before money moves. This section is how
payments calls it (issue #32); the rules themselves are in that note.

### Where

In the decision step (`approve`, `fraud.go`), which runs only while the
payment has no approval: after KYC, customer status, accounts, the payee's
screening and cooling-off (outbound), and the customer's limits being read;
before the approval insert, so before any ledger posting or hold. The single
limit is told before the rules run (it needs no history; the database
checks it again with the daily and monthly limits on the insert). A retry or
recovery that reaches the decision step again reads the recorded decision
instead of deciding again.

### What the rules see

| `PaymentContext` | From |
|---|---|
| `PaymentID`, `CustomerID`, kind, amount, currency | the payment row |
| `At` | the payment's `created_at` (the database's), so a retry decides at the same time |
| `Channel` | `app` when the caller is `api`, else `api` (no rule reads it yet) |
| `CustomerSince` | the debtor ledger account's `created_at` (opened at KYC verification): the tenure the dormancy rule needs |
| `BalanceMinor` | the debtor account's available balance (ledger `GetAccount`, one extra read per payment) |
| `SingleLimitMinor` | the single-payment limit from `GetCustomerLimits`, already read |
| `Payee` (outbound) | the payee row: id, `created_at`, `created_at + PAYEE_COOLING_OFF`, and first use = no other payment to it that is not `rejected` or `voided` |
| `KYCTier`, `Session` | not set: no rule reads the tier, and the api gateway forwards no device or location yet, so `new_device` and `geo_jump` never fire |
| `StepUpPassed` | true only with a verified step-up (below) |

History (`FraudHistory`) reads payments' own tables on
`payments_customer_recent`: the customer's payments created in the window
before `At`, not `rejected` or `voided` (internal and outbound as money out,
with the payee's `created_at`; inbound and returns credited to them as money
in), capped at `MaxHistory + 1` rows so an overflow is an error. Internal
transfers the customer *received* name no customer on the row and are not
counted; the last-activity read for dormancy therefore misses a customer
whose only activity is receiving internal transfers, which can only make the
dormancy rule fire more (review), never less.

### Outcomes

| Decision | Payment | Error | Metadata |
|---|---|---|---|
| allow | approval, then post / hold | | |
| step-up | `rejected` `fraud_step_up_required` | `FAILED_PRECONDITION FRAUD_STEP_UP_REQUIRED` | `payment_id`, `challenge_id` (absent with no verifier) |
| review | `rejected` `fraud_review` | `FAILED_PRECONDITION FRAUD_REVIEW` | `payment_id` |
| block | `rejected` `fraud_blocked` | `FAILED_PRECONDITION FRAUD_BLOCKED` | `payment_id` (the rule is not told) |
| step-up answer that does not fit | `rejected` `fraud_step_up_invalid` | `FAILED_PRECONDITION FRAUD_STEP_UP_INVALID` | `payment_id` |
| rules cannot judge (`ErrInvalidContext`, `ErrHistoryTooLarge`) | `rejected` `fraud_check_failed` | `INTERNAL FRAUD_CHECK_FAILED` | `payment_id` |
| rules did not answer (history read failed, deadline) | stays `created`, key in progress | `UNAVAILABLE DEPENDENCY_UNAVAILABLE` | |

Refusals follow the cooling-off pattern: the payment is rejected and the key
failed in one transaction, and the same key replays the same error. The
decision is recorded before it is acted on, so a crash between the two
replays the same decision. An unknown recorded outcome is refused as a
block.

### Step-up (mocked)

1. A step-up decision is recorded and the payment rejected; the refusal
   carries `challenge_id` = `StepUpVerifier.Challenge(customer, binding)`,
   where the binding is the refused payment's id, kind, the calling service,
   the API client and idempotency key it was sent with, the amount and
   currency, the debtor account and the creditor account or payee.
2. The client sends the same payment again with a **new** idempotency key
   (the first key is final) and `step_up {payment_id, challenge_id,
   response}`.
3. Payments checks the named payment: same customer, kind, amount, currency,
   debtor, creditor and payee; `rejected` with `fraud_step_up_required`; at
   most `FRAUD_STEP_UP_TTL` (10 min) older than the new payment; sent by the
   same service and API client; and the verifier accepts the response for
   its binding. Anything else is `FRAUD_STEP_UP_INVALID`.
4. The rules then decide with `StepUpPassed = true`: step-up reasons are
   satisfied; review and block (escalated review included) stand.
5. The decision records `step_up_payment_id`, which is unique: a
   confirmation is spent once, whatever the outcome, and the database also
   refuses one that does not name a step-up refusal of the same customer
   (MP014).

`fraud.MockStepUp` (HMAC of the binding under a per-process key, one fixed
code) is the verifier when `FRAUD_MOCK_STEP_UP=true`; it must never be set
in production. Without a verifier step-up refusals carry no challenge and
cannot be passed. Recovery has no request, so a payment it decides is
decided without a step-up answer (it can only refuse more); the client's own
retry with the same key carries the answer.

### Migration 00005

`payments.fraud_decisions`: `payment_id` (primary key: decided once),
`customer_id` (copied by the trigger), `outcome` (`allow`, `step_up`,
`review`, `block`), `reason_codes` (`FRAUD_*` only, checked), `reasons`
(JSON array of rule, code, outcome, satisfied, numbers-only detail),
`escalated`, `config_version` (hex fingerprint), `step_up_payment_id`
(unique), `service`, `actor`, `decided_at` (trigger). The insert trigger
accepts only a created internal or outbound payment and a step-up that
names a payment of the same customer rejected `fraud_step_up_required`
(MP014). Append-only (MP004). A second trigger on `payment_approvals` refuses
an approval without an `allow` decision (MP014), so no code path can post or
hold money the rules did not allow; it fires after the 00002 trigger, so a
payment that cannot be approved at all is still MP012. Grants: app SELECT and
INSERT of the decision columns; reader and auditor SELECT (no personal data
in it). Store: `RecordFraudDecision` (insert, or read back the first),
`GetFraudDecision`, `ListFraudActivity`, `LastFraudActivity`,
`PayeePaidBefore`.

### Configuration (cmd/payments)

The rules always run (`fraud.DefaultConfig()`, validated at start; nil
`Deps.Fraud` is the same). `FRAUD_NEW_PAYEE_CAP` (minor units, default
1,000,000 = 10,000 AED), `FRAUD_STEP_UP_TTL` (10m), `FRAUD_MOCK_STEP_UP` and
`FRAUD_MOCK_STEP_UP_CODE` (4 to 12 digits). The fingerprint is logged at
start and on every decision.

### Logs and personal data

One line per decision: payment id, outcome, reason codes, escalated, config
fingerprint, whether a step-up was spent. Never amounts, the detail, other
ids, the challenge or the response. The step-up response is not stored (only
inside the request hash).

### Tests

`internal/payments/service/fraud_integration_test.go`, on the real ledger,
customers and rail as the other payments tests: allow recorded and posted;
the eighth transfer in an hour reviewed, nothing posted, replayed; velocity
step-up required (challenge, replay), refused for a wrong code, a wrong
challenge, another amount, another API client or no such payment, then
passed once (allow, `step_up_payment_id`, reason satisfied, posted, replayed)
and refused when reused; a passed step-up that meets a review stays
reviewed; rules that do not answer leave the key in progress and recovery
finishes the payment once; rules that cannot judge reject
`fraud_check_failed` with no decision recorded; outbound: the new-payee cap
blocks past 10,000 AED across new payees (nothing held or sent, metadata
`payment_id` only, up to the cap allowed), a large first payment to a payee
added moments ago escalates to review under the default rules, an outbound
step-up is bound to its payee, passes, and the payee is then no longer new;
and logs and recorded decisions searched for names, IBANs, references, the
step-up code and customer, account and payee ids.
`internal/payments/store/fraud_integration_test.go` checks the 00005 rules.
The outbound limits test runs with the new-payee rules off (it pays 50,000
AED to a payee added a moment ago); every other existing test runs under
the default rules unchanged.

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
| Our customer as originator: name, full IBAN, customer reference | **not stored**: asked of customers (`GetPaymentOriginator`, audited there) for each pacs.008 build and dropped after it (issue #128) | nobody |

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

## Events (P4.3)

Payments publishes one event, `payment.settled` on `payments.events.v1`
(`proto/mizan/events/v1/payment_events.proto`), which the AML service
consumes. The field-by-kind table, the counterparty reference and what is
not published are in `docs/design/events.md` ("Payments").

- **Where.** `internal/payments/store/events.go`, called by
  `TransitionPayment` and `SettleReturn` after the update, before the key
  is finished: a refused or stale settlement, a rolled-back transaction or
  an idempotent retry writes no event.
- **Migration 00006.** `outbox.SQL("payments")` (checked by
  `TestMigrationOutboxBlockIsCurrent`); `CONNECT` for
  `mizan_payments_publisher`; column `creditor_customer_id` (internal
  only, set once and only by the update that settles, MP008; app UPDATE,
  reader and auditor SELECT). The roles file adds `mizan_payments_publisher`
  and `mizan_payments_publisher_login`.
- **Internal transfers** set `creditor_customer_id` from the ledger's
  account (the customer `checkCreditor` already required): from the decision
  on the first attempt, or by asking the ledger again when a retry or
  recovery finds the payment already approved.
- **Counterparty reference.** `COUNTERPARTY_REF_KEY(_FILE)`, required with
  `RAIL_URL`; compose reads `.secrets/payments_counterparty_ref_key`
  (`make secrets`). Losing or changing the key changes every reference, so
  AML's ring rule would see new accounts: rotate only with a plan for that.
- **Publisher.** `cmd/payments/publisher.go` (as the ledger's), with
  `OUTBOX_DATABASE_URL(_FILE)`, `KAFKA_BROKERS`, `KAFKA_SERVER_NAME`, and
  `tracing.TracerProvider()`. Compose does not run it yet (no
  `OUTBOX_DATABASE_URL`): events wait in the outbox.
- **Mismatches with the contract, for review.** `settled_at` is the
  payments commit time of the settlement, not the ledger posting's time
  the proto names (payments does not receive it; the two are milliseconds
  apart for an internal transfer, and for an outbound payment the ledger
  settles the hold just before the update). Internal transfers settled
  before 00006 have no `creditor_customer_id` (none was published anyway).
  The proto models only `PaymentSettled`, so the other states are not
  published (events.md).
- **Tests.** `store.TestOutbox` (one row per settlement of every kind, none
  for other changes, rollbacks, stale retries or a missing key; no IBAN or
  name in a payload; sequences gap-free; AML's `consumer.Movements` accepts
  each event; the publisher delivers them to Kafka) and
  `service.TestPaymentsToAMLEndToEnd` (five transfers through the gRPC API
  reach the real AML consumer and engine and raise one structuring alert on
  the receiver; one trace from the server span through outbox, Kafka and
  the AML consumer span; redelivery changes nothing).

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
| app | SELECT; INSERT of the fields it supplies; UPDATE of state, ledger ids, rail status, reason, refused reason | SELECT; INSERT; UPDATE of screening and `deleted_at` | SELECT; INSERT; UPDATE of state, response, payment id, `locked_at`; DELETE (expired only) | SELECT | SELECT; rows only through `audit()` |
| reader | masked columns only | masked columns only | no hash or response | SELECT | none |
| auditor | as reader | as reader | as reader | SELECT | SELECT, `verify_audit()` |

The app never updates amounts, accounts, counterparties, UETRs or timestamps,
never writes `payment_events` (a `SECURITY DEFINER` trigger does), and never
deletes a payment or payee.

SQLSTATEs (domain `payments.mizan`): MP001 transition not allowed or final;
MP002 idempotency key final or set-once; MP003 identity missing; MP004
`payment_events` (and, from 00002, `payment_approvals`) append-only; MP005 key
not yet expired; MP006 payee not usable; MP007 return not allowed; MP008
set-once field; MP009, MP010, MP011 single, daily, monthly limit exceeded;
MP012 approval not allowed, or an internal payment settled without one;
MP014 fraud decision not allowed, or an approval without a fraud `allow`;
MP015 a refused payment can only be voided (held) or rejected (created, from
00008), and a held one only once its refusal is recorded (or on RJCT).

`payment_approvals` (00002): app SELECT and INSERT of the three limits only
(customer, currency, amount, day and totals are set by the trigger); reader
and auditor SELECT (no personal data in it).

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

### Added decisions for review (P3.4)

12. **A limit approval row, written before the ledger call** (migration
    00002), is both the limit check (per-customer lock, exact, no race) and the
    durable "decided" marker that stops a retry from refusing a payment the
    ledger may already have posted. Alternatives: checks before Begin (no
    record of refusals, and the decision is not durable), or an `approved`
    payment state (an enum change and a transition-table change).
13. **Daily/monthly = calendar day/month in Asia/Dubai by the database clock**,
    summing approved internal and outbound payments not rejected or voided,
    including in-flight ones. Internal transfers count as outflow.
14. **Refusals after the claim are recorded**: the payment `rejected` with a
    reason code and the key `failed` with the error (naming the payment),
    replayed on retry (decision 3). Validation and authorisation refusals leave
    nothing.
15. **A dependency that does not answer leaves the key in progress**; the
    client gets `DEPENDENCY_UNAVAILABLE`, then `IDEMPOTENCY_KEY_IN_PROGRESS`
    until the 30 s lease passes, after which a retry (or recovery) takes over.
    Keys cannot be released early (the 00001 triggers force `locked_at` to
    `now()`).
16. **The creditor must be a customer-class account**, not closed, in the
    payment's currency; the creditor's KYC is not checked (money may arrive for
    a suspended customer, as in customers.md). The creditor's max-balance limit
    is not checked.
17. **The payer's reference stays in payments** (`remittance_info`, app-only);
    the ledger gets a fixed description and the payment id. The reference is
    returned to the payer, the payee and staff.
18. **Callers `api` (new certificate) and `console`**; `api` must act as a
    customer and send the Kong consumer as `x-mizan-client-id`.
19. **Recovery finishes the key as the service that claimed it**, with actor
    `system:payments-recovery`, because keys are scoped by `mizan.service`.
20. **An IBAN creditor of an internal transfer is not built**; the contract
    field exists and answers UNIMPLEMENTED. `ResolveAccount` now exists, but
    only for payments' own jobs (customers.md, "Account by IBAN").
21. **`IDEMPOTENCY_KEY_REUSED` is INVALID_ARGUMENT** (the design's 422), where
    the ledger and customers use ALREADY_EXISTS.

### Added decisions for review (P3.5)

22. **Outbound holds have no expiry** (decision 4 settled). `HoldRequest`
    never sets `expires_at`, and the client refuses a hold the ledger returns
    with one. Only the saga resolves the hold: ACSC settles, RJCT (or an
    outright refusal from `held`) voids. Reconciliation (P3.9) is the backstop
    for a hold whose payment never resolves.
23. **(Superseded by decision 51.)** **The pacs.008 debtor is the bank, not the customer, for now.** Payments
    cannot read the customer's name or full IBAN (ADR-007: masked only), so
    `Dbtr`/`DbtrAcct` are `RAIL_ORIGINATOR_NAME` and `RAIL_ORIGINATOR_IBAN`.
    This falls short of the wire transfer rule's originator information
    (FATF R.16) and must be fixed before anything real: the customers RPC
    sketched above, with the name and IBAN carried in memory only for the
    send. As a side effect every outbound entry lands on one rail account,
    which suits reconciliation.
24. **The answer is the state after the send, not the final outcome.** The
    call does not wait for the pacs.002; the key is completed as soon as the
    payment is past `held` and replays that answer; the outcome is read with
    `GetPayment`. Alternative: wait briefly for the callback (needs a
    cross-instance signal).
25. **Status inquiry is resubmission.** The rail has no status query; a
    `sent` payment with no final status within the lease becomes `unknown`,
    and an `unknown` one is resubmitted (same UETR, same bytes) on every
    recovery pass until the rail's pacs.002 arrives. A 202 moves it back to
    `sent`, so an endlessly dropping rail flaps `sent`/`unknown` once per
    lease (each flap is two `payment_events` rows).
26. **What a submission answer means.** 202 accepted; 409 (UETR known with
    other content) and 408/429/5xx/no answer are unknown, never a refusal;
    any other 4xx from `held` is an outright refusal and the hold is voided
    (`rail_refused`). A 4xx on a resubmission from `unknown` is not acted
    on: it is an incident, because the first submission may be at the rail.
27. **Contradicting statuses are incidents, not state.** RJCT after ACSC,
    ACSC after a void, a second different final status, or a status for a
    payment never sent are logged at error level and change nothing. There
    is no incident table yet; P3.9 or the outbox (phase 4) can give them one.
28. **No hold without an approval, in the database** (migration 00003,
    MP012), mirroring 00002's rule for internal settlement.
29. **Inbound rail messages are refused (501) until P3.6.** The rail does not
    retry callbacks, so an inbound pacs.008 delivered before P3.6 is lost
    from payments' view (it is still on the rail's camt.053).
30. **Payees are created through the store in tests only**; no payee RPC
    until P3.7.
31. **The RPC is `CreateOutboundPayment`**, the name the P3.4 contract
    announced, not the issue's CreateOutboundTransfer.

### Added decisions for review (P3.6, P3.7)

32. **Inbound is stored before anything else.** The rail settles before it
    delivers and never retries, so the durable row (with UETR unique) comes
    first and 2xx is answered only after it; every later step can be redone
    by recovery from that row. The creditor IBAN is stored app-only (masked
    for readers) so recovery can resolve it again.
33. **A returned inbound payment is not posted.** The rail books the credit
    and the return on the same position, so Mizan's settlement position ends
    where it started; posting `payment_in` and then `payment_return` would
    add two ledger entries that cancel out and, for a sanctions match, would
    touch a customer account the money never belonged to. P3.9 matches the
    two camt.053 entries to the rejected row by UETR. The alternative
    (credit settlement → suspense, then suspense → settlement on return)
    gives a ledger trail but needs the suspense code for every return.
34. **The decision is recorded before the ledger call**, once (trigger), so
    a retry after a crash posts to the same account with the same code.
35. **Unknown and closed accounts, wrong currency are returned**, with
    AC01, AC04 (AC06 when the ledger refuses a frozen account) and CURR; the customer is not asked.
36. **Potential matches wait in suspense** (`held`, `payment_suspense`).
    Release to the customer or return is compliance work, not built: it
    needs a review RPC, the release posting (same code, suspense →
    customer) and a `held -> settled` / `held -> rejected` transition.
37. **An unscreenable debtor name counts as a potential match**, so it is
    held for a person rather than credited unchecked or returned.
38. **A sanctions match is returned (RR04), as the brief asks.** UAE
    targeted financial sanctions normally require freezing the funds and
    reporting (to the Executive Office), not returning them; this should be
    confirmed with compliance before production, and the suspense path is
    the natural place for a freeze. Only the UN list is screened (no local
    list, no PEP).
39. **A payee that is a sanctions match is saved, deleted and refused
    without a reason**, in the add transaction, so compliance keeps the
    record and the audit row while the customer learns nothing (no
    tipping-off). It is never listed.
40. **Cooling-off defaults to 1h in cmd/payments and 0 in tests.** It
    applies to the first payment only by construction (it is measured from
    the payee's `created_at`). Its value is a product decision.
41. **Inbound is credited in deployment** now that customers offers
    `ResolveAccount` and the ledger has `payment_suspense`. If the suspense
    account or the sanctions list is not configured it is still only stored,
    never credited unscreened, and recovery decides it once they are. This
    supersedes decision 29: nothing is refused.
42. **The RPC is `DeletePayee`**, the name the 00001 store and the brief's
    "Remove/DeletePayee" allow; RemovePayee was not added as a second name.
43. **A pacs.004 for an outbound payment that is not settled is an
    incident** (for example `unknown` whose ACSC was lost). It is not
    queued: the rail does not redeliver it, so it is lost from payments'
    view until P3.9 finds it on the camt.053.
44. **Incidents are answered 200**: the rail does not retry, so a 5xx gains
    nothing and the incident is in the error log.
45. **A pacs.008 that is not for Mizan, or with an invalid IBAN, is answered
    400 and not stored**; if the rail settled it anyway, P3.9 finds it.
46. **A return credit the ledger refuses is an incident and is retried by
    recovery**: the money is Mizan's at the rail, so it must reach the
    customer once the account allows it.
47. **Payees use one transaction for the key, insert, screening and audit**
    (`AddPayeeOnce`), unlike payments' claim-then-finish, because there is
    no external call between them.

### Added decisions for review (issue #123)

48. **Customers translates the actor; payments never parses it** (option 1
    of #123). A dedicated `ResolveCustomerActor` RPC, not a customer id
    returned by `GetKycStatus`/`GetCustomerLimits`: those are called inside
    the saga, after the key and the payment are recorded, and need the id
    to ask about; `GetPayment` names no customer at all. The ownership
    decision has to come first so a foreign or unbound actor leaves nothing
    behind. Cost: one indexed lookup in customers per customer request
    (`ListPayments` and a non-own `GetPayment` also read the accounts, as
    before). The alternative (the identity provider switching `sub` to the
    customer id after onboarding) was rejected: it would put the bank's id in
    the provider and still leave the time before onboarding to handle.
49. **A foreign customer stays `CUSTOMER_MISMATCH`, an unbound one is
    `CUSTOMER_NOT_FOUND`.** Neither reveals anything about the named
    customer: the decision is made from the caller's own binding, before
    the named customer is looked at, so the answer is the same whether the
    named id exists or not. Reads stay `PAYMENT_NOT_FOUND`, so a payment's
    existence is not revealed either.
50. **No cache of the resolution.** The binding never changes once made, so
    a cache would be safe, but a lookup per request is cheap and keeps
    customers the single source; revisit if it shows in latency.

### Added decisions for review (issue #128)

51. **The pacs.008 debtor is the customer** (decision 23 settled): name,
    IBAN and the customer identification number (`CUST`, issued by Mizan's
    BIC), fetched from customers for each build and never stored. The
    customer reference rather than the Emirates ID or date of birth, as the
    least sensitive identifier R.16 accepts; an address would need customers
    to collect one first.
52. **Asked after the hold, before every send and resubmission,** not at
    decision time: one disclosure per message that actually leaves. The cost
    is a payment that holds funds and then voids if the customer is frozen in
    between (rare: the decision checked status moments earlier).
53. **Customers unavailable leaves the payment `held`, not voided:** nothing
    went out and the hold is kept for a retry or recovery, the same as the
    ledger being down. A refusal is final: `voided` with `originator_<cause>`.
54. **A refused originator on resubmission is an incident, not a void:** the
    first submission may already be at the rail, and only RJCT may release
    an `unknown` hold (schema rule). A person must look (a frozen customer
    with a payment possibly in flight).
55. **`RAIL_ORIGINATOR_NAME`/`RAIL_ORIGINATOR_IBAN` are removed** rather than
    kept as a fallback, so no deployment can quietly send the bank as debtor.

### Added decisions for review (P3.8 wiring, issue #32)

56. **Review is a refusal**, as the fraud note's decision 2 said: the
    payment is rejected `fraud_review` and the customer pays again once
    cleared. There is no `under_review` state, analyst RPC or release yet;
    the decision row is the case record.
57. **A payment is decided once.** The first recorded decision is read back
    by any retry or recovery, like an approval, so a decision cannot flip
    because history changed between a crash and its retry.
58. **No approval without an `allow`, in the database** (MP014), mirroring
    00002 and 00003: the rules cannot be skipped by a code path.
59. **Errors split by cause, never allow.** History or deadline failures are
    `UNAVAILABLE` and leave the payment for a retry or recovery (like any
    dependency); a context the rules refuse or a history over `MaxHistory`
    rejects `fraud_check_failed` (`INTERNAL`), since a retry would fail the
    same way.
60. **Step-up is a second request, not a resumed one.** The refused key is
    final (decision 3), so the answer travels with a new key and names the
    refused payment. The challenge is bound to that payment, its API client
    and key, amount, currency, debtor and creditor or payee; the answer is
    accepted within 10 minutes, from the same client, once (unique column).
    Alternative: a `step_up_pending` state that keeps the key open, which
    needs a state-machine change.
61. **An invalid step-up answer is a refusal of its own**
    (`FRAUD_STEP_UP_INVALID`, payment rejected), even when the rules would
    have allowed the payment without it: a wrong code is a signal, and the
    client asked for this payment to answer that step-up.
62. **The single limit is told before the rules.** A payment over the single
    limit gets `LIMIT_EXCEEDED`, not a fraud refusal; daily and monthly stay
    with the approval insert, after the rules.
63. **Tenure is the debtor account's age**, and the balance the ledger's
    available balance; one ledger read per payment. Received internal
    transfers are not activity for dormancy (the row names no creditor
    customer).
64. **Rules always on, mocked step-up opt-in.** No setting turns the rules
    off; `FRAUD_MOCK_STEP_UP` must be set for step-up to be passable at all,
    and is local-only. The compose stack is not changed here: without it,
    step-up refusals there cannot be passed, and the smoke's 100 and 250 AED
    payments are allowed.
65. **A recipient does not see the sender's side** (issue #169, item 5,
    option A). GetPayment and ListPayments, for a customer actor who did not
    make the payment (an internal transfer into one of their accounts), blank
    `customer_id`, `debtor_account_id`, `payee_id`, `ledger_hold_id`,
    `ledger_void_id` and `reject_reason`. The customer id is the sender's CUST
    reference to external banks (#162), and the reject reason can say the
    sender lacked funds. The recipient keeps id, kind, state, amount,
    currency, dates, their own `creditor_account_id`, the reference and the
    ledger transaction id. Staff and system callers, and the sender, see the
    whole payment as before. Inbound payments name the receiving customer, so
    they are unaffected; returns name the original sender, who receives them.
    Tested in `TestInternalTransfers` ("the recipient sees no sender ids").
66. **A freeze that races the send is accepted, and staff are given the
    list** (issue #169, item 2, option A). The originator read and the
    pacs.008 send are separate steps, so a suspension or freeze committing
    between them does not stop that one payment ("A suspension racing the
    send"). A cross-service lease or lock would make every payment and every
    freeze depend on the other service. The console's screening queue lists
    the customer's outbound payments from 15 minutes before the case opened
    that may have left (not `created` or `rejected`; `voided` only for an
    originator refusal) (staff API ListPayments, filtered in the console:
    `console/src/api/freeze.ts`, tested in `test/unit/freeze.test.ts` and the
    e2e test "a sanctions freeze lists ..."); staff ask the beneficiary bank
    for a return, booked as a pacs.004.
67. **A refusal is recorded before the hold is released** (chosen by the owner
    on 2026-12-22). `refused_reason` is written while the payment is still
    `held`; then the hold is released; then `voided` is recorded. From the
    first step on nobody is asked again and the database lets the payment
    only be voided (00007, MP015). The other option was to check that the hold
    is still open before every send: one more ledger call on every payment, a
    check and a send that are still two steps, and the decision to refuse
    still not on record. Tested in `refusal_integration_test.go`, by the
    store test of 00007 and by the saga model.
68. **A payment refused after a crashed send is a known risk** (accepted by the
    owner on 2026-12-22, tracked in
    [issue #219](https://github.com/HassanRazaMuhammadTufail/mizan/issues/219)).
    The process dies right after the send, so the payment is still `held`
    although the rail has it. Customers refuses the originator before recovery
    runs (a freeze, a suspension, KYC run out). Recovery records the refusal,
    releases the hold and voids the payment. The rail settles it: the bank has
    paid and the customer is never charged. The ACSC is logged as an incident,
    `acsc_after_refusal` or `acsc_after_void`. That detects the loss and does
    not prevent it; recovering the money is manual ("Recovery path" above).
    It needs both the crash, in the moment between the rail's answer and
    recording it, and a new refusal before the next attempt. Possible fix, not
    built: record "about to send" before the submission, and when a payment
    that may have been sent is refused, keep its hold and move it to `unknown`
    instead of voiding it. `TestKnownRiskRefusedAfterACrashedSend` records
    today's behaviour.
69. **A payment refused after its hold, because the payee changed, has its
    refusal recorded before the hold is released** (follows the owner's
    decision 67; applied by the same rule, not chosen separately). When the
    database refuses `created -> held` because the payee's screening changed
    after the check, `refused_reason` and the hold's id are written on the
    `created` payment first, then the hold is released, then `rejected` is
    recorded. From the first step on nobody is asked again and the database
    lets the payment only be rejected (00008, MP015), so a lost release can no
    longer let a later attempt send a payment whose hold is gone. The client's
    answer and the final state (`rejected`, `payee_not_screened`) are as
    before; the rejected payment now keeps its hold's id. The other option,
    recording `held` and the refusal together and voiding as 00007 does,
    would turn a refusal into `voided` and change what the client is told.
    Tested in `TestReleasedHoldOfAChangedPayeeIsNeverSent`, by the store test
    of 00008 and by the saga model (a payee screening step, six fixed
    sequences, and a control).
