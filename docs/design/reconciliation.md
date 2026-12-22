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
| Payments records | the payments API, `ListPaymentsForReconciliation` (policy `{recon}`, mutual TLS with the `recon` certificate), asked for the UETRs on the statements and the `external_ref`s of the postings | id, kind, state, UETR, amount, currency, the original of a return |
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
| `missing_posting` | entries | the payment | nothing | yes | inbound stored but not credited yet (a dependency down, or crediting not configured: payments decision 41), an outbound whose ACSC was lost, a return the rail booked that payments refused (decision 43), a timing difference across the cut-off |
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

## Breaks to suspense (P8.2, #61)

A break with a money difference leaves the ledger's settlement account
disagreeing with the rail. Until staff find the cause, the difference is
moved to the suspense account, under maker-checker, so the settlement
account equals the rail's position again. `internal/recon/suspense.go`,
`migrations/recon/00002_suspense.sql`, `cmd/recon suspense ...`.

**What is posted.** For every break type the amount is the break's own
*rail net less ledger net* (Mizan's sign: money in is positive), in the
break's currency:

| Break | Rail | Ledger | Amount | Posting (code `recon_suspense`) | Why |
|---|---|---|---|---|---|
| `amount_mismatch` | +500.00 | +50.00 | +450.00 | Dr settlement / Cr suspense | the ledger credited less than the rail settled |
| `missing_payment` | +33.00 | 0 | +33.00 | Dr settlement / Cr suspense | money arrived that no payment explains |
| `missing_posting` | +80.00 | 0 | +80.00 | Dr settlement / Cr suspense | money arrived (or left) and was not posted |
| `missing_on_rail` | 0 | −60.00 | +60.00 | Dr settlement / Cr suspense | the ledger moved money the rail did not |
| `ledger_without_payment` | 0 | +12.00 | −12.00 | Cr settlement / Dr suspense | a posting on the account the rail never saw |

A negative amount reverses the sides. One rule for all five keeps the
invariant simple: after a date's items are posted, the settlement account's
balance moves by exactly the rail's net. An `amount_mismatch` whose nets agree
(only the payment's amount or currency differs) moves no money and gets no
item. A break in another currency than the suspense account's is left to
staff (no item).

**Lifecycle.** `recon.suspense_items`, one live item per break:

| From | To | Who | Ledger |
|---|---|---|---|
| – | `proposed` | the reconciler (`system:recon`, in `Sync`) or staff | – |
| `proposed` | `approved` | staff, not the proposer, with a reason | `Post`, key `recon-suspense:<date>:<break id>:<seq>` |
| `approved` | `posted` | (the approval, or `Sync` after a crash) | the transaction id is stored |
| `proposed` | `rejected` | staff, not the proposer, with a reason | – |
| `proposed` | `withdrawn` | the break was resolved or cleared first | – |
| `posted` | `cleared` | the break was resolved (staff) or cleared (a re-run) | `Reverse`, key `recon-suspense-clear:<date>:<break id>:<seq>` |

- **Maker-checker** is checked three times: in Go (`ErrSelfApproval`), by a
  CHECK (`decided_by <> proposed_by`, `decided_by` must be `user:`), and by
  the trigger (MR003), which also holds the edges, makes what an item is
  immutable, keeps fields once set, and requires the amount, currency and
  date to be the break's own. The app cannot delete.
- **Idempotent.** The ledger answers a repeated key with the original
  transaction, so an approval retried, two processes posting the same item,
  or a crash between the ledger call and recon's update, post once. `seq`
  counts the break's proposals: a proposal after a rejection, or after the
  break was cleared and reopened, has a new key and never replays an old
  posting.
- **Clearing.** When a break is resolved (`recon resolve`, then `recon
  suspense clear -break`, or the next `Sync`) or cleared by a re-run (a late
  payment record changes its type), its live item is closed: a proposal is
  withdrawn, an approved item is posted then reversed, a posted item is
  reversed. A cleared break's successor (for example `missing_payment` →
  `missing_posting`) is proposed afresh and needs its own approval.
- **Sync** (`Suspense.Sync`, `recon suspense sync -date D`): propose the
  date's open/explained breaks that have a difference, no live item and no
  rejected one; post approved items not yet posted (any date); close live
  items of resolved or cleared breaks (any date). With
  `Reconciler.Suspense` set, eod's reconcile step runs it after each
  reconciliation and appends `suspense: n proposed, n posted, n withdrawn,
  n cleared` to its outcome.
- **The next day's match.** A suspense posting is on the settlement account
  but is not a rail movement: `Match` leaves `recon_suspense` postings out of
  the items and the ledger totals and reports them as `suspense` totals, so
  they never become `ledger_without_payment` breaks.
- **Ageing** (`Suspense.Ageing`, `recon suspense ageing -as-of D
  -flag-after N`): live items (proposed, approved, posted) with their age in
  days since the break's business date, bucketed `0-1`, `2-7`, `8-30`,
  `31-90`, `90+`, with per-currency net and gross per bucket; items older
  than N days (default 7) are flagged `overdue`.
- **Audit**: `suspense.proposed`, `.approved`, `.rejected`, `.posted`,
  `.withdrawn`, `.cleared`, subject `<date>/<item id>`, with the break id,
  amount, actor, reason and ledger transaction ids. No personal data.

## Running it

- `cmd/recon run -date D` (prints the report JSON), `show -date D`,
  `explain|resolve|reopen -id <break> -actor user:<id> -reason TEXT`.
  Configuration is in the command's package comment.
- `cmd/recon suspense propose|approve|reject|clear|sync|list|ageing`, see
  "Breaks to suspense"; approve, clear and sync call the ledger as `recon`.
- `recon.Reconciler` implements `eod.Reconciler`. A date the ledger has not
  closed is `NotYet` (polled); a date it never opened, or an unusable
  statement, is permanent; breaks are a result, not a failure: the step is
  done and the breaks wait for staff.

## Needed elsewhere (not made here)

Status (issue #141): items 1, 4, 6, 7 and 8 are done (ledger migration
00005, the `recon` policy rows, the `recon` certificate, `cmd/eod` building
the reconciler and its suspense from `RECON_*`;
`cmd/eod/recon_integration_test.go` runs end of day with it against the
real ledger). Items 2, 3 and 5 (rail, payments, compose and `make migrate`)
remain open.

1. **Done.** **Ledger policy** (`internal/ledger/service/authz.go`): a `recon` caller,
   read-only, in three rows, plus the table in the comment:

   ```go
   recon = "recon"
   ledgerv1.LedgerService_GetAccount_FullMethodName:     {payments, customers, product, aml, statements, recon, prove},
   ledgerv1.LedgerService_ListEntries_FullMethodName:    {payments, product, aml, statements, recon, prove},
   ledgerv1.LedgerService_GetBusinessDay_FullMethodName: {product, statements, eod, recon, prove},
   ```

   and a `recon` certificate in `scripts/certs.sh`. The integration test runs
   the real ledger with exactly these rows added.
2. **The rail** (`internal/rail`): **done** (issue #141 item 2). The simulator
   used to serve camt.053 per IBAN, so reconciliation could only read accounts
   it was told about, and an inbound payment to a Mizan IBAN not in
   `RAIL_STATEMENT_ACCOUNTS` was invisible, which is the very case reconciling
   is for. Now:
   - `GET /v1/camt053?date=D` with no `account` returns one statement of every
     booking on every account the caller's bank owns (outbound debits, inbound
     credits to any IBAN, returns both ways), the participant's settlement
     position as a scheme's camt.053 to a bank is. The account is the BIC
     (`Acct/Id/Othr/Id`; `iso20022.Statement.AccountOther`), not an IBAN. A
     statement has one currency: `&currency=AED` picks it, and is required
     only if the bank has activity in several (400 otherwise). No activity at
     all is 404, which recon reads as an empty statement.
   - A read-only identity: `Participant.StatementReaders` (JSON
     `statement_readers`) lists certificate names that act for the bank but may
     only `GET /v1/camt053`. The rail enforces it as an allowlist before routing
     (anything else, including a path added later, is 403), so the reader can
     not submit a pacs.008, return a pacs.004 or otherwise move money. A reader
     name must be a service name that is not itself a participant and is the
     reader of one bank only; `deploy/rail/participants.json` gives Mizan
     `["recon"]`.
   - Decision: reuse the `recon` certificate (added to `scripts/certs.sh`, one
     identity per service as for ledger, eod and the rest) rather than mint a
     separate "statement" one. recon already presents it to the ledger, so
     recon holds one credential, and the rail's policy, not another
     certificate, is what makes it read-only. Reconciliation's rail cert
     (`RAIL_TLS_*`) is therefore the `recon` one; the payments certificate is
     not needed and its behaviour is unchanged.
   - `RailStatements` calls the participant-wide endpoint once when
     `RAIL_STATEMENT_ACCOUNTS` is unset (the default; currency
     `RAIL_STATEMENT_CURRENCY`, default AED). Setting accounts keeps the
     per-account mode as a fallback; it still has the blind spot above.
3. **Payments**: **done** (issue #141 item 3). Reconciliation reads payments
   through `PaymentService.ListPaymentsForReconciliation`, whose policy row
   is `{recon}` alone (not `prove`, `api`, `console`/staffapi or anyone
   else; `internal/mtlsmatrix` pins it):
   - Request: `uetrs` and `payment_ids` (each at most 500; ids that are not
     UUIDs are skipped, as a ledger `external_ref` may be anything), a page
     size (default 200, at most 500) and a page token. Response: the payments
     with those UETRs or ids, the payments those return and the returns of
     those payments (the same set `PGPayments.Lookup` read), in id order,
     keyset-paged on the id, so pages neither skip nor repeat a payment.
   - `ReconPayment` is only what matching and a staff follow-up need: id,
     kind, state, amount, currency, UETR, end-to-end id, the original of a
     return, the ledger hold, transaction, void and suspense ids, created
     and first-settled times. No name, IBAN (not even masked: matching joins
     on the UETR, never the counterparty), BIC, customer, account, payee,
     reason or remittance text. A test reflects over the message to keep it
     so.
   - `recon.GRPCPayments` sends the keys in chunks of 500, reads each to its
     last page and keeps a payment once.
   - Decision: **keys, not a business date.** The brief for item 3 asked for
     a request by business date. Payments does not know the ledger's
     business date: a payment carries wall-clock `created_at` and event
     times, and the ledger dates a posting with its open day, which differs
     across the cut-off (eod closes after midnight; Dubai is UTC+4) and in
     every test that pins the business date. A wall-clock window would turn
     those into false `missing_payment` breaks, and would miss the original
     of a return made days later, which the match needs to find the UETR.
     Recording the ledger's effective date on each payment would fix that
     but needs a payments migration and ledger contract change; until then
     the keys reconciliation already holds for the date (the statement's
     UETRs, the postings' references) define "the date's payments" exactly,
     and the report is byte-identical to the database read's.
   - Reconciliation has no payments database access any more:
     `cmd/recon` reads `PAYMENTS_ADDR` / `PAYMENTS_SERVER_NAME` (default
     `payments`) and the same `recon` certificate as for the ledger, and
     refuses to start if `PAYMENTS_DATABASE_URL(_FILE)` is still set.
     `PGPayments` is gone. There was no recon login or grant in
     `deploy/postgres/init` to drop (the per-environment
     `mizan_payments_reader` login this note asked for is no longer needed;
     do not create it); the integration test's `recon_payments_reader` login
     is replaced by the payments service's own app login.
4. **Done.** **eod wiring** (`cmd/eod/main.go`): build a `recon.Reconciler` (the same
   configuration as `cmd/recon run`) and set `eod.Config.Reconciler`; drop
   "reconciliation (P3.9) is not wired in" from its comment and
   docs/design/end-of-day.md.
5. **Compose and `make migrate`**: the recon database, its migrate login and
   secrets, like eod's.

6. **Done** (with `suspense:recon:AED`, item 8, in the same migration). **Ledger code and policy for suspense** (P8.2). A migration
   `migrations/ledger/00005_recon_suspense.sql`:

   ```sql
   -- +goose Up
   -- +goose StatementBegin
   DO $$
   BEGIN
     IF current_user <> 'mizan_ledger_owner' THEN
       RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
     END IF;
   END $$;
   -- +goose StatementEnd
   INSERT INTO ledger.txn_codes VALUES
    ('recon_suspense', 'Reconciliation break moved to suspense by maker-checker, or its reversal when the break is resolved', '{recon}', '{posted}', '{settlement,suspense}');
   -- +goose Down
   DELETE FROM ledger.txn_codes WHERE code = 'recon_suspense';
   ```

   and two more policy rows for `recon` (with the three reads above), plus
   the table in the comment:

   ```go
   ledgerv1.LedgerService_Post_FullMethodName:    {payments, cards, product, recon, prove},
   ledgerv1.LedgerService_Reverse_FullMethodName: {payments, cards, recon, prove},
   ```

   The database keeps recon to `recon_suspense` on settlement and suspense
   accounts only. The integration test applies exactly this row
   (`pendingSuspenseCode`, `ON CONFLICT DO NOTHING`) and these policy rows.
7. **Done.** **eod wiring for suspense** (`cmd/eod/main.go`): with item 4, also set
   `Reconciler.Suspense = &recon.Suspense{Pool: <recon pool>, Ledger:
   <ledger client as recon>, SettlementAccountID, SuspenseAccountID,
   Currency: "AED"}` from `SUSPENSE_ACCOUNT_ID`. No new eod step: the
   reconcile step's outcome carries the suspense line, and a ledger failure
   in Sync fails the step for a retry (Run is idempotent). A separate
   `suspense` step after `reconcile` would need a new step name and plan
   edge in `internal/eod/steps.go`; not needed now.
8. **Done** (opened by migration 00005, like the accounts 00001 seeds; its id goes in `SUSPENSE_ACCOUNT_ID`). **Bank set-up**: open the suspense account the items post to (the seeded
   `suspense:AED` is shared with payments' held inbound payments and
   chargebacks; a dedicated `suspense:recon:AED`, liability, class suspense,
   keeps recon's items apart) and configure its id.

## Decisions for review

1. **Join ledger to payments by `external_ref` (the payment id)**, not by
   `ledger_txn_id`: it also covers the suspense posting of a held inbound
   payment (P3.6) and the return posting, and it needs no payments change.
2. **Per-date, no carry-over.** A transfer the rail settles on D and the
   ledger posts on D+1 (cut-off skew, or recovery after midnight) is
   `missing_posting` on D and `missing_on_rail` on D+1; staff explain both.
   Pairing across days automatically is left for when it is seen in practice.
   `make prove`'s p8-midnight asserts exactly this
   ([proof-harness.md](proof-harness.md)).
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
5. **Recon reads payments through the payments API** (`ListPaymentsForReconciliation`,
   "Needed elsewhere" 3); it had read the database as `mizan_payments_reader`
   until that RPC existed.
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
10. **One rule for every break type** (rail net less ledger net), including
    `missing_on_rail` and `ledger_without_payment`: the purpose is that the
    settlement account equals the rail; which side is wrong is what staff
    find out. An `amount_mismatch` with equal nets moves nothing.
11. **The reconciler is a maker.** `Sync` proposes as `system:recon`; any
    staff user may then check it. Staff may also propose (after a
    rejection); then a second staff user must check. A fully human maker
    would mean nothing is proposed without a person.
12. **Clearing is not maker-checked.** It only reverses an approved
    posting, and its trigger (a staff resolution, itself audited, or the
    reconciler finding the break gone) is the control. A resolution by one
    person therefore moves money back; if that is not acceptable, clearing
    can go through the same propose/approve gate.
13. **The amount is the break's first values.** A break whose nets change
    without its type changing keeps its row (decision 8), so its item keeps
    the first difference; staff resolve it and re-propose if needed.
14. **Cross-day timing pairs** (decision 2): a `missing_posting` on D whose
    posting lands on D+1 shows as `missing_on_rail` on D+1. Either approve
    both items (they net to zero in suspense) or resolve both (both
    reversed); approving one and resolving the other double counts. Staff
    guidance, not code, until pairing across days exists.
15. **Postings are dated the ledger's open day** (D+1, since D is closed):
    the settlement account matches the rail at the end of D+1's run, and
    `Match` leaves those postings out of D+1's items.
16. **Ageing counts days since the break's business date**, not since the
    posting, and includes proposals not yet approved: an unapproved
    difference is as unexplained as a posted one.
