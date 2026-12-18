# ADR-005 — Why not blockchain

**Status:** proposed · **Date:** 2026-12-17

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
| Tamper evidence | Hash chain | Hash chain over entries (**no consensus needed**) |
| No single point of failure | Replication across untrusted nodes | Synchronous replicas across AZs ([ADR-004](004-rto-rpo-data-residency.md)) |

Tamper evidence is the interesting row. If the requirement is *detect
unauthorised modification*, a hash chain gives you that on its own — each entry
carries the hash of its predecessor, so altering a historical row invalidates
every hash after it. That is a hundred lines of code, not a consensus protocol.
Consensus is only required when you cannot trust the operator, and in a
licensed bank, trusting the operator is the regulatory model.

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
mitigated by maker-checker on privileged operations, separation of duties, and
the hash chain making tampering *detectable* even when it is not *impossible*.
That is a real residual risk and it is named here rather than waved away.

**Bad.** It is not fashionable, and "we evaluated blockchain and chose not to"
occasionally has to be defended to people who wanted the other answer. That is
what this document is for.
