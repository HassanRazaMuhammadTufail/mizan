# Customers service: schema and contract

**Status:** proposed, for review at the phase 2 gate · tasks P2.2 (#17) and P2.5 (#20)

The customers service is the only place in Mizan that holds personal data
([ADR-007](../adr/007-security-baseline.md)). This note covers its first
migration (`migrations/customers/00001_customers_schema.sql`), its gRPC
contract (`proto/mizan/customers/v1/customers.proto`) and the skeleton in
`internal/customers` and `cmd/customers`. It is built so that onboarding and
KYC (P2.5), screening (P2.6), maker-checker (P2.7) and PII protection (P2.8)
can be added without reshaping it.

## Entities and states

| Table | What | Notes |
|---|---|---|
| `customers` | One row per customer | Status, tier, PII, Emirates ID envelope and blind index, screening placeholders, idempotency |
| `kyc_records` | One row per KYC submission | State machine below; at most one open (pending or verified) per customer |
| `kyc_transitions`, `customer_status_transitions` | The allowed state changes | Seeded by the migration; the app reads them, triggers enforce them |
| `tiers`, `tier_limits` | Tier codes and their limits | Configuration, seeded; money is `bigint` minor units plus ISO 4217 currency |
| `customer_accounts` | Customer to ledger account link, with the IBAN | Append-only for the app; IBAN unique and mod-97 checked in a CHECK |
| `audit_log` | Hash-chained audit log | `audit.SQL("customers")`, pasted; a test keeps it equal to the package's output |

Customer status: `pending` → `active` (KYC verified), `pending` → `closed`
(rejected or abandoned), `pending`/`active` → `suspended` (potential
sanctions match, KYC expired), `suspended` → `active` (cleared), `active` /
`suspended` → `closed`. `closed` is final.

KYC record: `pending` → `verified` | `rejected` | `expired`, and `verified` →
`expired`. `rejected` and `expired` are final: nothing about the row changes
after that (trigger, SQLSTATE MC001), and the customer submits a new record.
CHECKs tie the columns to the state: a decision time and decider exactly when
not pending, a reason code exactly when rejected, an expiry when verified. A
record can only be inserted as `pending`, even by the owner.

New customers start `pending`, tier `basic`, screening `not_screened`; the app
cannot insert another status or screening result (no column grant).

## Personal data: what, where, how

| Field | Stored as | Why |
|---|---|---|
| Emirates ID number | Envelope (AES-256-GCM, per-record data key wrapped by OpenBao `customers-pii`, bound to table, column and row id) + blind index (HMAC-SHA256 under `customers-index`) and its key version | ADR-007 names it. It is the identifier fraud needs; it is looked up by equality only, so a blind index serves |
| Full name | Plaintext | Sanctions screening (P2.6) fuzzy-matches names, and re-screens the whole base when lists change; that needs the name in every row without a decrypt per row |
| Date of birth, nationality | Plaintext | Screening tie-breakers (date of birth, nationality) and age checks |
| Mobile, email | Plaintext | Contact and one-time codes; low value without the rest |
| IBAN (`customer_accounts`) | Plaintext | Inbound payments look customers up by IBAN |

Plaintext PII is protected by: the database's own access control (no
service but customers connects to this database); column grants (the
`reader` and `auditor` roles cannot select any PII column, the IBAN, or the
envelope and index); masked API responses; and an audited, purpose-stated
RPC for the full record. Disk encryption is the platform's job and is not
claimed here.

