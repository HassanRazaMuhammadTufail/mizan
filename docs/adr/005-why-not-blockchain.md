# ADR-005 — Why not blockchain

**Status:** proposed (revised) · **Date:** 2026-12-17 · Revised 2026-12-19

## Context

"Why not put the ledger on a blockchain?" is a reasonable question to ask of
any system whose core artefact is an immutable append-only record of value
transfer. The surface resemblance is real: both are append-only, both are
ordered, both refuse to let you quietly edit history.

Having designed around it, the resemblance is where it stops.

## Decision

**Mizan uses a centralised double-entry ledger in PostgreSQL.** No blockchain,
no distributed ledger technology, no tokenisation of balances.

## Reasoning

**Blockchain solves Byzantine consensus among mutually distrusting parties.**
That is its actual contribution: agreeing on an ordering when any participant
may lie and no one is in charge. It is a genuinely hard problem and the
solution is ingenious.

**A bank does not have that problem.** The bank is a trusted central authority
— by law, by licence, and by the explicit design of the regulatory system it
operates in. CBUAE does not want a trustless network; it wants one accountable
institution it can audit and hold responsible. Paying the cost of Byzantine
fault tolerance to solve a problem you do not have is not conservative
engineering, it is expensive theatre.

**The properties people actually want from blockchain here are cheaper
elsewhere:**

| Wanted property | Blockchain | What Mizan does |
|---|---|---|
| Immutable history | Consensus | Append-only table, revoked `UPDATE`/`DELETE` grants |
| Auditability | Public chain | Audit log + PITR + derived balances |
| Tamper evidence | Hash chain | A chained digest of each closed business day, signed with a key outside the database, and a hash-chained audit log (**no consensus needed**) |
| No single point of failure | Replication across untrusted nodes | Synchronous replicas across AZs ([ADR-004](004-rto-rpo-data-residency.md)) |

Tamper evidence is the interesting row. If the requirement is *detect
unauthorised modification*, a hash chain gives you that on its own: altering a
historical row invalidates every hash after it. Mizan does not chain every
entry, because one chain over every posting would make every posting wait for
the previous one. Instead, when a business day closes (after which nothing can
post into it), the ledger writes one digest of that day's transactions and
entries, chained to the previous day's. The audit log, which is low volume, is
chained row by row. A chain stored only in the database it protects could be
rewritten by its owner, so each day's digest is signed with a key the database
cannot reach. That is a few hundred lines of code, not a consensus protocol.
Consensus is only required when you cannot trust the operator, and in a
licensed bank, trusting the operator is the regulatory model.

The seals and the audit chain are in the [ledger schema](../design/ledger-schema.md)
and tested, including detection of a tampered row. Signing the seals is not
built yet.

**What blockchain would actively cost:**

- **Throughput.** Even permissioned chains run two to three orders of magnitude
  below Postgres for this workload.
- **Finality latency.** Card authorisation budgets are measured in
  milliseconds. Block confirmation is not.
- **Residency conflict.** A distributed ledger whose point is replication
  across independent nodes sits badly with a regulation requiring all customer
  data to stay in one jurisdiction ([ADR-004](004-rto-rpo-data-residency.md)).
- **Privacy.** Financial data must be confidential. Private channels or
  zero-knowledge proofs can get there — by reintroducing the centralisation the
  chain was adopted to remove.
- **Irreversibility, misread as a feature.** Banking *requires* reversals:
  chargebacks, errors, court orders. A double-entry ledger handles these
  natively as compensating entries. Immutability at the entry level with
  reversibility at the business level is exactly right; immutability at the
  settlement level is a liability.

## Where it would genuinely apply

Not nowhere. Interbank settlement between institutions that do not trust each
other, cross-border correspondent banking displacing SWIFT's messaging layer,
and CBDC infrastructure are real cases — because in each the mutual-distrust
precondition actually holds. **Project mBridge and the Digital Dirham are
serious work.** None of that describes a single bank's internal core ledger,
which is what Mizan is.

## Consequences

**Good.** Simpler system, far higher throughput, millisecond finality, trivial
privacy, clean regulatory fit.

**Bad.** The ledger's integrity rests on operational controls — revoked DML
grants, append-only enforcement, audit logging, verified restores — rather than
on cryptographic consensus. A sufficiently privileged insider with direct
database access is a threat the architecture does not eliminate. It is
mitigated by maker-checker on privileged operations (in the ledger schema for
account changes; for manual postings with the operations console), separation
of duties, and the signed seals making tampering *detectable* even when it is
not *impossible*.
That is a real residual risk and it is named here rather than waved away.

**Bad.** It is not fashionable, and "we evaluated blockchain and chose not to"
occasionally has to be defended to people who wanted the other answer. That is
what this document is for.
