# Architecture decision records

Each record states the context, the decision, the alternatives considered and
the consequences — including the ones that hurt. Where something is designed
but not yet running, it says so.

| # | Decision | Short version |
|---|---|---|
| [001](001-double-entry-ledger.md) | Double-entry ledger with immutable entries | Entries are the truth; balances are a cache of them. Debits equal credits per currency, holds are pending transfers, all enforced in the database. |
| [002](002-idempotency.md) | Idempotency for money movement | Client-supplied keys, claimed by insert-not-check, committed atomically with the ledger entries. |
| [003](003-outbox-over-2pc.md) | Outbox pattern over two-phase commit | Event and entries commit together in Postgres; a publisher ships to Kafka at-least-once. |
| [004](004-rto-rpo-data-residency.md) | RTO/RPO, DR and UAE data residency | RPO 0 for the ledger, synchronous replicas across AZs in `me-central-1`. Region loss is a documented gap. |
| [005](005-why-not-blockchain.md) | Why not blockchain | A licensed bank is a trusted central authority. Byzantine consensus solves a problem it does not have. |
| [006](006-hot-accounts.md) | Hot accounts | Busy internal accounts (fees, rail settlement) get their balance updated in batches through a queue table; customer accounts stay locked and exact. |
