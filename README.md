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
- **Integer minor units.** Amounts are `int64` fils. No floats, anywhere, ever.
- **Idempotent by construction.** Every money-moving endpoint takes an idempotency
  key. A replay returns the original result; it does not move money twice.
- **Events leave the database transactionally.** Outbox pattern, not dual writes.
- **Humans approve consequential things.** The AML agent drafts; a person decides.

## Architecture (planned)

Three Go services, a simulated payment rail, and a TypeScript console for AML
analysts. Nothing below is built yet; see [Status](#status).

```
                 clients
                    │
             ┌──────▼──────┐
             │    Kong     │  API gateway: routing, API keys, rate limits
             └──────┬──────┘
             ┌──────▼──────┐          ┌─────────────┐
             │  payments   │─────────▶│  mock rail  │  simulated UAE payment rail:
             │  (Go) saga  │◀─────────│             │  slow, failing, duplicate replies
             └──────┬──────┘          └─────────────┘
                    │ idempotent postings
             ┌──────▼──────┐
             │   ledger    │  double-entry, append-only entries, holds
             │    (Go)     │
             └──────┬──────┘
                    │ transactional outbox
             ┌──────▼──────┐
             │    Kafka    │
             └──────┬──────┘
             ┌──────▼──────┐          ┌──────────────────┐
             │ AML + agent │─────────▶│ analyst console  │  TypeScript;
             │    (Go)     │          │                  │  a person decides
             └─────────────┘          └──────────────────┘
```

A **proof harness** runs concurrent transfers, retries, and crashes against the
whole stack, then checks the invariants: every transaction sums to zero, every
balance matches its entries, nothing is posted twice, every event is delivered.

## Status

| Area | State |
|---|---|
| Decision records (5) | **written, under review** |
| Ledger service: accounts, entries, balances, holds | planned |
| Payments service: transfers, saga against the mock rail | planned |
| Idempotency across the payments → ledger boundary | planned |
| Outbox → Kafka | planned |
| Proof harness (concurrency, retries, crash recovery) | planned |
| Hot internal accounts: batched balance updates ([ADR-006](docs/adr/006-hot-accounts.md)) | planned |
| AML rules engine | planned |
| AI alert triage agent | planned |
| Analyst console (TypeScript) | planned |
| Kong gateway | planned |
| Reconciliation against rail settlement files | planned |
| Product engine: savings with daily interest, Murabaha financing | planned |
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
