# AML service, alert store and STR cases (P5.1, P5.6)

The AML service watches money move and raises alerts for staff to review.
It reads settled payments from Kafka. The rules engine (`internal/aml/rules`,
P5.2) turns them into alerts, the alerts are stored in the `aml` database,
and analysts work through them over gRPC from the console. It never acts on
an account and never talks to a customer (ADR-007).

```
payments.events.v1 ──► inbox consumer ──► aml.movements (pending)
   (Kafka, 3 partitions)  (one tx per event)        │
                                                      ▼
                                rules engine: evaluate in (occurred_at, id) order
                                up to the watermark; one tx per batch
                                                      │
                                                      ▼
                                aml.alerts + aml.alert_history ◄── AmlService (console, staff)
```

| Piece | Where |
|---|---|
| Event contract | `proto/mizan/events/v1/payment_events.proto` (`PaymentSettled`) |
| Staff API | `proto/mizan/aml/v1/aml.proto` (`AmlService`) |
| Schema | `migrations/aml/00001_aml_schema.sql`, `00002_str_cases.sql`; roles `deploy/postgres/init/06-aml-roles.sql` |
| Store (sqlc) | `internal/aml/store` |
| Consumer handler | `internal/aml/consumer` |
| Engine loop | `internal/aml/engine` (lag from `internal/aml/consumer`) |
| gRPC service | `internal/aml/service` |
| Binary | `cmd/aml` |
| End-to-end test | `internal/aml/e2e` |

## Event contract

