# Reconciliation: the rail, payments and the ledger

**Status:** proposed, for review at the phase 3 gate · task P3.9 (#33)

This note covers `internal/recon`, `cmd/recon`, the recon database
(`migrations/recon/00001_recon_schema.sql`,
`deploy/postgres/init/10-recon-roles.sql`) and what reconciliation needs from
the ledger, payments, the rail and the end-of-day orchestrator.

## What is matched

For a closed business date D, three sources are read and joined by UETR:

| Source | Read how | What is used |
|---|---|---|
| The rail's camt.053 for D | `GET /v1/camt053?account=<IBAN>&date=D`, mutual TLS as Mizan's participant, one statement per configured account | each entry's UETR, amount, currency, credit/debit; the statement must be for the account and day asked, every entry must carry a UETR, and opening + entries must equal closing, or the run fails |
| Payments records | the payments database as a member of `mizan_payments_reader` (masked columns only) | id, kind, state, UETR, amount, currency, the original of a return |
| The ledger | `GetBusinessDay` (D must be closed), `GetAccount` (the configured account must be an asset settlement account), `ListEntries` on it | each transaction dated D: its id, code, `external_ref` (payments sets the payment id) and net effect on the account |

Signs are Mizan's: money in is positive. A rail credit to a Mizan account is
in; the settlement account is an asset, so a ledger debit on it is in. Holds
(`pending`) move no money and are left out; voids have no entries.

A ledger posting is tied to a UETR through its `external_ref`: the payment
with that id, or, for a `return` payment, the payment it returns. Every UETR
seen on the rail or reached from a posting becomes one item; a posting that
reaches no outbound or inbound payment is its own item.

## Taxonomy

| Item | Rail (D) | Payment | Ledger (D) | Break? | Typical cause |
|---|---|---|---|---|---|
| `matched` | net = ledger net, gross in the payment's direction = payment amount | outbound / inbound | net = rail net | no | |
| `returned_pair` | credit and debit with the same UETR, net 0 (or one leg, when the return falls on another day) | inbound `rejected` (decision 33: not posted), or outbound `returned` with its return | none (inbound), or out + return, net 0 | no | an inbound payment Mizan returned; an outbound payment the other bank returned the same day |
| `amount_mismatch` | some | some | some | yes | rail net ≠ ledger net, the rail amount ≠ the payment amount, or currencies differ |
| `missing_payment` | entries | no row with the UETR | (cannot be linked) | yes | missed inbound: the rail does not retry callbacks (payments' 500, or a 400 for a message the rail settled) |
| `missing_on_rail` | nothing | the payment | a posting | yes | the ledger moved money for a payment the rail did not settle that day |
| `missing_posting` | entries | the payment | nothing | yes | inbound stored but not credited (payments decision 41), an outbound whose ACSC was lost, a return the rail booked that payments refused (decision 43), a timing difference across the cut-off |
| `ledger_without_payment` | – | no outbound/inbound payment | a posting | yes | anything else touching the rail settlement account |

The checks run in this order, so each item has exactly one type: no payment →
`missing_payment`; nothing on the rail → `missing_on_rail`; more than one
currency → `amount_mismatch`; no posting → `returned_pair` if it is a returned
inbound pair, else `missing_posting`; nets differ or the payment amount
differs → `amount_mismatch`; net zero → `returned_pair`; else `matched`.

## Report

`Match` is pure and the report has no clock in it: items are sorted (type,
UETR, ledger transaction ids), maps are encoded with sorted keys, so the same
facts always give the same bytes and the same sha256. It carries the date,
the settlement account id, the number of statements read, per-currency totals
for the rail and the ledger (entries, in, out, net), counts per type, and
every item with ids, codes and amounts only. No IBAN, name, end-to-end id or
remittance text is in it, nor in the breaks, the audit log or the logs (the
statements' account IBANs appear in errors masked, `AE07****3456`).

`Reconcile` (eod's interface) returns one line: `reconciled D: n matched, n
returned pairs, n breaks (type n, …); report vN sha256 <16 hex>`.

## State

Reconciliation has its own database (`recon`, ADR-007), because breaks have a
life after the run: staff explain and resolve them, and that must be audited.

- `recon.reports`: one row per distinct report of a date, version 1, 2, …;
  the exact bytes and their sha256 (checked by the database). A re-run that
  produces the same sha256 writes nothing: **idempotent per D**. Append-only,
  even for the owner.
- `recon.breaks`: one row per (date, type, subject) — subject is the UETR, or
  the ledger transaction id for `ledger_without_payment`. What a break is
  (type, ids, amounts, first version) never changes (trigger MR001). Status:

| From | To | Who |
|---|---|---|
| `open` | `explained`, `resolved` | staff (`user:<id>`), with a reason |
| `explained` | `resolved`, `open` | staff, with a reason |
| `open`, `explained` | `cleared` | the reconciler (`system:recon`): a later report of the same date no longer has it |
| `cleared` | `open` | the reconciler: a later report has it again |
| `resolved` | – | final |

  A break that changes type on a re-run (say a missed inbound stored late:
  `missing_payment` → `missing_posting`) clears the old row and opens a new
  one. A resolved break seen again keeps its status (its `last_version`
  moves). Breaks are never deleted.
- `recon.audit_log` (`audit.SQL("recon")`): `break.opened`, `break.cleared`,
  `break.reopened` by `system:recon`; `break.explained`, `break.resolved`,
  `break.reopened` by staff with the reason and the former status. Reasons are
  1–200 characters of plain text, ids not personal data.

Roles mirror eod: `mizan_recon_owner`, `_app`, `_auditor`, `_migrate`,
`_app_login`. The app inserts reports and breaks and updates only
`last_version` and the status columns; it never deletes. Save takes a
per-date advisory lock, so two runs of one date serialise.

## Running it

- `cmd/recon run -date D` (prints the report JSON), `show -date D`,
  `explain|resolve|reopen -id <break> -actor user:<id> -reason TEXT`.
  Configuration is in the command's package comment.
- `recon.Reconciler` implements `eod.Reconciler`. A date the ledger has not
  closed is `NotYet` (polled); a date it never opened, or an unusable
  statement, is permanent; breaks are a result, not a failure: the step is
  done and the breaks wait for staff.

## Needed elsewhere (not made here)

1. **Ledger policy** (`internal/ledger/service/authz.go`): a `recon` caller,
   read-only, in three rows, plus the table in the comment:

   ```go
   recon = "recon"
   ledgerv1.LedgerService_GetAccount_FullMethodName:     {payments, customers, product, aml, statements, recon, prove},
   ledgerv1.LedgerService_ListEntries_FullMethodName:    {payments, product, aml, statements, recon, prove},
   ledgerv1.LedgerService_GetBusinessDay_FullMethodName: {product, statements, eod, recon, prove},
   ```

   and a `recon` certificate in `scripts/certs.sh`. The integration test runs
   the real ledger with exactly these rows added.
2. **The rail** (`internal/rail`): a participant-wide statement. The
   simulator serves camt.053 per IBAN and only to the IBAN's owning bank, so
   reconciliation can only read accounts it is told about. Outbound payments
   all debit the originator IBAN (payments decision 23), but an inbound one
   lands on a customer's IBAN; a missed inbound to an IBAN not in
   `RAIL_STATEMENT_ACCOUNTS` is invisible, which is the very case reconciling
   is for. Proposed: `GET /v1/camt053?date=D` with no `account` returns one
   statement of every booking on accounts the caller owns (the participant's
   settlement position, as a real scheme's camt.053 to a bank is), with the
   participant BIC as the account. `RailStatements` would then call it once
   when no accounts are configured. Second, a read-only certificate name per
   participant (e.g. `Participant.StatementReaders []string`) allowed only
   `GET /v1/camt053`, so recon does not present the payments certificate,
   which can also send money.
3. **Payments**: a read RPC to replace the database read, policy `{recon}`:

   ```proto
   rpc ListPaymentsForReconciliation(ListPaymentsForReconciliationRequest) returns (ListPaymentsForReconciliationResponse);
   message ListPaymentsForReconciliationRequest { repeated string uetrs = 1; repeated string payment_ids = 2; }
   message ReconPayment { string id = 1; string kind = 2; string state = 3; string uetr = 4;
     string currency = 5; int64 amount_minor = 6; string original_payment_id = 7; }
   message ListPaymentsForReconciliationResponse { repeated ReconPayment payments = 1; }
   ```

   Same semantics as `PGPayments.Lookup` (the payments, their originals, their
   returns). Until then a recon login that is a member of
   `mizan_payments_reader` is created per environment.
4. **eod wiring** (`cmd/eod/main.go`): build a `recon.Reconciler` (the same
   configuration as `cmd/recon run`) and set `eod.Config.Reconciler`; drop
   "reconciliation (P3.9) is not wired in" from its comment and
   docs/design/end-of-day.md.
5. **Compose and `make migrate`**: the recon database, its migrate login and
   secrets, like eod's.

## Decisions for review

1. **Join ledger to payments by `external_ref` (the payment id)**, not by
   `ledger_txn_id`: it also covers the suspense posting of a held inbound
   payment (P3.6) and the return posting, and it needs no payments change.
2. **Per-date, no carry-over.** A transfer the rail settles on D and the
   ledger posts on D+1 (cut-off skew, or recovery after midnight) is
   `missing_posting` on D and `missing_on_rail` on D+1; staff explain both.
   Pairing across days automatically is left for when it is seen in practice.
3. **A return on a later day than the transfer** is reconciled on each day
   by itself: an outbound payment's return leg alone (rail in, ledger
   `payment_return` in) is `matched` when the two agree, and its amount is
   not compared with the original (partial returns); an inbound payment
   Mizan rejected shows one leg per day and each day is a `returned_pair`.
   A credit on D whose return Mizan never sent would still read as a
   returned pair on D; payments' `inbound_returns` (P3.6) owns that.
4. **Payment state is not compared** beyond the returned-inbound rule: a
   matched item whose payment is still `unknown` would be matched. Payments'
   recovery owns that state.
5. **Recon reads the payments database directly** as `mizan_payments_reader`
   (as eod reads the ledger) until the RPC above exists.
6. **Raw pgx, no sqlc** for recon's own store, like eod: a handful of
   queries; `sqlc.yaml` is unchanged.
7. **Breaks are results.** The eod step succeeds with breaks; a failure means
   reconciliation could not be done (ledger, rail, statement that does not
   add up).
8. **The first values of a break are kept**; the latest report has the
   current ones. A break whose amounts change but not its type keeps its row.
9. **Tests write payments rows past the payments triggers**
   (`session_replication_role = replica`, superuser, test only); the CHECK
   constraints still hold. The ledger postings and rail transfers are real.
