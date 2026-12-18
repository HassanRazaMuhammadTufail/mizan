# Architecture decision records

Each record states the context, the decision, the alternatives considered and
the consequences — including the ones that hurt. Where something is designed
but not yet running, it says so.

| # | Decision | Short version |
|---|---|---|
| [001](001-double-entry-ledger.md) | Double-entry ledger with immutable entries | Entries are the truth; balances are a cache of them. Debits equal credits per currency, holds are pending transfers, all enforced in the database. |
| [002](002-idempotency.md) | Idempotency for money movement | Client-supplied keys per API client in payments, claimed and committed before the saga runs; each saga step has its own ledger key, kept forever. |
| [003](003-outbox-over-2pc.md) | Outbox pattern over two-phase commit | Event and entries commit together in Postgres; one publisher at a time ships to Kafka at-least-once, keyed per aggregate. |
| [004](004-rto-rpo-data-residency.md) | RTO/RPO, DR and UAE data residency | RPO 0 for the ledger, synchronous replicas across zones of one UAE region. Region loss is a documented gap. Design only. |
| [005](005-why-not-blockchain.md) | Why not blockchain | A licensed bank is a trusted central authority. Tamper evidence comes from signed, chained day seals and a hash-chained audit log, not consensus. |
| [006](006-hot-accounts.md) | Hot accounts | Busy internal accounts (fees, rail settlement) get their balance updated in batches through a queue table; customer accounts stay locked and exact. |
| [007](007-security-baseline.md) | Security baseline and threat model | Who attacks and what stops them; service identity by mTLS, people by signed tokens; per-service ledger codes; PII only in customers; built vs planned vs design only. |
| [008](008-proof-harness.md) | The proof harness | An outside program with its own record checks nine invariants under injected faults, must fail its negative controls, and publishes a JSON report. |