Payments did not publish when this task was written (P4.3), and no payment
payload existed, so this task defines the one AML reads. Payments now writes
it to its outbox and publishes it (PR #182), and compose runs that publisher
(PR #195). It lives in `mizan.events.v1` next to the envelope. `PaymentSettled`
is published once per payment, in the transaction that settles it, with event
type `payment.settled`, aggregate `payment` and the payment id, producer
`payments` and schema version 1.

It carries ids and amounts only. Each side (`PaymentParty`) is either a Mizan
account, given as `customer_id` and `account_id`, or an account at another
bank, given as `external_ref`. That is an opaque, stable reference: payments
computes a keyed hash of the IBAN, and the IBAN itself never appears. The
rules only compare account identities (ring detection), so references are
enough.

The consumer stores one **movement** per side that names a customer:
`<payment_id>:out` for the debtor and `<payment_id>:in` for the creditor. An
internal transfer gives two, an inbound or outbound payment one. Other event
types on the topic are applied as no-ops, so each stream's sequence keeps
moving. An unusable `payment.settled` (bad payload, unknown schema version,
missing ids, an amount that is not positive) is refused permanently, and the
inbox dead-letters it.

## Why a watermark, and not "run the rules in the handler"

The rules need a stream in time order: per customer for most rules, and
across customers for rings. Kafka orders records only within a partition.
Payments are keyed by payment id, so one customer's payments land on all
three partitions, and one consumer reads them interleaved, a batch from each
partition in turn. If the rules ran inside the inbox handler, a large share
of each customer's events would arrive "late" and be dropped by the engine.

So the inbox handler only stores movements (state `pending`) and records the
latest `occurred_at` it has stored per partition (`aml.partition_progress`),
both in the inbox transaction, so they are applied once. The engine loop
evaluates pending movements in `(occurred_at, id)` order, up to a watermark.
Each partition of the topics (the broker's metadata lists them) holds it
back, or not, by the consumer group's **lag** on that partition: the end
offset less the group's committed offset, read from the broker before each
engine transaction (`consumer.Lag`). The inbox commits an offset only after
the records below it are applied, so lag 0 means the partition's records
are all in the database.

- A partition that is **behind** (lag above 0, or unknown) holds the
  watermark at its latest time minus `ENGINE_SLACK` (5 s), however long it
  has been silent. If it has stored nothing yet, nothing is evaluated.
- A partition that is **caught up** (lag 0) holds it the same way while it
  stored something in the last `ENGINE_QUIET` (2 s). After that it is idle
  and holds nothing.
- When no partition holds it, everything pending is evaluated.

If a movement still sorts at or before the engine's cursor when it arrives,
it is marked `late`. It is kept, counted and logged by id, but never
evaluated. Evaluating it would make the engine's history differ from the
order it is replayed in (below). With the lag rule this takes a producer
whose clock or commit order is off by more than the slack.

### Why lag, and not wall-clock silence (#144)

The first version told an idle partition from a slow one by the clock: a
partition that had not reported held everything back for at most a minute,
one silent for a minute stopped counting, and two seconds of silence
everywhere released everything. Silence is not idleness. With a backlog
(a restart, an outage, a slow database) the consumer reads one partition's
fetched records before it moves to the next, so a partition with thousands
of unread records can be silent for longer than any fixed timeout. The
engine then ran ahead of it, and every movement it later stored was marked
late and never evaluated: settled payments that AML never looked at. The
end-to-end test showed it under `-race` on a loaded machine (about 1,500
late movements), and reliably with a slowed handler. The broker knows
whether a partition still has records the group has not applied, so the
engine asks it.

Costs and limits:

- Three small broker requests (metadata, end and start offsets) and an
  offset fetch per engine step. The principal needs only what it already
  has as a consumer (describe on its topics and group).
- If the broker cannot be asked, the engine evaluates nothing until it can.
  It does not guess.
- A partition the group cannot get past (an open inbox gap, or a commit
  that keeps failing) holds the engine at that partition's latest time
  until it clears. That shows as the inbox's gap and lag metrics. Delay is
  the safe failure here; skipping is not.
- Lag counts records. A transactional producer would leave a commit marker
  after its last record that the committed offset never passes, so that
  partition would look one record behind for good. No producer here is
  transactional; one that becomes so must change this (read the last
  stable offset instead).

## Engine state: rebuilt by replay, not stored

The decision is to **rebuild the rules engine's memory on start by replaying
the evaluated movements**, not to persist it. Memory here means the windows,
the open alerts and the ring graph.

- `aml.engine_cursor` (one row) holds how many movements were evaluated and
  the last one, in `(occurred_at, id)` order. Ids compare byte-wise
  (`COLLATE "C"`), the same as Go.
- Each engine transaction locks that row first. If the engine's own count
  differs from the row, it replays every `evaluated` movement in order into
  a fresh engine before it evaluates anything. That happens when it has just
  started, when another instance moved the cursor, or when its last
  transaction rolled back after its memory had changed. The replay's own
  alert updates are thrown away, because they are already stored.
- The rules are deterministic, so the replay rebuilds the exact state behind
  the stored alerts, alert ids included (an id is rule, lead customer and
  first evidence event). The end-to-end test stops an engine part-way and
  checks that its successor's alerts match a single direct run.
- Evaluating a batch, marking its movements, moving the cursor and upserting
  its alerts is one transaction. The row lock means two engines never
  evaluate at once. Run one replica. A second is safe, but it replays
  whenever the other has moved.

The cost is replay time at start. That is linear in the movements kept: the
engine itself does about 2.3 million events/s (PR #105), and reading the rows
is the bound. Snapshots or a bounded replay horizon are later work. The
dormant rule needs a customer's last activity from any time back, so a plain
horizon would change results.

## Rule settings

The thresholds are `rules.DefaultConfig()` unless `AML_RULES_FILE` names a
settings file, so each environment can have its own. Unset is the default,
and compose leaves it unset. The file is a JSON object that overrides only
the values it names:

```json
{
  "structuring": {"min_count": 4, "window": "10d"},
  "rapid_in_out": {"min_inbound_minor": 2000000},
  "velocity": {"enabled": false}
}
```

Amounts (`_minor`) are whole fils. Durations are strings with a unit: whole
days (`"7d"`) or Go's form (`"4h"`, `"90m"`).

| Setting | Default |
|---|---|
| `structuring.enabled` | true |
| `structuring.threshold_minor` | 1000000 |
| `structuring.lower_percent` | 80 |
| `structuring.min_count` | 5 |
| `structuring.window` | 7d |
| `rapid_in_out.enabled` | true |
| `rapid_in_out.min_inbound_minor` | 1500000 |
| `rapid_in_out.window` | 4h0m0s |
| `rapid_in_out.out_percent` | 88 |
| `rapid_in_out.new_payee_age` | 2d |
| `rapid_in_out.include_payroll` | false |
| `velocity.enabled` | true |
| `velocity.window` | 1d |
| `velocity.floor` | 30 |
| `velocity.multiple` | 5 |
| `velocity.baseline_days` | 28 |
| `velocity.min_history_days` | 3 |
| `velocity.min_baseline` | 1 |
| `round_amount_ring.enabled` | true |
| `round_amount_ring.min_amount_minor` | 100000 |
| `round_amount_ring.round_unit_minor` | 50000 |
| `round_amount_ring.min_cycle` | 3 |
| `round_amount_ring.max_cycle` | 6 |
| `round_amount_ring.window` | 2d |
| `round_amount_ring.max_edges` | 100000 |
| `dormant_reactivation.enabled` | true |
| `dormant_reactivation.quiet` | 45d |
| `dormant_reactivation.window` | 2d |
| `dormant_reactivation.min_inbound_minor` | 500000 |
| `dormant_reactivation.out_percent` | 70 |
| `max_evidence` | 50 |
| `max_window_events` | 2048 |
| `retention` | 30d |
| `sweep_every` | 1h0m0s |

The service refuses to start, with an error naming the field, on an unknown
or repeated name, a name in the wrong letter case, a null, a value of the
wrong type or without its unit, anything after the object, an unreadable
file, and any combination `Config.Validate` refuses (for example a window
longer than `retention`, which the engine could not honour). It never falls
back to the defaults.

At start it logs `aml rules in force` with the source, a fingerprint of all
the effective settings and the ones that differ from the defaults. The
fingerprint covers the settings, not the rules' code. `cmd/amleval --rules
<file>` scores a file on synthetic data first and prints the same
fingerprint ([aml-rules-eval.md](aml-rules-eval.md)).

### Changing a threshold

The file is read at start, so a change needs a restart, and a restart
replays every evaluated movement under the new settings and throws the
replay's alerts away ("Engine state" above). `internal/aml/engine`
`TestChangedThresholds` pins what follows:

- **Alerts already raised stay as they are.** A restart changes none of
  them, whatever the new settings.
- **A stricter setting still extends an old alert.** The replay may count
  fewer hits than the stored alert has had. New activity in that pattern is
  added to the stored alert, keeps its evidence and reopens it if it was
  closed. (Before this was handled, such activity was dropped without a
  trace, because the stored version was ahead.) If the pattern no longer
  meets the stricter setting, new activity is not added.
- **A looser setting is not retroactive.** A past pattern that only the new
  settings catch raises nothing at the restart. If it goes on, it raises one
  alert with its earlier evidence. If it had already stopped, nothing says
  so.
- **One alert per pattern can break once, at the change.** An alert's id
  holds its first evidence event. If a new setting lets an earlier event in
  (a lower `lower_percent`, a longer `window`), the continuing pattern gets a
  second alert beside the old one. The analyst closes one as a duplicate.
- Every AML process on one database must have the same file: a second engine
  replays under its own.

### Decision for review: a file read at start, and nothing on the alert

Not yet reviewed by the owner.

- **Chosen:** a file, like `PRODUCT_BOOK_FILE`. It can be reviewed and
  versioned with the environment, scored by `amleval` before use, and cannot
  change while the engine runs.
- **Rejected:** thresholds in a database table, changed through the staff
  API. That gives an audit trail and four eyes on a change, which a real
  bank would want, but it needs a migration, an API, an approval flow and a
  rule for when a change takes effect in a stream that is replayed.
- **Gap:** an alert does not record its settings. Its reason text carries
  some of the numbers (structuring's threshold and count, velocity's floor
  and multiple), not all. Until that is built, the link is the
  `aml rules in force` log line that came before the alert's
  `alert_history` time, so those logs must be kept as long as the alerts.
- **Proposal, not built:** a migration adding `aml.rule_settings`
  (fingerprint as key, the full settings as JSON, first used at; append-only)
  written by the engine at start, and a `settings_fingerprint` column on
  `aml.alert_history`, set by the trigger from a transaction setting as the
  identity is. On history and not on the alert, because one alert can be
  raised under one file and extended under another.

## Alerts

One row per pattern instance, keyed by the engine's alert id. The engine
inserts it at version 1 and updates its evidence each time it extends it
(version + 1). The upsert only ever adds: a newer version, new evidence or a
later end extends the stored alert, and stored evidence is never dropped.
Applying an update twice changes nothing. The reason is the rule's own text: counts, amounts,
durations and ids, never a name.

```
open --assign--> under_review --assign--> under_review
open | under_review --close (reason code)--> closed_no_action
open | under_review --escalate--> escalated      (to STR drafting, P5.6)
escalated --close (reason code), only with no live STR--> closed_no_action
closed_no_action --new evidence from the engine--> open   (reopened)
```

- The triggers keep engine fields (evidence, window, customers, reason,
  version) and review fields (status, assignee, close reason) apart: neither
  writer can change the other's fields (MA002). A late extension never undoes
  a review, and a review never edits evidence. An escalated alert cannot be
  assigned again; it can be closed only while it has no live STR (MA007,
  from `00002`), that is after its STR was rejected or withdrawn. The engine
  still adds evidence to it.
- Closing needs a reason **code** (false positive, explained by profile,
  duplicate, low risk). There is no free text, so nothing personal can be
  typed into the alert store. A narrative belongs in the case file (P5.6).
- `aml.alert_history` is written by a `SECURITY DEFINER` trigger on every
  change, with the transaction's service and actor. The app role cannot
  insert into it, and nobody can change or delete it (MA004). Alerts and
  movements are never deleted: AML records are kept at least five years.
- Staff actions (assign, close, escalate) and staff reads (list, get) are
  written to the hash-chained audit log (`audit.SQL("aml")`) in the same
  transaction.

## Staff API

`AmlService` has ListAlerts (filters: statuses, rule, customer, assignee;
keyset paging, newest first), GetAlert (with history), AssignAlert (default
assignee: the caller), CloseAlert (reason required) and EscalateAlert.

- Policy: only `console` may call these RPCs. Every other service is refused
  with `RPC_NOT_ALLOWED`, including `api`, so no customer-facing path reaches
  an alert (tipping-off).
- Within the console, the actor must be `user:<id>`. A customer or system
  actor gets `STAFF_ONLY`.
- Maker-checker is not required for alerts; STR approval has it (below).
- The STR RPCs (DraftStr, GetStr, ListStrs, ApproveStr, RejectStr,
  WithdrawStr, ExportStr) have the same policy: console only, staff only.
  `TestStrOverGRPC` calls every one of them from every other service and
  as a customer and a system actor through the real server, and checks the
  refusal; `TestPolicyCoversEveryRPC` fails if a new RPC has no row.

## STR cases (P5.6)

An analyst drafts a suspicious transaction report from an escalated alert;
a compliance officer who did not draft it approves or rejects it; an
approved report is exported as a goAML-style file
(`internal/aml/goaml`, docs/design/goaml-export.md).

| From | Action | Who | To |
|---|---|---|---|
| (alert escalated, no live STR) | DraftStr | staff (`user:`) | drafted |
| drafted | ApproveStr | compliance officer, not the drafter | approved |
| drafted | RejectStr (reason code) | compliance officer, not the drafter | rejected |
| drafted | WithdrawStr (reason code) | the drafter | withdrawn |
| approved | WithdrawStr (reason code) | compliance officer | withdrawn |
| approved | ExportStr (first) | compliance officer | exported |
| exported | ExportStr (again, same bytes) | compliance officer | exported |

rejected, withdrawn and exported are final; anything else is refused. A
drafted, approved or exported case is "live": at most one per alert
(a unique partial index), and while one exists the alert cannot be closed.

- **Enforced in the database.** The triggers on `aml.strs` and
  `aml.str_exports` are the state machine. Who drafted, approved, decided
  and exported, and when, are set by the triggers from the transaction's
  identity; the app role can write only the content columns on insert and
  `state`/`end_reason` on update. So a direct `UPDATE` by the app role is
  held to the same rules (`TestStrSchemaRefuses`). SQLSTATEs: MA006 state
  or field change, MA007 live STR, MA008 separation of duties, MA009 not a
  compliance officer, MA010 export differs.
- **Evidence** is the alert's movement ids, copied into the case at draft
  with the alert's reason. The engine may keep extending the alert; the
  case does not move. The report is built once at draft (placeholder entity
  and date), so evidence that cannot be reported (a movement not in AED)
  fails then, naming the field, not the value.
- **Export** builds the report from the case, its movements and the
  configured reporting entity (`GOAML_RENTITY_ID`; unset, export is refused).
  The submission date is the approval time, so every export is the same
  bytes. Each export is recorded with the SHA-256 and length of the file;
  a later export whose hash differs from the first is refused (MA010). The
  XML itself is not stored.
- **Parties are references.** The AML store holds no names and no IBANs, so
  our side is written as the ledger account id with the customer id as the
  client number, and the other side as the reference payments recorded
  (`UNKNOWN` if none) at institution `UNRESOLVED`. Resolving them to names
  and masked IBANs before filing is the console's job (P6), with its own
  PII access; the file as exported here is not fileable as is.
- **Audit.** The triggers write every change (`str.drafted`, `.approved`,
  `.rejected`, `.withdrawn`, `.exported`, `.export_recorded`) to the
  hash-chained audit log; the store writes the reads (`str.viewed`,
  `str.listed`). Details are ids, states, codes and the hash, never the
  narrative.
- **The narrative** is the only free text in the AML store: 1 to 3000
  characters, newline and tab the only control characters. It is never
  logged or audited (`TestStrOverGRPC` and `TestStrLifecycle` look for a
  name from it in the logs and the audit log), and the reader role cannot
  select the column.

### Who may approve

Kong checks staff roles per route (`docs/runbooks/edge.md`) and passes the
backend only `x-mizan-actor: user:<keycloak id>`, not the roles. The
backend therefore cannot see whether the caller is a compliance officer.
The decision here is a register in the AML database,
`aml.compliance_officers`, that only the owner writes (an operator, by a
reviewed migration or runbook) and the triggers read:

```sql
-- as mizan_aml_owner
INSERT INTO aml.compliance_officers (actor) VALUES ('user:<keycloak id>');
UPDATE aml.compliance_officers SET revoked_at = now() WHERE actor = 'user:<keycloak id>';
```

A migration leaves the register empty. On the local stack only, `make up`
adds the demo user `compliance1` (`make demo-officer`) and compose sets a
made-up reporting entity id (`GOAML_RENTITY_ID`, 1001), so a report can be
approved and exported in a demo. Both are demo data, not a real officer or a
real FIU registration, and the four-eyes rule is unchanged: the drafter still
cannot approve.

Gaps, stated plainly: the register must be kept in step with Keycloak by
hand; and there is no Kong route to `AmlService` yet. When one is added,
the STR decision RPCs should also require the `compliance-officer` role at
the edge, as `staff-screening-resolve` does, so the check is made twice.
As everywhere in Mizan, the database trusts the actor the service sets from
the console's header; the console's mTLS certificate is what makes that
header believable.

## Roles and data

The roles follow the other services: owner, app, reader, auditor, migrate and
app_login (`06-aml-roles.sql`). Every table holds ids, amounts, codes and rule
numbers, so the reader sees all of them. The auditor also sees the inbox and
the audit log. The end-to-end test generates a synthetic population, then
searches every AML table and every log line for every customer, payee and
counterparty name in it.

## Not done here

- STR: resolving parties to names and masked IBANs, and filing with the
  FIU. The console screens and the staff API's role table for the STR RPCs
  (behind Kong) are built (PR #151). The triage agent's draft (PR #156) is
  advisory and stored apart ([aml-triage.md](aml-triage.md)); nothing calls
  DraftStr from it. ListStrs returns at most 200, unpaged.

- Payments publishes `payment.settled` (PR #182), and compose runs its
  outbox publisher, so in the local stack AML reads the events payments
  itself published.
- Card events (phase 7) would map to the same movement shape (channel `card`).
- Replaying late movements, engine snapshots, and running more than one
  engine efficiently.
- Recording on an alert which rule settings it was raised under (proposal
  under "Rule settings"), and raising alerts for the past when a threshold
  is loosened.
- Wiring: done. The compose service (profile `events`, PR #183), the
  `06-aml-roles.sql` init script, goose `migrate` targets for
  `migrations/aml`, and `make sqlc-check` (every `sqlcgen` folder). The
  triage worker runs in compose too (profile `ai`, PR #201).
