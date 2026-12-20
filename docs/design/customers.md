# Customers service: schema and contract

**Status:** proposed, for review at the phase 2 gate · task P2.2 (#17)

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
| SubmitKyc (idempotent) | P2.5 | onboarding, prove |
| GetKycStatus | P2.5 | onboarding, console, payments, aml, prove |
| GetCustomerLimits | P2.5 | onboarding, console, payments, prove |

Unbuilt RPCs return `UNIMPLEMENTED`. The policy table is in
`internal/customers/service/authz.go`; a test fails if an RPC has no row.

Caller identities: `onboarding` (the customer-facing onboarding backend
behind Kong) and `console` (the operations console backend for staff) are
new names; `payments`, `aml` and `prove` exist. Neither new name has a
certificate in `scripts/certs.sh` yet.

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
