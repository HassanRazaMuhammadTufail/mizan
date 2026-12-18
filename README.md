# Mizan

A core banking platform in Go: double-entry ledger, payments, AML monitoring.

**Status: in progress.** Started December 2026. This README describes what is built
and what is planned — the distinction is kept honest on purpose.

## Why

Most "fintech demo" repos are a CRUD API over a `balance` column. The interesting
problems in banking are elsewhere: making money movement correct under retries and
partial failure, making every balance reconstructible from an immutable history, and
making suspicious activity visible without drowning analysts in false positives.

Mizan is an attempt at those problems rather than at feature count.

## Design principles

- **Double-entry, always.** Every movement writes a balanced set of entries. Entries
  are immutable. Balances are a cache of the entries, always rebuildable and checked
  against them.
- **Integer minor units.** Amounts are `int64` in the currency's minor unit (fils for
  AED), with currencies and their minor units from ISO 4217. No floats, anywhere, ever.
- **Compliance in the flow, not beside it.** KYC status and sanctions screening gate
  payments; large payments and account changes need a second person to approve.
- **Idempotent by construction.** Every money-moving endpoint takes an idempotency
  key. A replay returns the original result; it does not move money twice.
- **Events leave the database transactionally.** Outbox pattern, not dual writes.
- **Humans approve consequential things.** The AML agent drafts; a person decides.
- **Security from the first commit, not a final phase.** Each phase ships with its own
  controls, checked against a written threat model. What a local project cannot prove
  (a real HSM, penetration testing, certification) is stated, not implied.

## Architecture (planned)

Five Go services, a simulated payment rail and card network, and a TypeScript
operations console. Nothing below is built yet; see [Status](#status).

```
                       clients
                          │
                   ┌──────▼──────┐
                   │    Kong     │  API gateway: routing, API keys, rate limits
                   └──────┬──────┘
 ┌─────────────┐   ┌──────▼──────┐          ┌──────────────────┐
 │  customers  │◀──│  payments   │─────────▶│  mock rail       │  ISO 20022 (pacs.008 / pacs.002,
 │    (Go)     │   │  (Go) saga  │◀─────────│  + card network  │  camt.053); ISO 8583 card auths
 │ KYC, sanc-  │   └──────┬──────┘          └──────────────────┘
 │ tions, IBAN │          │ idempotent postings (gRPC)
 └─────────────┘   ┌──────▼──────┐          ┌──────────────────┐
                   │   ledger    │◀─────────│  product engine  │  savings interest,
                   │    (Go)     │          │      (Go)        │  Murabaha financing
                   └──────┬──────┘          └──────────────────┘
                          │ transactional outbox (every service)
                   ┌──────▼──────┐
                   │    Kafka    │
                   └──────┬──────┘
                   ┌──────▼──────┐          ┌──────────────────┐
                   │ AML + agent │─────────▶│ operations       │  TypeScript: alerts and
                   │    (Go)     │          │ console          │  STRs, approvals, KYC review
                   └─────────────┘          └──────────────────┘
```

Each service owns its Postgres database, keeps an append-only audit log, and
talks to the others over gRPC or Kafka events.

A **proof harness** runs concurrent transfers, retries, and crashes against the
whole stack, then checks the invariants: every transaction sums to zero, every
balance matches its entries, nothing is posted twice, every event is delivered.

## Status

| Area | State |
|---|---|
| Decision records (6) | **written**; ADR-006 accepted, 001–005 under review |
| Ledger schema | **drafted and tested in Postgres**; v2 being written against the full requirements ([design](docs/design/ledger-schema.md)) |
| Threat model and security baseline (ADR-007) | planned, before any service code |
| CI security checks: secret scanning, gosec, govulncheck, container image scanning, pinned dependencies | planned, from the first service commit |
| Separate database roles per service: owner/migrations, runtime, read-only reporting; no superuser | planned |
| Encryption in transit everywhere: TLS to Postgres and Kafka, mutual TLS between services | planned |
| Service identity and per-call authorisation on gRPC (e.g. only payments may post to the ledger) | planned |
| Secrets kept out of the repo and compose files; secrets-manager pattern | planned |
| Envelope encryption of ID numbers; a local key service stands in for an HSM or cloud KMS (design only) | planned |
| Ledger service: accounts, entries, balances, holds | planned |
| Hot internal accounts: batched balance updates ([ADR-006](docs/adr/006-hot-accounts.md)) | planned |
| Audit log: append-only, in every service | planned |
| Proof harness (concurrency, retries, crash recovery) | planned |
| Customers service: KYC status, tiers and limits, sanctions screening, IBAN validation | planned |
| Customer data protection: personal data only in the customers service, ID numbers encrypted, masked in logs and events (CBUAE rules; the PDPL excludes bank data they cover) | planned |
| Payments service: transfers, saga against the mock rail, KYC and limit checks | planned |
| Mock rail speaking ISO 20022 (pacs.008, pacs.002, camt.053) | planned |
| Payee sanctions screening before outbound payments | planned |
| Maker-checker approval for large payments and account changes | planned |
| Outbox → Kafka | planned |
| Card authorisations from an ISO 8583-style card network simulator | planned |
| PCI DSS scope note: no card numbers stored, tokens only | planned |
| Refunds and chargebacks: disputes with provisional credit, merchant response, final outcome | planned |
| AML rules engine | planned |
| AI alert triage agent, measured on a labelled test set | planned |
| Prompt-injection defences for the agent: read-only tools, output only to a person, tests with malicious payee names and references | planned |
| Suspicious transaction reports (STR/SAR), exported in a goAML-style format | planned |
| Operations console (TypeScript): alerts, approvals, KYC review | planned |
| Kong gateway: client authentication, rate limits, request validation, no internal errors leaked | planned |
| Reconciliation against the rail's camt.053 statements | planned |
| End of day: business date close, hold expiry, interest accrual, monthly customer statements | planned |
| Product engine: savings with daily interest, Murabaha financing | planned |
| Interest and fee conventions: day count, rounding, accrual at higher precision than posting | planned |
| Hot customer accounts (e.g. a large merchant): batching windows or sub-accounts | later |
| Open finance consent API | later |
| ClickHouse reporting | later |
| Terraform (AWS UAE, multi-AZ) | later |

## Decision records

Design reasoning lives in [`docs/adr/`](docs/adr/). These are the point of the
repository as much as the code is. Six are written. ADR-006 is **accepted**;
ADRs 001–005 are **proposed** and being revised before any code is built
against them.

- [ADR-001 — Double-entry ledger with immutable entries](docs/adr/001-double-entry-ledger.md)
- [ADR-002 — Idempotency for money movement](docs/adr/002-idempotency.md)
- [ADR-003 — Outbox pattern over two-phase commit](docs/adr/003-outbox-over-2pc.md)
- [ADR-004 — RTO/RPO, disaster recovery and UAE data residency](docs/adr/004-rto-rpo-data-residency.md)
- [ADR-005 — Why not blockchain](docs/adr/005-why-not-blockchain.md)
- [ADR-006 — Hot accounts: batched balance updates for internal accounts](docs/adr/006-hot-accounts.md)

## Not doing

**Blockchain.** See [ADR-005](docs/adr/005-why-not-blockchain.md) for why a
centralised double-entry ledger is the right answer for this problem.

**Thought Machine integration.** Their product is licensed to banks and not
publicly available. The product engine here is *inspired by* that model — account
behaviour such as interest and fees configured as code — and integrates nothing.

## Running it

Nothing runs yet. This section will list the real commands once they work.

## Licence

MIT
