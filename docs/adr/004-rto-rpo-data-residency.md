# ADR-004 — RTO/RPO, disaster recovery and UAE data residency

**Status:** proposed (design, revised) · **Date:** 2026-12-17 · Revised 2026-12-19

> **Honesty note.** This records a *design*, not a running deployment. Mizan is
> meant to run locally under Docker Compose; no cloud infrastructure exists for
> it. Terraform for the setup below is planned but not written, and nothing has
> been deployed — a multi-AZ RDS cluster costs real money and this is a personal
> project. Where something is unproven, this document says so.

## Context

A ledger that loses committed transactions is worse than no ledger, because
people trust it. So two numbers have to be chosen deliberately rather than
discovered during an incident:

- **RPO — Recovery Point Objective:** how much data may be lost.
- **RTO — Recovery Time Objective:** how long recovery may take.

They are not aspirations. They are the budget that dictates the architecture.

A UAE deployment adds a constraint on top. Bank customer data falls under the
CBUAE's banking secrecy rules (the general data protection law, the PDPL,
excludes bank data that other legislation covers), and practitioner guides
describe the 2025 Central Bank law as allowing confidential customer data
outside the UAE only with CBUAE approval and the customer's written consent.
Hosting on a cloud provider is also a material outsourcing that the CBUAE must
be told about or approve. The exact instruments still need citing from the
official texts; until then this design takes the conservative reading:
**customer data stays in the UAE by default**. That removes cross-region
replication to Ireland or Frankfurt, the usual cheap answer to DR. The design
has to achieve durability **within one UAE region**.

**Provider.** AWS `me-central-1` is used in this design because it is the
provider the author knows best. Azure UAE North, Google Cloud and Oracle's
UAE regions are equivalent choices; nothing here depends on AWS.

## Decision

### Targets

| Scope | RPO | RTO | Rationale |
|---|---|---|---|
| Ledger (Postgres) | **0** | **< 5 min** | A committed transfer is never lost. Non-negotiable. |
| Outbox / Kafka | < 1 min | < 15 min | At-least-once already; replay covers the gap. |
| Reporting (ClickHouse) | < 1 hour | < 4 hours | Derived data. Rebuildable from the ledger. |
| Agent / AML state | < 5 min | < 30 min | Alerts re-derive from ledger events. |

**RPO 0 for the ledger is the decision everything else follows from.** It rules
out asynchronous replication for the primary datastore, because async
replication means an unbounded window of committed-but-unreplicated writes.

### How RPO 0 is achieved

- **Synchronous replication across availability zones.** Postgres with
  `synchronous_commit = on` and a synchronous standby in a second AZ of
  `me-central-1`. A commit is not acknowledged until it is durable in two
  physically separate facilities.
- **Three AZs, two synchronous replicas**, so losing one AZ does not force a
  choice between availability and the RPO guarantee. With a single standby, an
  AZ failure means either refusing writes or dropping to async — and dropping
  to async silently breaks the one promise that matters.
- **Point-in-time recovery** via continuous WAL archiving to S3 in-region, with
  35-day retention. This covers logical corruption, which replication does not:
  a bad migration replicates perfectly to every standby.

### Data residency

- All data stores in `me-central-1` (UAE). No cross-region replication of
  customer data.
- Backups to S3 in-region, encrypted with a customer-managed KMS key.
- **Consequence that must be stated plainly:** a total region loss exceeds the
  RTO. There is no in-country second region. The honest options are an
  out-of-region encrypted backup held for regulatory-approved recovery only, or
  a secondary UAE facility. This is a business and compliance decision, not an
  engineering one, and pretending otherwise would be the wrong call.

### Verification

Untested DR is not DR — it is a document. The design calls for:

- Automated monthly restore from backup into an isolated VPC, with the restored
  ledger's derived balances compared against production. A restore that is not
  verified against the zero-sum invariant proves only that bytes moved.
- Quarterly failover drill with the RTO measured, not estimated.

**Neither has been run. They are design requirements, not evidence.**

A smaller version can be run locally and is planned: back up the local
Postgres with WAL archiving to a local object store (MinIO), restore to a
point in time into a fresh container, and run `verify_ledger()` and the proof
harness's checks on the restored copy.

## Alternatives considered

**Async replication with a small RPO (seconds).** Rejected for the ledger.
"We lose at most a few seconds of transactions" is acceptable for telemetry and
unacceptable for money — the lost transactions are precisely the most recent
ones, and the customer is still waiting on them.

**Multi-region active-active.** Rejected on two grounds: residency forbids
putting customer data outside the UAE, and active-active writes to a ledger
require either distributed consensus on every transfer or conflict resolution
on balances. Neither is worth it at this scale.

**Backup-only, no standby.** Rejected. Restoring from backup puts RTO in hours
and RPO at the last WAL ship. It fails both targets.

## Consequences

**Good.** A committed transfer survives the loss of an availability zone with
no data loss. PITR covers logical corruption as well as hardware failure.
Residency is satisfied by construction.

**Bad.** Synchronous commit across AZs adds write latency — roughly 1–2ms in
practice within a region. Accepted: correctness beats latency in a ledger.

**Bad.** Three AZs with synchronous standbys costs substantially more than a
single instance. This is the price of RPO 0 and should be named as such rather
than buried.

**Bad.** Region loss is unhandled, as stated above. This is a known, documented
gap rather than an oversight.