The blind index is unique per `(key version, MAC)`: one number gives one MAC
under one key version, so that constraint refuses a duplicate at insert,
including under a race. While an index key rotation is backfilled, one
number can have MACs under two versions, so the service computes the index
under every version in use (`IndexVersionsInUse`) and checks each before
inserting. Envelope rewraps and index backfills (P2.4's rotation story) need
`UPDATE` on the three Emirates ID columns, which the app has.

CreateCustomer's idempotency hash would contain the number if it hashed the
raw request, and a plain SHA-256 of a 15-digit number with a known shape can
be brute-forced. So the hash replaces the number with its blind index MAC:
testing a guess needs OpenBao.

Masked forms (GetCustomer): name as each word's first letter plus `***`;
mobile as the first four characters and the last two; email as the first
character, `***@` and the domain; nationality as is. Date of birth and
Emirates ID are left out of the masked view entirely.

Logs never carry PII: the gRPC logging interceptor logs method, caller,
code, reason and duration only; Postgres errors are logged by SQLSTATE and
constraint, not message (messages and details can quote a row); status
messages are fixed texts; audit details hold ids and codes only. The
end-to-end test captures every log line and searches it for the test
person's data.

## Retention

Design only, nothing is deleted yet. Customer records and KYC evidence are
kept for at least five years after the relationship ends (the AML rule
ADR-007 cites). The audit log is append-only and never pruned by the app. A
later task adds erasure after retention; for the Emirates ID that means
deleting the envelope, which holds the only copy of its wrapped data key.

## Roles

Bootstrap (`deploy/postgres/init/03-customers-roles.sql`), mirroring the
ledger: `mizan_customers_owner` (owns everything, NOLOGIN),
`mizan_customers_app`, `mizan_customers_reader`, `mizan_customers_auditor`
(NOLOGIN groups), `mizan_customers_migrate` (goose's login, NOINHERIT, every
session becomes the owner) and `mizan_customers_app_login` (the local
service login, a plain member of app). The migration refuses to run as
anyone but the owner, grants `CONNECT` to the three groups, and its Down
revokes it and drops the schema.

| Role | customers | kyc_records | customer_accounts | config tables | audit_log |
|---|---|---|---|---|---|
| app | SELECT; INSERT of the fields it supplies; UPDATE of status, tier, screening and the Emirates ID columns only | SELECT; INSERT; UPDATE of state, decision and expiry only | SELECT, INSERT | SELECT | SELECT; rows only through `audit()` |
| reader | non-PII columns only | SELECT | non-PII columns only | SELECT | none |
| auditor | as reader | as reader | as reader | as reader | SELECT, `verify_audit()` |

Nobody but the owner deletes anything. Rows record the calling service from
`mizan.service` (set by `db.WithIdentity`), never from the request.

## Contract

`mizan.customers.v1.CustomerService`, the ledger's conventions: one RPC per
intent, idempotency key on writes, identity from the certificate and
`x-mizan-actor`, errors as `google.rpc.ErrorInfo` with domain
`customers.mizan` and an `ErrorReason` name.

| RPC | Built | Callers |
|---|---|---|
| CreateCustomer (idempotent) | yes | onboarding, prove |
| GetCustomer (masked) | yes | onboarding, console, prove |
| RevealCustomerPii (full, audited, with a purpose and case ref) | P2.8 | console, prove |
| SubmitKyc (idempotent) | yes (P2.5) | onboarding, prove |
| GetKycStatus | yes (P2.5) | onboarding, console, payments, aml, prove |
| GetCustomerLimits | yes (P2.5) | onboarding, console, payments, prove |

Unbuilt RPCs (RevealCustomerPii) return `UNIMPLEMENTED`. The policy table is in
`internal/customers/service/authz.go`; a test fails if an RPC has no row.

Caller identities: `onboarding` (the customer-facing onboarding backend
behind Kong) and `console` (the operations console backend for staff) are
new names; `payments`, `aml` and `prove` exist. Neither new name has a
certificate in `scripts/certs.sh` yet.

## Onboarding and KYC (P2.5)

`SubmitKyc` records a pending KYC record, runs the ID check, decides the
record and, on verification, opens the customer's account, all in one call.
The second migration (`00002_account_numbers.sql`) adds the sequence IBAN
account numbers come from and a unique index so a customer has one account
per currency and product.

**The ID check is a mock.** `service.IDVerifier` is the interface;
`MockIDVerifier` is its only implementation and looks at no document and
calls nothing. It rejects a customer the test lists (with a reason code) and
a document whose expiry date has passed (`document_expired`), and verifies
everything else. cmd/customers logs a warning at start-up saying so. A real
integration (UAE Pass, ICP) would replace it behind the same interface.

### States and what each allows

| KYC state | Customer | Tier | May |
|---|---|---|---|
| none / pending | pending | basic | hold no account, no payments |
| verified | active | standard | hold the AED current account, pay within standard limits |
| rejected (final) | stays pending | basic | submit again (a new record) |
| expired (final) | suspended | unchanged | see below; submit again to renew |

Allowed KYC moves are the table seeded in migration 00001 and enforced by
trigger (MC001): pending to verified, rejected or expired; verified to
expired. Nothing leaves rejected or expired. The service never issues
another move; the test drives every pair against the database.

**What an expired customer may do.** The customer is suspended, their ledger
account and IBAN stay, and money may still arrive. Everything else is for the
callers: payments must refuse new outbound payments when
`GetKycStatus.customer_status` is not ACTIVE (enforced in P3, not here), and
the ledger lets customers lift a `kyc_expired` debit block on renewal
(migration ledger 00001). Renewal is a new SubmitKyc: a verified record
reactivates a suspended customer, unless the customer is suspended by a
screening result (`potential_match` or `confirmed_match`), which only
P2.6/P2.7 clear.

Expiry is `ExpireKyc` (service method, run every `MAINTENANCE_INTERVAL` by
`RunMaintenance`): verified records whose `expires_at` (end of the document's
expiry date, Asia/Dubai) has passed become expired and an active customer is
suspended, one transaction per record, with audit rows. Safe from several
workers (row lock) and to repeat.

### Verification, step by step, and what a crash leaves

1. `InsertKyc`: pending record plus `kyc.submitted` audit row, one
   transaction. Idempotent per (calling service, key); the request hash
   (customer, method, document date) tells a replay from key reuse.
2. The mock verifier runs (outside any transaction; it must be idempotent).
3. `Decide`: locks the record, sets verified or rejected, and for verified
   activates the customer and raises tier basic to standard, with audit rows
   (`kyc.verified`, `customer.activated`), one transaction. This is the
   durable intent to open an account: an active customer with verified KYC
   and no link.
4. Ledger `OpenAccount` with code `cust:<customer id>:AED`. The ledger is
   idempotent by code and attributes, so the code is the idempotency key.
5. `NextAccountNumber` (sequence), build the IBAN with
   `iban.New("AE", MizanBankCode, 16 digits)`, `LinkAccount` writes the
   link and `customer.account_opened` audit row; a unique index makes a
   repeat a no-op.

| Crash or failure after | Left behind | Recovery |
|---|---|---|
| 1 | pending record | retry with the same key resumes at 2 |
| 2 (verifier unavailable) | pending record | `ID_VERIFIER_UNAVAILABLE`; retry |
| 3 | verified, active, no ledger account | retry, or the reconciler `CompleteAccountOpenings`, resumes at 4 |
| 4 (ledger down) | same | `LEDGER_UNAVAILABLE`; retry or reconciler |
| 4, before the reply | ledger account exists, no link | the retry's `OpenAccount` returns the same account, then links it |
| 5, sequence value taken, link not written | a gap in account numbers | harmless; the next attempt takes a new number |

Never two accounts: the ledger's code is unique and derived from the
customer, and the link is unique per customer, currency and product. Never
two IBANs for one ledger account, for the same reason. The reconciler lists
active customers with a verified record and no link; both it and SubmitKyc
retries run the same `ensureAccount`, so they can overlap safely. Tests
inject a failure after the real ledger call and recover by retry and by the
reconciler, with the real ledger in process.

Audit rows hold ids and codes only (record id, tier, reason code, ledger
account id); the IBAN is not logged or audited, and responses carry it
masked. The service speaks to the ledger as `customers` (its mTLS
certificate, `LEDGER_ADDR`, `LEDGER_SERVER_NAME`) with actor
`system:kyc-onboarding`; the decision and expiry run as `system:kyc-verifier`
and `system:kyc-expiry`, recorded under the service's own name.

### Added decisions for review

13. **Tier on verification is `standard`;** premium is never automatic.
14. **One AED `current` account per customer** at verification; other
    currencies and products come with the product engine.
15. **Expired KYC suspends the customer** (allowed by the status table);
    blocking payments is the callers' job, and the ledger block is requested
    through RequestAccountChange later (not built here).
16. **The IBAN comes from a database sequence** (starting at 10^9, padded to
    16 digits), so uniqueness needs no lookup. Sequential numbers are
    guessable; if that matters, a keyed permutation can replace it without
    schema change.
17. **Every SubmitKyc runs the check inline** and returns the decided
    record; a real asynchronous provider would leave the record pending and
    call back, which needs a decision-recording RPC not in this version.

## Decisions for review

1. **Only the Emirates ID number is encrypted.** Name, date of birth,
   nationality, mobile and email are plaintext behind column grants, masking
   and audited reads, because screening needs names across the whole base.
   Alternative: encrypt mobile, email and date of birth too (one OpenBao
   call each per read), leaving the name plaintext for screening.
2. **No stored masked Emirates ID.** Nothing like the last four digits is
   kept, so the masked view shows no ID at all and staff must use the
   audited RevealCustomerPii. Storing the last digits would also shrink a
   brute-force search of the blind index.
3. **Masked reads are not audited; full reads are.** GetCustomer returns
   only masked data and writes no audit row (each audit row takes the chain
   lock). RevealCustomerPii audits every call. P2.8 may decide masked reads
   by staff should be audited too.
4. **Blind index uniqueness per `(version, MAC)`**, plus an application
   check across every version in use during an index key rotation.
5. **Idempotency columns on the row** (`create_*`, `submit_*`), like the
   ledger's transactions, rather than a separate idempotency table.
6. **Tier limits per tier only.** Per-customer overrides (P2.7 "change a
   limit") are left to P2.7, which adds them with the maker-checker table.
   Every tier has every limit kind in AED; the amounts are illustrative.
7. **Maker-checker table left to P2.7**, which owns its design.
8. **New caller names `onboarding` and `console`.** Certificates and compose
   services for them are needed before anything but tests can call the
   service.
9. **DUPLICATE_EMIRATES_ID is an explicit error.** It tells the caller a
   number is registered, which is an enumeration oracle; acceptable because
   only `onboarding` and `prove` may call CreateCustomer. The alternative is
   a generic refusal and a back-office case.
10. **Minimum age 18** at creation, checked in the service, not the schema
    (a CHECK against the current date would not be immutable).
11. **The IBAN's check digits are verified in the database** as well as in
    `internal/iban`, so a bad IBAN cannot be linked even by a bug.
12. **The migration's audit block is a pasted copy** of
    `audit.SQL("customers")`, with a test that fails on any difference, so
    goose needs no Go migration and a change to the audit package forces a
    new migration rather than silently diverging.
