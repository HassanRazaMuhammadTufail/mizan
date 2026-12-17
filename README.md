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
  are immutable. Balances are derived, never stored as mutable truth.
- **Integer minor units.** Amounts are `int64` fils. No floats, anywhere, ever.
- **Idempotent by construction.** Every money-moving endpoint takes an idempotency
  key. A replay returns the original result; it does not move money twice.
- **Events leave the database transactionally.** Outbox pattern, not dual writes.
- **Humans approve consequential things.** The AML agent drafts; a person decides.

## Architecture

```
                  ┌──────────────┐
   HTTP (TS API) →│ payments svc │→ saga orchestration
                  └──────┬───────┘
                         │
                  ┌──────▼───────┐
                  │  ledger svc  │  double-entry, immutable entries
                  └──────┬───────┘
                         │ outbox
                  ┌──────▼───────┐
                  │    Kafka     │
                  └──────┬───────┘
                         │
                  ┌──────▼───────┐
                  │   AML svc    │→ rules engine → AI triage agent → human review
                  └──────────────┘
```

## Status

| Area | State |
|---|---|
| Decision records (5) | **written** |
| Domain model + migrations | planned |
| Ledger: entries, balances, invariants | planned |
| Transfers with idempotency keys | planned |
| Holds and capture | planned |
| Outbox → Kafka | planned |
| Audit log | planned |
| AML rules engine | planned |
| AI alert triage agent | planned |
| Open finance consent API | later |
| Product engine (configurable account rules) | later |
| ClickHouse reporting | later |
| Terraform (AWS UAE, multi-AZ) | later |

## Decision records

Design reasoning lives in [`docs/adr/`](docs/adr/). These are the point of the
repository as much as the code is — five are written:

- [ADR-001 — Double-entry ledger with immutable entries](docs/adr/001-double-entry-ledger.md)
- [ADR-002 — Idempotency for money movement](docs/adr/002-idempotency.md)
- [ADR-003 — Outbox pattern over two-phase commit](docs/adr/003-outbox-over-2pc.md)
- [ADR-004 — RTO/RPO, disaster recovery and UAE data residency](docs/adr/004-rto-rpo-data-residency.md)
- [ADR-005 — Why not blockchain](docs/adr/005-why-not-blockchain.md)

## Not doing

**Blockchain.** See [ADR-005](docs/adr/005-why-not-blockchain.md) for why a
centralised double-entry ledger is the right answer for this problem.

**Thought Machine integration.** Their product is licensed to banks and not
publicly available. The product engine here is *inspired by* that model — account
behaviour such as interest and fees configured as code — and integrates nothing.

## Running it

```bash
docker compose up -d     # postgres + kafka
make migrate
make test
```

## Licence

MIT
