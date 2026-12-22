# Customers service: schema and contract

**Status:** proposed, for review at the phase 2 gate · tasks P2.2 (#17), P2.5 (#20), P2.6, P2.7 (#22), P2.8 (#23) and issue #123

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
| `screening_results` | One row per screening of a customer (P2.6) | Append-only, even for the owner; ids, bands, scores and list digests, never a name |
| `screening_cases`, `screening_case_transitions` | A sanctions candidate a person decides (P2.6) | At most one live per customer; maker-checker enforced by CHECK as well as the ledger |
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
envelope and index); masked API responses; an audited, purpose-stated
RPC for the full record; and an audited, payments-only RPC for the name and
IBAN a payment message must carry (GetPaymentOriginator, below).
ResolveAccount goes the other way: payments hands in an IBAN and gets ids and
the masked IBAN back ("Account by IBAN", below). Disk encryption is the platform's job and is not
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

See "Data retention" under PII protection (P2.8) below: what is kept, for how
long, what is anonymised at closure and how erasure after retention would
work.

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
| RevealCustomerPii (full, audited, capped, with a purpose and case ref) | yes (P2.8) | console, a person only |
| SubmitKyc (idempotent) | yes (P2.5) | onboarding, prove |
| GetKycStatus | yes (P2.5) | onboarding, console, payments, aml, prove |
| GetCustomerLimits | yes (P2.5) | onboarding, console, payments, prove |
| ListScreeningCases | yes (P2.6) | console |
| ResolveScreeningMatch (confirm or dismiss) | yes (P2.6) | console, a person only |
| ApproveScreeningDismissal | yes (P2.6) | console, a person only |
| RequestCustomerChange (idempotent) | yes (P2.7) | console, a person only |
| ApproveCustomerChange, RejectCustomerChange | yes (P2.7) | console, a person only |
| ListCustomerChanges | yes (P2.7) | console |
| ResolveCustomerActor (the caller's own customer actor to its customer id) | yes (#123) | payments, onboarding, prove |
| GetPaymentOriginator (one payment's originator: name, full IBAN, customer reference; audited) | yes (#128) | payments |
| ResolveAccount (the account, customer and status behind a Mizan IBAN; audited) | yes (P3.6) | payments, no customer actor |

Every RPC is built. The three screening RPCs are the console's alone, not even `prove`'s: they are staff decisions, and a decision needs a person (`x-mizan-actor: user:<id>`), which a job's `system:` actor is refused. The policy table is in
`internal/customers/service/authz.go`; a test fails if an RPC has no row.

Caller identities: `onboarding` (the customer-facing onboarding backend
behind Kong) and `console` (the operations console backend for staff) are
names added with this service; `payments`, `aml` and `prove` existed. All of
them have certificates from `scripts/certs.sh`.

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

The reads that gate money movement do not wait for the job. `GetKycStatus`
answers a verified record whose `expires_at` has passed as
`KYC_STATE_EXPIRED` (in `state` and in `latest`), and `GetPaymentOriginator`
refuses it (`kyc_not_verified`); both use `store.KycLapsed`, so they agree to
the second. The stored record stays `verified`, and the customer `active`,
until the job's next pass (`MAINTENANCE_INTERVAL`, 30 s by default); in that
window a renewal is refused, because the stored record is still the open one
(`kyc_one_open_per_customer`).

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


## Sanctions and PEP screening (P2.6)

The matching engine is `internal/screening` (UN-structure XML list, PEP CSV,
per-token Jaro-Winkler scoring, bands `clear` / `potential` / `strong`; a
date of birth or nationality adjusts a score but never creates a match; Arabic
script is not supported). This section is the wiring. The third migration
(`00003_screening.sql`) adds the tables, `customers.enhanced_due_diligence`, and
one allowed status change (`suspended` to `pending`).

### When a customer is screened

At **`CreateCustomer`**, in the same call, right after the insert: name, date
of birth and nationality go to the engine, the result is stored, and the
response already shows the outcome. Why there and not at `SubmitKyc`: it is the
first moment all three inputs exist, a sanctioned person should never reach the
KYC step or hold a record that looks routine, and `pending` to `suspended` is
already an allowed status change. Two steps (the insert, then the screening)
are two transactions, so a crash between them leaves an unscreened customer.
Three things close that: the retry with the same idempotency key screens it
(the replay path), `SubmitKyc` screens a customer who is still `not_screened`
before it opens a KYC record, and `ScreenUnscreened` (maintenance) sweeps them.

A name in Arabic script is refused at creation (`INVALID_ARGUMENT`,
`full_name`): the engine will not transliterate, and a customer who cannot be
screened must not be created. The Emirates ID carries a Latin rendering.

The nationality passed is the customer's ISO code (`AE`), and the real UN list
spells nationalities as country names, so against real data nationality will
read as a mismatch and nudge a score down by 0.04 (it can never create or
remove a match alone). A code-to-name table is the fix; see decision 26.

### Lists: loading, version, reload

`service.Lists` loads both files at start; if either cannot be loaded the
service does not start (a bank must not run unscreened). Paths come from
`SCREENING_UN_LIST_FILE` and `SCREENING_PEP_LIST_FILE`. They are re-read on
`SIGHUP` and every `SCREENING_RELOAD_INTERVAL` (default 15m, `0` for SIGHUP
only). A failed reload (a half-written file) keeps the lists in use and logs
the error; an unchanged file changes nothing. The **list version** is
`un-<12 hex>.pep-<12 hex>`, the first bytes of the SHA-256 of each file as
loaded, so it changes exactly when a file's bytes do. Each result stores the
version and both full digests; the customer row carries the version of the
latest screening. `SCREENING_RESCREEN_ON_CHANGE=true` runs `RescreenAll` after
a reload that changed the version; the scheduled re-screening job proper stays
"Later".

### What the result records, and what it never does

`screening_results`: customer, trigger (`onboarding` or `rescreen`), time, list
version and digests, and for sanctions and for PEPs separately the best
candidate's band, score (basis points), list entry id and, for sanctions, three
coarse signals (primary or alias name, date of birth exact/year/mismatch,
nationality match/mismatch). **Never** a name, a normalised token, or the
engine's `Explanation`. Nothing in logs, errors or the audit log carries a
customer's name or a listed name either: audit details are ids, band, score
basis points, list version and entry id. The end-to-end test searches the
service logs, the audit log, the result and case rows for every test name.

### Outcomes

| Sanctions band | Customer | Case | Ledger |
|---|---|---|---|
| clear | unchanged; screening status `clear` | none | none |
| potential | `pending` or `active` becomes `suspended`; screening status `potential_match` | opened (`open`) | account (if any) debit-blocked, reason `sanctions` |
| strong | the same as potential. **A score alone never confirms.** | opened, band `strong` | the same |

A customer already under a live case is recorded but not flagged again. A
customer suspended for another reason (KYC expiry) stays suspended and gets the
case. Closed customers are skipped.

**PEP hit** (potential or strong against the PEP list): `enhanced_due_diligence`
is set; nothing is suspended, frozen or blocked, no case opens. Staff see the
flag; onboarding continues. Only an approved `edd_clear` change request
(P2.7) clears it.

A customer suspended by screening is **not reactivated by KYC**: `Decide` already
refused it (decision 18), and `ensureAccount` opens nothing for a customer who
is not active, so no account is opened either.

### Who sees what (tipping off)

`GetCustomer` and the `CreateCustomer` response show `screening_status` and
`enhanced_due_diligence` to `console` and `prove` only; every other caller gets
`SCREENING_STATUS_UNSPECIFIED` and false. `status` is shown to all (a customer
who is `SUSPENDED` is told it is under review, not why). A staff case list
carries band, score and entry id but no name; the person reviewing uses the
audited `RevealCustomerPii` (purpose `SANCTIONS_REVIEW`, P2.8).

### Staff decisions and the ledger's maker-checker

The ledger applies a change that only makes an account more restrictive at once
(active to debit-blocked to frozen) and holds every lift for a second person
(`ApproveAccountChange`, who must differ from the requester and not be a
`system:` actor). Screening follows that:

```
open --confirm--------------------------------------> confirmed (frozen)
open --dismiss, no account--------------------------> dismissed (customer restored)
open --dismiss, account---> dismissal_requested --approve (2nd person)--> dismissed
dismissal_requested --confirm (2nd person disagrees)--> confirmed
```

* **Confirm** (`ResolveScreeningMatch`, a console person): the case becomes
  `confirmed`, the customer's screening status `confirmed_match` (they are
  already `suspended`: that is the "frozen" customer state), and every ledger
  account is **frozen** with reason `sanctions`. A freeze needs no second
  person, so a confirmed match is stopped without delay. Lifting a confirmed
  freeze is a P2.7 change request (`freeze_lift`, see below).
  A payment whose originator was read just before the suspension can still
  be sent (payments.md, "A suspension racing the send", decision 66); the
  console's "Payments to check" lists those for staff.
* **Dismiss** (`ResolveScreeningMatch`): with no ledger account, one person's
  decision restores the customer at once. With an account the decision commits
  as `dismissal_requested` and customers asks the ledger to lift the block as
  that person; the ledger holds the request. A **different** console person
  calls `ApproveScreeningDismissal`, which approves it in the ledger and restores
  the customer. The same person is refused by customers (`SAME_MAKER_AND_CHECKER`),
  by a CHECK on the case row, and by the ledger itself; a `system:` actor is
  refused by all. The P2.7 maker-checker UI is what a human uses to do this;
  this is the contract it calls.
* **Restore** goes to the status the customer had before the case, adjusted
  for what happened since: a previously active customer is active again only
  if their KYC is still verified (otherwise they stay suspended and renewing
  KYC activates them, since screening is now clear); a previously pending
  customer becomes active if KYC verified meanwhile (the account-opening
  reconciler then opens their account) and pending again otherwise.

### Crashes and the ledger being down

Every decision commits in the customers database first and the ledger step
follows; each ledger step is idempotent, and `ledger_synced_at` on the case says
whether the accounts reflect it. A ledger failure returns `LEDGER_UNAVAILABLE`
("the decision is recorded, repeat the request"); repeating finishes the step,
and the maintenance pass `SyncScreeningLedger` finishes any case left unsynced
(an open case's block, a confirmed case's freeze). A dismissal whose ledger
request was never made is finished by the first person repeating it; the
approver gets `SCREENING_CASE_STATE_NOT_ALLOWED` until then. The tests inject a
ledger that is down for one account during a re-screen and finish it with the
sweep.

### Re-screening

`Service.RescreenAll` screens every customer who is not closed against the lists
now in use, a page at a time in id order, with trigger `rescreen`, and returns
counts. A customer newly matched is suspended and their account debit-blocked
exactly as at onboarding; one under a live case is only recorded. It is a
function, not a scheduler: run it after a list change (optionally via
`SCREENING_RESCREEN_ON_CHANGE`) or from a job. The test lists three clean,
verified, funded customers on a changed list, re-screens, sees all three
suspended with their accounts blocked in the ledger and a payment refused, and
sees a second pass open nothing.

### Added decisions for review

18. **A customer suspended by screening is not reactivated by KYC.**
    Verification of a suspended customer with an open or confirmed case leaves
    them suspended and opens no account.
19. **Screening at `CreateCustomer`,** not `SubmitKyc`; unscreened customers are
    healed by replay, by `SubmitKyc` and by a sweep.
20. **"Frozen" is `suspended` plus screening status `confirmed_match` plus a
    frozen ledger account,** not a new customer status. A fifth enum value would
    need `ALTER TYPE ... ADD VALUE`, which cannot be used in the transaction that
    adds it; the two columns say the same, and everything that gates on
    `customer_status == ACTIVE` already refuses it.
21. **A strong match is not a confirmation.** Only a person confirms; a strong
    band is shown on the case so staff can order their queue.
22. **One person may dismiss a case when the customer has no ledger account;
    two are needed when there is one,** because the ledger's rule makes the lift
    a maker-checker change and a customer with no money has nothing to protect.
    The alternative is two people always (a stricter reading of P2.7's rule).
23. **Dismissals are not remembered.** A re-screen opens a new case for a
    customer whose earlier case for the same listed entry was dismissed, because
    the list entry may have changed. Real use needs a "reviewed, same entry"
    suppression with a re-review interval; not built.
24. **Nothing clears enhanced due diligence** in this version; setting it is
    automatic, clearing it is a P2.7 staff change.
25. **Only `console`** may list or decide cases, and only as `user:<id>`. `prove`
    is not allowed, so the proof harness cannot freeze or unfreeze a customer.
26. **Nationality is the ISO code**, so against real UN data it always reads
    as a mismatch (a small negative nudge). A code-to-country-name table before
    go-live fixes this; until then it costs a few hundredths of score, never a
    match.
27. **One ledger account per customer is assumed for dismissal:** the case
    records one ledger change id. Block and freeze handle any number of accounts;
    a dismissal with two restricted accounts is refused (internal error) until the
    case records a change per account.
28. **Result rows are written for every screening, clear ones too,** so a re-screen
    of N customers writes N rows. They are small, append-only and the proof that a
    customer was covered by a list version; archiving is a retention question.

## Maker-checker change requests (P2.7)

The fourth migration (`00004_change_requests.sql`) adds `change_requests`,
`customer_limit_overrides`, a `lift_request_id` on screening cases, one more
case transition (`confirmed` to `dismissed`, only through an approved lift)
and guards on the customer columns a staff change touches.

### The flow

```
RequestCustomerChange (maker, console, user:A)  -> pending (expires_at = now + CHANGE_REQUEST_TTL, default 24h)
ApproveCustomerChange (checker, console, user:B != A, before expiry) -> approved, applied in the same transaction
RejectCustomerChange  (checker, user:B != A, with a reason code)    -> rejected, nothing applied
expiry (maintenance pass, or a late approve/reject)                -> expired, nothing applied
```

All three final states are final, in the service and by trigger (MC005).
Approving an approved request, or rejecting a rejected one, returns it and
does nothing else (one audit row, one effect). One request per customer and
kind (and per limit for overrides) may be pending (`CHANGE_ALREADY_PENDING`).
`RequestCustomerChange` is idempotent per (calling service, key); a replay by
another person or with other content is `IDEMPOTENCY_KEY_REUSED`.

### Change kinds

| Kind | Request | On approval | Preconditions |
|---|---|---|---|
| `limit_override` | limit kind, currency, amount or remove | row in `customer_limit_overrides` set or deleted | a tier has that limit in that currency; customer not closed |
| `tier_change` | new tier | `customers.tier` | customer active; a different tier |
| `freeze_lift` | (the customer's confirmed case) | case dismissed, customer restored, ledger account active | a confirmed case whose freeze is in the ledger |
| `edd_clear` | nothing | `enhanced_due_diligence = false` | flag set |
| `contact_change` | new mobile, email or both | `customers.mobile`, `email` | customer not closed |

`GetCustomerLimits` returns each limit's effective amount in `amount_minor`
(the override if one exists, else the tier's), with two additive fields:
`overridden` and `tier_amount_minor`. Payments keeps reading `amount_minor`.
An override survives a tier change and replaces whatever the new tier says
until a request removes it.

### Enforced in the service and in the database

| Rule | Service | Database |
|---|---|---|
| Only console | policy table (`authz.go`) | not enforced (service names are policy) |
| Only a person | `person()` refuses `system:` | maker: `requested_by` set by trigger from `mizan.actor`, CHECK `user:`; checker: `approve_change()` refuses a non-`user:` actor, CHECK on `decided_by` |
| Maker is not checker | `SAME_MAKER_AND_CHECKER` before anything | CHECK `change_checker_is_second_person`; the update trigger also requires the recorded decider to be the current `mizan.actor` |
| Approval applies the change | store calls `customers.approve_change()` | approval only inside that SECURITY DEFINER function (trigger refuses `state = 'approved'` from anyone else); overrides, contact details, clearing EDD and any tier change other than basic to standard are written only by it (no app grant, or a trigger that refuses the app role) |
| Expiry | late approve/reject refused and the request expired; `ExpireChangeRequests` each maintenance pass | approve and reject refused after `expires_at` (MC006); expire refused before it; TTL at most 30 days (CHECK) |
| Freeze lift only by approval | dismissing a confirmed case refused | `screening_cases_lift_guard`: confirmed to dismissed only with an approved lift naming the case, its maker as decider and checker as approver |

### Freeze lift and the ledger's maker-checker

The ledger holds every lift for a second person who is not the requester and
not a `system:` actor. Customers lines the two approvals up so the same two
people satisfy both:

1. Maker A: `RequestCustomerChange(freeze_lift)`. The request commits first,
   then customers calls the ledger's `RequestAccountChange(ACTIVE)` **as A**
   and records its id (`change.ledger_requested`). If the ledger is down the
   request stands and A repeats it (same key) to make the ledger request; only
   A's replay makes it, so the ledger's requester is always the maker.
2. Checker B: `ApproveCustomerChange`. Customers checks B is not A and the
   request is live, then calls the ledger's `ApproveAccountChange` **as B**
   (the ledger checks again for itself), then in one transaction approves the
   request, closes the case (decided by A, approved by B, `lift_request_id`)
   and restores the customer with the same rules as a dismissal.
3. A crash between the ledger approval and step 2's commit leaves the account
   active and the request pending; repeating the approval sees the account
   active and finishes. If it expires or is rejected instead, the case is
   marked unsynced and the freeze is asserted again at once (and by the
   screening sweep if that fails): a lift that did not happen never leaves an
   account active. The test approves the ledger request behind customers'
   back, rejects in customers, and sees the account frozen again.

### Relation to the P2.6 dismissal flow

Dismissing a potential match (`ResolveScreeningMatch` +
`ApproveScreeningDismissal`) stays as built: it is a decision on an open case
with its own states, contract and one-person rule when there is no account
(decision 22), and P2.6 is merged. It is reconciled rather than duplicated:
both use the same identity rules (console, `user:` only), the same error
reason (`SAME_MAKER_AND_CHECKER`), the same ledger pattern (request as the
maker, approve as the checker), the same `restore()` and the same audit
vocabulary. What the dismissal lacks is expiry and rejection; moving it onto
`change_requests` is decision 33.

### Audit and logs

Rows: `change.requested`, `change.ledger_requested`, `change.approved`,
`change.rejected`, `change.expired`, and per kind `customer.limit_overridden`
(kind, currency, amount, previous amount), `customer.tier_changed` (from, to),
`customer.edd_cleared`, `customer.contact_changed` (**field names only**),
`screening.freeze_lifted` (case, list entry, list version), plus the existing
`screening.dismissed` and `customer.restored`. Logs carry change id, customer
id, kind and field names. New contact values live only in the request row,
which reporting and audit roles cannot select (nor the request hash, which
covers them); responses show them masked. The tests search the audit log and
logs for the new and old contact details and every test name.

### Added decisions for review

29. **One general mechanism, typed columns per kind,** rather than a JSON
    payload: CHECKs can say what each kind carries, and the personal-data
    columns can be hidden from reporting by column grants.
30. **Approval applies the change inside one database function** run as the
    owner, so neither the maker nor a bug in the app can write an override,
    contact details or a cleared EDD flag without an approved request by
    someone else. Tier and EDD keep their app grants for the automatic flows
    (KYC raises basic to standard; a PEP hit sets the flag); a trigger refuses
    anything else from the app role. A superuser is not stopped by it (it could
    disable the trigger anyway).
31. **Expiry is 24 hours by default** (`CHANGE_REQUEST_TTL`, 1m to 720h).
    An expired request is final; the maker makes a new one.
32. **The maker cannot reject their own request** (CHECK applies to both
    decisions); they let it lapse. A "withdrawn" state could be added.
33. **The P2.6 dismissal is not moved onto change requests** (see above).
    Moving it would give dismissals expiry and rejection; it changes a merged
    contract, so it is left for review.
34. **A freeze lift always needs two people,** even with no ledger account,
    unlike a dismissal (decision 22): a confirmed match is a stronger finding.
35. **No roles.** The actor is `user:<id>` with no attribute, so any two
    console people can make and check any kind; compliance-only freeze lifts
    and EDD clears need a role claim in the actor token (gap, recorded here).
36. **The ledger has no way to cancel or expire a change request.** A
    rejected or expired lift leaves the ledger's request waiting; someone
    approving it directly in the ledger would unfreeze the account until the
    next re-assertion (customers re-freezes on reject and expiry, but not on
    a later direct approval). The ledger should gain cancel/expiry.
37. **Limit overrides have no cap** beyond being non-negative; a policy
    ceiling (for example a multiple of the premium tier) is for review.
38. **Clearing EDD on someone still on the PEP list is undone by the next
    re-screen** (it sets the flag again), consistent with decision 23.
39. **Contact details keep no history** beyond the request rows, which hold
    the new values (personal data) for as long as the customer record. The
    old values are overwritten.
40. **A pending request is shown with its stored state** until the sweep
    (every maintenance interval) or a late decision marks it expired; the
    database refuses to act on it either way.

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
   limit") are left to P2.7, which adds them with the maker-checker table
   (built: see "Maker-checker change requests").
   Every tier has every limit kind in AED; the amounts are illustrative.
7. **Maker-checker table left to P2.7**, which owns its design.
8. **New caller names `onboarding` and `console`.** Certificates and compose
   services for them are needed before anything but tests can call the
   service.
9. **DUPLICATE_EMIRATES_ID is an explicit error.** It tells the caller a
   number is registered, which is an enumeration oracle; acceptable because
   only `onboarding` and `prove` may call CreateCustomer. The alternative is
   a generic refusal and a back-office case. For customer actors this is
   superseded by decision 55.
10. **Minimum age 18** at creation, checked in the service, not the schema
    (a CHECK against the current date would not be immutable).
11. **The IBAN's check digits are verified in the database** as well as in
    `internal/iban`, so a bad IBAN cannot be linked even by a bug.
12. **The migration's audit block is a pasted copy** of
    `audit.SQL("customers")`, with a test that fails on any difference, so
    goose needs no Go migration and a change to the audit package forces a
    new migration rather than silently diverging.

## Customer actors (issue #123)

Kong forwards a customer's calls to customers as the `onboarding` service with
`x-mizan-actor: customer:<sub>`, where `sub` is the subject of the customer's
token (P6.1, `docs/runbooks/edge.md`). Kong cannot see the protobuf body, so
before this change an authenticated customer could name any customer id in
GetCustomer, GetKycStatus, GetCustomerLimits or SubmitKyc. Customers now
enforces it, as payments does.

**The binding.** The customer identity provider's subject exists before the
customer record does (the person signs in, then onboards), so it cannot be the
customer id. It is stored instead: migration `00005_identity_and_pii.sql` adds
`customers.identity_subject`, unique, set once at insert (a trigger refuses any
change, even by the owner or a superuser), not selectable by the reporting and
audit roles.

| Call by `customer:<sub>` | What happens |
|---|---|
| CreateCustomer, `sub` not bound | the customer is created bound to `sub` |
| CreateCustomer, `sub` already bound | `ALREADY_EXISTS` `CUSTOMER_ALREADY_ONBOARDED` (one customer per subject; also under a race, by the unique constraint) |
| CreateCustomer, number already registered | `FAILED_PRECONDITION` `CANNOT_ONBOARD`, which does not say why; the cause is logged for staff without the number (decision 55) |
| CreateCustomer replay (same key, same request) | the bound customer, `replayed`; a key whose customer is not bound to `sub` is `IDEMPOTENCY_KEY_REUSED`, and nothing about that customer is returned |
| GetCustomer, SubmitKyc, GetKycStatus, GetCustomerLimits | `sub` is resolved to its customer id first (`CustomerIDBySubject`, which reads only that id); a request naming any other id, and an actor whose `sub` is bound to nothing, get `NOT_FOUND` `CUSTOMER_NOT_FOUND` before the named record is read. SubmitKyc checks before its idempotency lookup, so a replayed key cannot reach another customer's record either |
| ResolveCustomerActor | the customer id bound to `sub`; `NOT_FOUND` `CUSTOMER_NOT_FOUND` if none. The request is empty: only the caller's own actor is resolved |
| RevealCustomerPii, the screening and change RPCs, the list RPCs | `PERMISSION_DENIED` `RPC_NOT_ALLOWED` whatever service relays it (they need `user:`) |

Staff (`user:`) and job (`system:`) actors of the other services are not
scoped by customer: the policy table and `person()` govern them, unchanged.
ResolveCustomerActor refuses them (`INVALID_ARGUMENT`): they have no customer.

**Onboarding must carry a customer actor (issue #169).** The `onboarding`
service only ever speaks for the signed-in customer (Kong always sets
`customer:<sub>`), so every RPC it may call (CreateCustomer, GetCustomer,
SubmitKyc, GetKycStatus, GetCustomerLimits, ResolveCustomerActor) refuses any
other actor from it, `user:` or `system:`, with `PERMISSION_DENIED`
`RPC_NOT_ALLOWED` before anything is read or written, as payments' `actFor`
does for `api`. Without it a `user:` actor relayed by onboarding would skip
the ownership check. A missing or malformed actor is still refused earlier,
`UNAUTHENTICATED` `IDENTITY_MISSING`. The check is by service, so prove and
the staff services keep their behaviour.

**The customer token is checked here too (phase 10, defence in depth).**
Until this change customers took `customer:<sub>` on trust from any
certificate the policy allowed: Kong's `onboarding`, `payments`, `prove`.
Now `CertIdentity` (production identity) accepts a `customer:<sub>` actor,
from whatever certificate, only with the customer's token in
`authorization` whose subject is `sub`, verified here against the same
pinned RS256 key Kong holds (`internal/platform/usertoken`: alg RS256 only,
iss, aud (required; Kong cannot check it), exp/iat/nbf with 30 s leeway, at
most 15 minutes' life, the subject pattern). Kong forwards the token it
checked; payments forwards the token of the customer request it serves.
Every call from the `onboarding` certificate must be such a customer actor.
A missing, repeated, forged, expired, wrong-issuer or wrong-audience token,
or an actor the token does not name (including a `user:` or `system:` actor
from onboarding), is `UNAUTHENTICATED` `IDENTITY_MISSING` before the
handler reads anything; the message names the reason in a word or two
(`expired`, `audience`...), never a claim value. So the issue #169 refusal
above is now a second line: a non-customer actor from onboarding fails the
token check first.

Staff (`user:`) and job (`system:`) actors of the other services need no
token and are unchanged. Under mutual TLS the service does not start
without `CUSTOMER_TOKEN_ISSUER`, `CUSTOMER_TOKEN_AUDIENCE` and
`CUSTOMER_TOKEN_KEY_FILE` (fail closed; `CertIdentity{}` with no verifier
refuses every customer actor). `GRPC_INSECURE_FOR_TESTS` keeps header
identities and checks no token, as before (`MetadataIdentity` applies the
same rule only when a test gives it a verifier). See
`docs/runbooks/edge.md`, "The customer token, checked twice".

**Other services translate through customers.** Customers is the only
service that knows which customer a subject belongs to. Any other service
that receives `customer:<sub>` (payments today, through Kong as `api`) asks
ResolveCustomerActor and does its own ownership checks with the id it gets
back; none reads the actor as a customer id (decision 51, payments.md
"Customer actors").

**NOT_FOUND, not PERMISSION_DENIED.** Another customer's id and an id nobody
has get the same code, reason, message and details from the same work (one
indexed lookup of the actor's own id), so a customer cannot learn whether an
id exists. Ids are UUIDv7, partly guessable from their timestamp, so an
existence oracle would matter; payments answers foreign reads the same way.
The refusal carries no data from the other record (tested: no id, name,
contact, Emirates ID or date of birth of the other customer in the status or
its details).

Tests (`pii_integration_test.go`, real ledger in process): every customer-named
RPC for the actor's own record, another customer's and an unknown id; an actor
with no customer; staff and job actors unchanged; the CreateCustomer binding,
replay, second onboarding, cross-subject replay and a four-way race; every
staff RPC refused to a customer actor; the subject immutable in the database.
Disabling the check makes the test fail (checked by hand).

## PII protection (P2.8)

### RevealCustomerPii

The only way the full record leaves the service. Console only (the policy no
longer lets `prove` call it), a person only (`user:<id>`; `system:` and
`customer:` are refused), with a `purpose` (enum) and a `case_ref` (the ticket
or case, 1 to 64 of `A-Za-z0-9_.:-`; free text is refused so the audit row
cannot carry personal data). In one transaction, under the audit chain lock:
count the person's `pii.revealed` rows since the start of their day
(Asia/Dubai), refuse at the cap, read the row (unknown customer: `NOT_FOUND`,
nothing recorded), write the audit row (subject the customer id, details the
purpose code and case reference, actor and service from the identity). Then the
Emirates ID envelope is opened and the record returned with
`reveals_remaining_today`. The audit row commits before the decrypt, so a reveal
whose reply is lost is still on record.

**Cap: 50 per person per day** (`PII_REVEAL_DAILY_CAP`, 1 to 1000). Refusals
are `RESOURCE_EXHAUSTED` `PII_REVEAL_LIMIT_REACHED`, logged as a warning (actor
and customer id), and not counted. The count reads the audit log through a
partial index on `(actor, at) WHERE action = 'pii.revealed'`; taking the chain
lock first makes the count race-free (tested with eight concurrent calls
against a cap of three). A cap rather than a rate limit: the threat is a bulk
export through a staff account, which a daily ceiling bounds; ordinary bursts
are fine.

### Masked forms

Unchanged from P2.2 and listed here as the rule: GetCustomer, the
CreateCustomer response and change requests show name, mobile and email masked,
the IBAN as `AE07****3456`, nationality as is; date of birth and Emirates ID
are never shown masked (left out). Screening status and EDD go to staff only.

### Logs: the redaction guarantee

Services should not log personal data at all; the logger's key masking
(`internal/platform/logging`, now also `mobile`, `msisdn` and `fullname`) is a
safety net. `TestNoPersonalDataInLogs` is the guarantee: it runs **every RPC in
the contract** (it fails if one did not run, by the logged method names) on
success and refusal paths, as customer, staff and job actors, plus a re-screen,
through the production logger (`logging.NewCapture`, a capturing writer behind
`logging.New`), then fails if any name, name part, Emirates ID (both forms),
email, mobile (with and without the country code), date of birth or IBAN
(electronic and printed) of the test customers appears in a log line or an
audit row. Adding a name to a log line makes it fail (checked by hand).

### Events carry ids only

The outbox (P4.3, #38) is wired: customers publishes to `customers.events.v1`
(`docs/design/events.md` lists the events). The rule it follows: **an event
payload names customers, records and accounts by id and states codes, amounts
and times; it never carries a name, date of birth, nationality, mobile, email,
Emirates ID, IBAN or address, not even masked.** A consumer that needs one asks
customers, which audits the read. `internal/customers/piiguard` is the check
the tests use: `CheckMessage(proto.Message)` and `CheckJSON([]byte)` refuse a
field or key whose name contains a personal-data word (`name`, `mobile`,
`email`, `iban`, `birth`, `nationality`, `address`, ...) and any string value
shaped like an email, phone number, Emirates ID or IBAN; `Leaks` searches any
text for given values.

### Events (P4.3)

Eight events, aggregate `customer` / customer id, written by
`internal/customers/store` in the transaction of the change, next to its audit
row (`customer.created`, `kyc.verified`, `kyc.rejected`, `kyc.lapsed`,
`customer.status_changed`, `screening.match_confirmed`,
`screening.match_dismissed`, `change.approved`). Reason codes are the ones the
audit log already uses, never free text; `customer.status_changed` names the
case or KYC record behind it. The schema is migration `00006_outbox.sql`; the
publisher login is `mizan_customers_publisher_login`, a member of
`mizan_customers_publisher`, which reads the outbox and marks rows published
and nothing else (`deploy/postgres/init/03-customers-roles.sql`).

Two choices: the outbox records `customers` as every event's producer (the
store swaps `mizan.service` for the write and restores it, because the
transaction's identity names the caller, who is not the producer), and a
status change is its own event rather than a field of the others, so a consumer
that only cares about status reads one type. `TestCustomerEvents` runs the
whole life of four customers (lapse, rejection, confirmed match, dismissal
with a second person, freeze lift, tier and contact changes), checks each
customer's event list, publishes to Kafka, reads the envelopes back, and
searches them for the test customers' names, Emirates IDs, phones, emails and
IBANs.

### Data retention

| Data | Kept | Then |
|---|---|---|
| Customer row: name, date of birth, nationality, Emirates ID envelope and index | while a customer, and five years after the relationship ends (the AML record-keeping rule ADR-007 cites) | erased by an owner-run purge (below) |
| Mobile, email | while a customer | **anonymised at closure** (built): replaced by `+99900000000` and `anonymised@customer.invalid`, which pass the columns' checks and reach nobody |
| KYC records, screening results and cases, change requests, account links (IBAN) | five years after the relationship ends | purged with the customer |
| Audit log | append-only, never pruned by the app; holds ids and codes only, so it needs no erasure | archived by operations |

`Service.AnonymiseClosedCustomer` (actor `system:retention`) calls
`customers.anonymise_contact()`, a SECURITY DEFINER function because the app has
no grant on the contact columns. It refuses a customer who is not closed
(`CHANGE_NOT_ALLOWED`), records `contact_anonymised_at` (a CHECK allows it only
on a closed row) and a `customer.contact_anonymised` audit row, and is a no-op
when repeated. No RPC exposes it and nothing schedules it yet; a retention job
would call it for each newly closed customer. RevealCustomerPii then returns
the placeholders with `contact_anonymised = true`.

Erasure after five years is design only: an owner-run job deletes the
customer's KYC, screening, change and account rows and the customer row (the
app is never granted DELETE). Deleting the Emirates ID envelope destroys the
only copy of its wrapped data key, so the number is unrecoverable even from
backups once those age out. Change request rows keep the new contact values
they asked for until that purge (their columns are immutable by trigger), which
is the main gap in anonymising at closure.

### Payment originator (issue #128)

An outbound credit transfer must name its originator (FATF Recommendation
16; the UAE wire transfer rule): name, account number, and one of address,
national identity number, customer identification number, or date and place
of birth. `GetPaymentOriginator(customer_id, ledger_account_id, payment_id)`
gives payments exactly that for one payment, and nothing else:

- **Returns** `full_name` (as on the Emirates ID, shortened to 140 characters
  for the payment message when longer: "Rail-safe name" below), `iban` (the named account's,
  electronic form) and `customer_reference`: the customer id without hyphens,
  sent as the **customer identification number** (`Dbtr/Id/PrvtId/Othr`,
  scheme `CUST`, issuer Mizan's BIC). No address is held; the Emirates ID and
  the date of birth are not returned, so nothing is decrypted: the name and
  IBAN are plaintext columns (decision 1), read by the app role.
- **Caller policy** `{payments}` only (not console, aml, onboarding or even
  prove). A customer actor is scoped to their own customer as everywhere
  (`CUSTOMER_NOT_FOUND`, decided before the named customer is read); payments' job actor
  (`system:payments-recovery`) is not scoped.
- **Refusals**: no such customer `CUSTOMER_NOT_FOUND`; the account is not this
  customer's `ACCOUNT_NOT_FOUND`; the customer may not send now
  `ORIGINATOR_NOT_ALLOWED` (FAILED_PRECONDITION) with metadata `cause`:
  `customer_closed`, `customer_frozen` (suspended with a confirmed sanctions
  match), `customer_suspended`, `customer_pending`, or `kyc_not_verified` (the
  latest KYC record is not verified, or has lapsed before the expiry job ran).
- **Audit**: one transaction reads the customer, the account and the latest
  KYC record and writes `pii.payment_originator` (subject the customer id;
  details `purpose: payment_originator`, `payment_id`, `ledger_account_id`,
  `outcome`: `disclosed` or the refusal cause; on `disclosed` also
  `name_truncated`, true when the name was shortened). Refusals are audited too; the
  only calls without a row are those refused before the read (validation,
  policy). A customer actor naming someone else's customer is audited too,
  with outcome `actor_mismatch` (ids only, nothing about the named customer
  read) and answered exactly as for a customer that does not exist, so there is
  no existence oracle (issue #169). The data is never in the row
  or a log line (the handler logs ids and the cause);
  `TestNoPersonalDataInLogs` runs the RPC on its success and refusal paths.
- **Payments stores nothing of it** (payments.md, "The originator").
- **Bulk reads are detected, not prevented** (issue #169, residual risk;
  decision 56). customers cannot tell a real payment from a made-up payment
  id, so payments (or anyone holding its certificate) can read any
  customer's name and IBAN, one call at a time, with no cap. What is
  detected: every answer counts in the expvar `customers_originator_reads`
  (`disclosed`, `refused`) at `/debug/vars`, and the runbook
  (docs/runbooks/services.md, "Originator reads") gives the alert rule
  (disclosed reads per hour above 3 × the busiest outbound hour, at least
  100) and the SQL over `customers.audit_log` that shows reads per hour,
  payments and customers named, for comparison with the outbound payments
  payments really sent. What is not prevented: the reads themselves. The
  alert fires after the data has left, and nothing evaluates the rule
  automatically until a metrics pipeline exists.

#### Rail-safe name (issue #168)

The legal name is stored as on the Emirates ID, normalised (whitespace runs
collapsed to one space, none at either end) and up to 200 characters; the
pacs.008 `Dbtr/Nm` is ISO 20022 `Max140Text`. Capping names at signup was
rejected, because the stored name would then not match the Emirates ID. So
the name is shortened **only for the payment message**, by
`iso20022.TruncateName`, in the same transaction that reads it and writes the
audit row. A character is a Unicode code point, counted exactly as the
iso20022 `Max140Text` validator counts (`utf8.RuneCountInString`). The rule:

1. 140 characters or fewer: sent unchanged (`name_truncated: false`).
2. Otherwise cut at a word boundary: drop everything from the last
   whitespace among characters 101 to 141 on. This keeps the whole words of
   the first 140 characters, and at least 100 characters. With no whitespace
   there, hard-cut after character 140.
3. Never split a combining mark (Unicode category M) from its base: while the
   first dropped character is a combining mark, move the cut one character
   earlier, so the base goes with its marks.
4. Trim trailing whitespace and separator punctuation: `,` `;` `:` `/` `&`,
   the Arabic comma and semicolon (U+060C, U+061B) and any dash (category Pd).
5. If nothing is left (a name of only marks or separators), hard-cut after
   character 140 and trim trailing whitespace only.

The result is a prefix of the stored name, at most 140 characters, never
empty, and passes the pacs.008 builder's validation (payments keeps that
check as a backstop: a name that still failed would void the payment
`message_invalid`). The audit row records `name_truncated: true`, never the
name. Nothing stored about the customer changes; every resubmission gets the
same shortened name, since the rule is deterministic. Arabic script and
transliteration of names remain open.

### Account by IBAN (P3.6)

A payment arriving from another bank names only an IBAN. `ResolveAccount(iban)`
tells payments whose it is, so the money can be credited (payments.md,
"Inbound payments and returns"):

- **Returns** `customer_id`, `account` (ledger account id, masked IBAN,
  currency, product code) and `customer_status`. No name, no full IBAN. A
  suspended or closed customer is found, with that status: whether to credit
  them is payments' decision (a closed one is returned, AC04).
- **Caller policy** `{payments}` only, pinned over mutual TLS by
  `TestResolveAccountOnlyPayments`. A customer actor is refused
  (`RPC_NOT_ALLOWED`) even when payments relays it: whose account an IBAN is
  says something about another customer. Payments' job actors
  (`system:rail`, `system:payments-recovery`) are the only callers.
- **Refusals**: not a valid IBAN `INVALID_REQUEST`, before anything is read;
  no customer account has it `ACCOUNT_NOT_FOUND`.
- **Audit**: one transaction reads the account and writes
  `pii.account_resolved` (subject the customer id, or `unresolved` when no
  account has the IBAN; details `purpose: account_resolution`, `outcome`
  `resolved` or `account_not_found`, and the `ledger_account_id` if found).
  Calls refused by validation, policy or the actor rule have no row.
- **The IBAN asked about** is in no log line, audit row, error or span, not
  even masked. So an audit row for an unknown IBAN says that someone asked and
  when, not for what; payments' own record of the inbound payment has it
  (app-only column). `TestResolveAccount`, `TestNoPersonalDataInLogs`,
  `TestNoPersonalDataInCustomersSpans`.
- **Trying IBANs one by one is detected, not prevented.** Account numbers come
  from a sequence, so whoever holds the payments certificate could walk them
  and learn which exist and which customer id each belongs to. As for
  originator reads (decision 56) there is no cap: customers counts each answer
  in the expvar `customers_account_resolutions` (`resolved`, `not_found`), and
  the runbook (docs/runbooks/services.md, "Account lookups by IBAN") has the
  alert rule and the audit query. Nothing evaluates the rule automatically
  until a metrics pipeline exists.

### Added decisions for review

41. **The customer actor's subject is bound at creation** (`identity_subject`),
    not assumed to be the customer id, because the subject exists first. One
    customer per subject; the subject never changes. Other services resolve
    the subject through customers (decision 51); the identity provider's
    `sub` is never assumed to be a customer id.
42. **Foreign and unknown customers are both `NOT_FOUND`** for customer actors,
    so no existence oracle; `PERMISSION_DENIED` is kept for RPCs a customer
    actor may never call.
43. **Customers created by staff or jobs have no subject,** so a customer
    actor can never reach them. Binding an existing customer to a subject later
    (for example after a branch onboarding) would be a maker-checker change;
    not built.
44. **Idempotency keys stay per calling service.** Through Kong every customer
    shares onboarding's key space: a key another customer used is
    `IDEMPOTENCY_KEY_REUSED` (no data), which tells a customer that some key
    exists. Clients must use random keys (UUIDs); scoping keys per subject would
    need a schema change to the unique constraints.
45. **`DUPLICATE_EMIRATES_ID` is now reachable by customers** through Kong,
    which makes decision 9's enumeration oracle real: a signed-in customer can
    test whether a number is registered, repeatedly until they onboard (a
    success binds their subject and ends it), limited only by Kong's per-app
    rate limit. Accepted for now; the alternative is a generic refusal and a
    back-office case. Superseded by decision 55.
46. **Reveal purpose is an enum plus a structured case reference,** never free
    text, so the audit log cannot be made to carry personal data.
47. **The reveal cap is 50 per person per day,** counted from the audit log
    itself (one source of truth), refusals not counted. Raising it for a person
    (for example during a regulatory request) is not built; operations changes
    the setting.
48. **Masked reads stay unaudited** (decision 3 stands): GetCustomer shows
    nothing that identifies a person alone, and auditing it would put every
    customer's own app call through the chain lock.
49. **Contact details are anonymised at closure, not after five years,**
    because they are not KYC evidence; name, date of birth, nationality and the
    Emirates ID are, and stay for the retention period. If a closed customer
    must still be reachable (a dormant balance), anonymising should wait for
    that to be settled; the function is not scheduled, so that is a job design
    question.
50. **Event payloads carry ids only, not masked values,** enforced by
    `piiguard` in P4.3's tests rather than at runtime.
51. **Customers translates customer actors for everyone** (issue #123,
    option 1): `ResolveCustomerActor` returns the customer bound to the
    caller's own `customer:<sub>`. A separate RPC rather than an id echoed
    in GetKycStatus or GetCustomerLimits, because callers must decide
    ownership before they record anything and cannot name a customer before
    they know it (payments.md decision 48). Allowed to payments, onboarding
    and prove; not to console or aml, which never act as a customer. The
    request carries no subject, so it cannot be used to look up anyone else.
52. **Payments gets the originator's name and full IBAN** (issue #128), an
    exception to "full PII only to the console" that the wire transfer rule
    requires. It is bounded: payments only, one customer and account per call,
    tied to a payment id, audited per call with the outcome, and refused for
    a customer who may not pay. No cap like the reveal cap: the volume is the
    payment volume, and a cap would stop payments.
53. **The customer identification number is the customer id** (hyphens
    removed to fit Max35Text). It is stable, already Mizan's internal key,
    and identifies the customer to Mizan when the beneficiary bank asks; a
    separate customer number would be a schema change with no gain yet.
54. **Every originator read takes the audit chain lock,** as every audited
    write does, so originator reads serialise with the rest of the audit log.
    Fine at this scale; a per-payment audit stream would lift it later.
55. **A customer actor's duplicate number is a generic refusal** (issue #169,
    item 6, option A). CreateCustomer answers a customer actor whose Emirates
    ID number is already registered with `FAILED_PRECONDITION` /
    `CANNOT_ONBOARD`, "onboarding cannot be completed with these details;
    contact support", no metadata, instead of `ALREADY_EXISTS` /
    `DUPLICATE_EMIRATES_ID`. The refusal binds nothing, so the person can
    still onboard with their own number. Staff see the cause in the service
    log: `onboarding refused` at WARN with `cause=duplicate_emirates_id`, the
    actor (`customer:<sub>`) and the calling service, never the number.
    Staff and system callers (for example `prove`) still get
    `DUPLICATE_EMIRATES_ID`, which they need and which is not an oracle for
    them. Tested in `TestCustomerActorDuplicateNumberIsAGenericRefusal`.
    **Residual distinguishability.** This hides the cause, not the outcome:
    today the duplicate is the only cause of `CANNOT_ONBOARD`, and a new
    number creates a customer, so a signed-in customer can still tell a
    registered number from a new one, at most once per number tried and only
    until their first success binds their subject. Timing also differs: the
    refusal returns before screening runs, the success after it. Closing the
    oracle fully needs either a back-office case (accept, then hold the record
    for review, the same answer either way) or a per-subject cap on refused
    attempts; neither is built. Kong's per-app rate limit still applies.
56. **Originator reads are counted and alerted on, not capped** (issue #169,
    residual risk, option A). A cap would stop payments on a busy day, and
    customers cannot check a payment id against payments without coupling
    the two services. So customers counts each GetPaymentOriginator answer,
    `disclosed` or `refused`, in the expvar `customers_originator_reads`
    (`OriginatorMetrics`; calls refused by validation or policy and store
    failures are not counted), and the runbook holds the alert rule and the
    audit-log query ("Originator reads"). The audit row stays the record of
    each read. Tested in `TestOriginatorReadMetrics`.
57. **ResolveAccount is counted and alerted on, not capped** (P3.6). The same
    trade as decision 56: a cap would leave real inbound money waiting on a
    busy day. Another bank can also learn whether an IBAN exists by paying it
    and seeing the money returned (AC01); that is how the scheme works, costs
    a payment per try, and each try is on record in payments and at the rail.
