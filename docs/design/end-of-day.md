# End of day

**Status:** proposed · task P8.1 · code: `internal/eod`, `cmd/eod` ·
run log: `migrations/eod`, `deploy/postgres/init/07-eod-roles.sql`

End of day for business date D is a DAG of steps. Each step is idempotent
where its effect lives. A run log records which steps are done, so a rerun
after a crash skips them and picks up the rest. A lease on D means only one
orchestrator runs D at a time.

## What already happens inside the ledger

The ledger binary runs its own background jobs (`internal/ledger/worker`):
the business-day close at a cut-off in Asia/Dubai (`DAY_CLOSE_CUTOFF`, or
`DAY_CLOSE_EVERY` for demos, or `Manual` with `DAY_CLOSE_MANUAL=true`, where
only `CloseBusinessDay` closes a day), which calls
`ledger.close_business_day()`. That call seals the day, opens D+1 and then
signs the seal through OpenBao. The jobs also void expired holds and fold
hot-account deltas. None of this is an RPC. The orchestrator does not do the
ledger's work again. It sequences the work around the ledger's work, waits
for it, and checks that it happened.

## The DAG

```
open-day ─┬─ product ─┐
          └─ holds ───┴─ close ─┬─ seal ───────┐
                                ├─ reconcile ──┼─ report
                                └─ statements ─┘   (last business day of the month only)
```

| Step | Does | Waits (NotYet) | Fails permanently |
|---|---|---|---|
| `open-day` | checks that D is the ledger's open day, or is already closed | | the ledger has not reached D yet |
| `product` | product engine `RunDay(D)`: accruals, payouts, Murabaha (`cmd/eod`: PRODUCT_BOOK_FILE) | | D was closed before the engine ran for it |
| `holds` | checks that the ledger's hold-expiry job has voided every hold expired by now | expired holds still outstanding | |
| `close` | closes D through a `DayCloser`, or waits for the ledger's cut-off | D not closed yet | D unknown to the ledger |
| `seal` | checks that D's seal is signed | signature missing | D not closed |
| `reconcile` | camt.053 reconciliation for D, breaks to suspense (`cmd/eod`: RECON_DATABASE_URL) | | |
| `statements` | the month's statements for every customer account, written to a directory | the month is not over in Dubai yet | the statement does not tie out to the ledger |
| `report` | a JSON summary of every step's outcome and the gaps | | |

Steps with no dependency between them run at the same time: `product` and
`holds`, then `seal`, `reconcile` and `statements`.

**Order of product and close.** The prompt order was "close, then product".
The DAG puts the product engine **before** the close. The ledger dates every
posting with its open day, and the caller cannot choose the date. The engine
for D posts entries dated D, and it reads everything before D, which is final
once D-1 has closed (product-engine.md, "Business date"). If it ran after the
close, its postings would be dated D+1. The engine refuses that
(`ErrBusinessDate`), and the `product` step refuses even earlier. Statements
depend on both `close` and `product`, so the month's last postings,
including the Wakala payout, are in them.

**Placeholders.** If no product runner, reconciler or statements writer is
wired in, the step finishes with an outcome that starts `NOT BUILT:`. The
DAG treats it as done, so its dependents run. The report lists it under
`not_built`, so the gap is always visible. `cmd/eod` wires in what its
environment configures:

- **Close.** With the `eod` certificate (`EOD_TLS_CERT_FILE`,
  `EOD_TLS_KEY_FILE`; CA `TLS_CA_FILE`) the close step calls the ledger's
  `CloseBusinessDay(date)`, which closes the date only if it is the open day
  and answers success for a day already closed. `TLS_CERT_FILE` stays the
  `statements` certificate, which may not close. Without the `eod`
  certificate eod logs it and the close step waits for the ledger's own
  cut-off.
- **Product.** With `PRODUCT_BOOK_FILE` (the engine's own configuration, as
  `cmd/product`; the engine has no database) and the `product` certificate
  (`PRODUCT_TLS_CERT_FILE`, `PRODUCT_TLS_KEY_FILE`; optional
  `SUPPLIER_ACCOUNT_CODE`) the product step runs `Engine.RunDay(D)`. Without
  `PRODUCT_BOOK_FILE` it reports `NOT BUILT: products not configured`.
- **Reconciliation.** With `RECON_DATABASE_URL` and its companions (see the
  `cmd/eod` package comment) the reconcile step reconciles the closed date
  and proposes a suspense posting for each break, which staff approve.
  Without it, `NOT BUILT: reconciliation not configured`.

A setting that is half given (a book without the product certificate, one
`EOD_TLS_*` file without the other) fails the run rather than doing less
than it says.

**In compose** (`make up`) eod is configured with all three. The ledger runs
the `Manual` schedule (`LEDGER_DAY_CLOSE_MANUAL=true`, the default), so eod's
close is the only one and nothing closes D under the product step. Without
a wall-clock cut-off the ledger lets `CloseBusinessDay` close an open day
dated after today in Asia/Dubai (with a cut-off it refuses: a day is never
closed before it has begun), so business dates run ahead of the calendar as
eod closes them. The product step runs over the book `PRODUCT_BOOK` names,
by default `deploy/product/book.json` with no contracts: the engine runs and
posts nothing, and the step reports what it did rather than `NOT BUILT`.
`make smoke` points it at a book with one Wakala savings contract and checks
the accrual eod posts for D (docs/runbooks/services.md).

## Run log

The run log is a Postgres database of its own, `eod`, owned by the
orchestrator's service identity `eod` (ADR-007). The bootstrap is
`07-eod-roles.sql`, which creates the database with `\gexec` so that
`01-databases.sql` stays unchanged. The schema is `migrations/eod/00001`.

- `eod.runs`: one row per business date. It holds the lease
  (`lease_owner`, `lease_until`) and `completed_at`.
- `eod.steps`: one row per (date, step). It holds the `state` (pending,
  running, done, failed), `attempts`, `started_at`/`ended_at`, `last_error`,
  `permanent` (the failure needs an operator), `outcome` and `manual`.
- `eod.audit_log`: the shared hash-chained audit log
  (`internal/platform/audit`). It records operator overrides with the actor,
  the reason and the earlier state.

The app role may SELECT, INSERT and UPDATE the run log. It may never DELETE
from it or change the audit log.

**Why a table, and not the ledger's idempotency keys.** The keys are the
product engine's run log, and correctly so: "accrued D for contract A" is
true exactly when the key exists, atomically with the money. The
orchestrator is a different case:

1. Most of its steps post nothing. Holds, close, seal, statements and the
   report leave no key behind.
2. It needs a lease, and the ledger has nowhere to keep one.
3. It needs a place for operator overrides.

The run log never holds money or balances. It only records which steps are
known to be done. If a step is done but the log does not say so (a crash
between the work and the write), the step runs again, and its own
idempotency makes that harmless.

**Lease.** `Acquire` runs `UPDATE eod.runs SET lease_owner = me, lease_until
= now() + ttl WHERE free OR mine OR expired`, using the database's clock so
that every orchestrator sees the same time. The lease lasts 60 s and is
renewed every 20 s. Before every step write, the orchestrator takes `SELECT …
FOR SHARE` on the run row and checks that it still holds the lease, all in
one transaction. A takeover updates that row, so it waits for any write in
flight. Once the takeover is done, every write from the stale holder is
refused (`ErrLeaseLost`), and the stale holder stops its run. The lease fences
only the log. It cannot stop a stalled process from finishing an RPC it had
already sent. That is one more reason every step must be idempotent.

**Restart.** The orchestrator reads the log only after it has the lease.
Steps marked done are skipped. A step left `running` belongs to a dead run,
so it is treated as pending and runs again. A transient failure that ran out
of attempts is tried again by the next run. A permanent failure is not.

## Failure policy

- **Transient** (any error not marked otherwise): the step is retried with
  doubling backoff (2 s, then up to 2 min), at most 5 attempts per run. After
  that it is recorded `failed`, not permanent, and the next run tries again.
- **Permanent** (`eod.Permanent(err)`, or a panic): the step is recorded
  `failed` with `permanent = true` and is not retried. Its dependents are
  **blocked**: they stay pending and are never skipped. Independent branches
  carry on. For example, if `reconcile` fails permanently, `seal` and
  `statements` still finish.
- **Waiting** (`eod.NotYet`): the step is waiting for something outside it,
  such as the ledger's cut-off, the hold-expiry job, the seal signature or
  Dubai midnight. Waiting is not a failed attempt. It is bounded by `MaxWait`
  (12 h per run), and after that the step is recorded as a transient failure.
- **Operator**: `eod rerun -date D -step S -actor user:<id> -reason …` puts
  a step back to pending. `eod mark-done …` records it as done without
  running it (`manual = true`, and the outcome names the actor and the
  reason). Both are refused while a lease is live, and both lock the run row
  so that no orchestrator can take the lease in the middle. Each writes an
  audit row in the same transaction, as service `eod` with the staff actor.
  A rerun leaves dependents that are already done untouched. Rerun them too
  if they must see the new result.

## Running it

```
EOD_DATABASE_URL_FILE=… LEDGER_DATABASE_URL_FILE=… LEDGER_ADDR=ledger:9090 \
TLS_CERT_FILE=statements.crt TLS_KEY_FILE=… TLS_CA_FILE=… \
  eod run -date open -statements-dir /archive/statements
eod status -date 2026-02-28
eod mark-done -date 2026-02-28 -step reconcile -actor user:ops-17 -reason "camt.053 checked by hand, INC-311"
```

`run` prints the report as JSON and exits non-zero unless every step is
done. Without a ledger close RPC, start it before the ledger's cut-off
(for example at 17:30 for an 18:00 cut-off). The product step must finish
while D is still open, and the close step then waits for the cut-off.

## What was tested

`go test -race ./internal/eod/... ./cmd/eod/...`:

- a full run through the real plan with fake ledger, product and statements;
  a second run does nothing;
- a crash after every step, both after its work but before the log write and
  right after the log write (16 cases). Each time a second orchestrator is
  refused while the dead one's lease is live, then finishes the date. The
  ledger closes exactly one day, every posting key and statement file lands
  once, and every step logged done before the crash runs once;
- two orchestrators racing: one runs, the other gets `ErrLeaseHeld`. Against
  Postgres, eight race and exactly one wins;
- a permanent failure blocks its dependents only. A plain rerun does not
  retry it. An operator rerun (audited) lets the run finish;
- transient retries with backoff, giving up after `MaxAttempts`, then retried
  by the next run;
- month end adds statements (and leap years are handled);
- mark-done is validated (staff actor, reason), refused under a live lease,
  audited, and unblocks dependents;
- a stale orchestrator whose lease was taken over stops and records nothing;
- **with the real ledger in process** (gRPC over mutual TLS with
  `LedgerPolicy()`, its `CloseBusinessDay` job with a seal signer, its
  hold-expiry job, and the statements generator as `statements`): 30 and 31
  January 2026, a profit accrual posted as `product` each day, and a hold
  that expires before the close. The orchestrator dies the moment the ledger
  closes 31 January. The rerun does not close 1 February. Both seals are
  signed, there are exactly two accruals and no hold is left unvoided.
  January's statements verify and match the ledger. An operator rerun of
  `statements` (audited) keeps the files that are already there.

`make prove` runs two scenarios over the real services, with seals signed and
verified through a real OpenBao ([proof-harness.md](proof-harness.md)):
p8-4-eod-crash-rerun kills the orchestrator after every step, and p8-midnight
closes a day with outbound payments in flight. (The `go test` run above signs
with an in-memory HMAC signer.)

### A payment in flight across the close

An outbound payment's hold has no expiry, so neither the ledger's hold-expiry
job nor the `holds` step touches it: the step waits only for holds already
past their expiry. The day closes with the hold open, and D's seal covers the
hold. When the rail's answer arrives, or recovery finds it out, the ledger
settles or voids the hold on the day that is open then, D+1. Nothing is added
to D. A payment the rail settled on D and the ledger on D+1 is a break in
both days' reconciliation, by design ([reconciliation.md](reconciliation.md),
decision 2).

## Ledger API changes needed (not made here)

The orchestrator stands in for these with `PGLedgerView`, which is read-only
SQL as a member of `mizan_ledger_reader`. That is a second service reading
the ledger's database, and it should go once these RPCs exist.

```proto
service LedgerService {
  // The business day: the open one, or a given date. Read-only.
  rpc GetBusinessDay(GetBusinessDayRequest) returns (BusinessDay);
  // Close the open day, only if it is business_date. Idempotent: if that
  // date is already closed, returns it as it is. FAILED_PRECONDITION
  // (DAY_NOT_OPEN) if the open day is earlier than business_date.
  rpc CloseBusinessDay(CloseBusinessDayRequest) returns (BusinessDay);
  // Customer accounts with entries dated on or before through, paged by id.
  rpc ListAccounts(ListAccountsRequest) returns (ListAccountsResponse);
}

message GetBusinessDayRequest {
  google.type.Date business_date = 1; // unset: the open day
}
message CloseBusinessDayRequest {
  google.type.Date business_date = 1; // required
}
message BusinessDay {
  google.type.Date business_date = 1;
  BusinessDayStatus status = 2;        // OPEN, CLOSED
  google.protobuf.Timestamp opened_at = 3;
  google.protobuf.Timestamp closed_at = 4;
  bool seal_signed = 5;
  int64 unresolved_expired_holds = 6;  // holds past expires_at, not yet voided
}
enum BusinessDayStatus {
  BUSINESS_DAY_STATUS_UNSPECIFIED = 0;
  BUSINESS_DAY_STATUS_OPEN = 1;
  BUSINESS_DAY_STATUS_CLOSED = 2;
}
message ListAccountsRequest {
  AccountClass account_class = 1;
  google.type.Date active_through = 2;
  int32 page_size = 3;
  string page_token = 4;
}
message ListAccountsResponse {
  repeated Account accounts = 1;
  string next_page_token = 2;
}
```

`CloseBusinessDay` must take the date. `close_business_day()` closes
whatever day is open, so a close triggered by "no date" races the ledger's
own cut-off and could close D+1. The worker already has
`closeIfStillOpen(want)`. The RPC is that call plus the seal signing, inside
the ledger. With it, run the ledger with a `Manual` schedule
(`DAY_CLOSE_MANUAL=true`) in a deployment where the orchestrator owns the
close, as compose does.

Policy change (`internal/ledger/service/authz.go`): a new service `eod`
gets `GetBusinessDay`, `CloseBusinessDay` and `ListAccounts` only. It cannot
post. `GetBusinessDay` should also go to `product`, which asked for it
(product-engine.md). `statements` could use `ListAccounts`, but it does not
need it: the orchestrator passes it the list.

## Decisions for review

1. **Product before close** in one date's DAG (see above), and not "close,
   then product".
2. **Its own `eod` database and roles**, created by `07-eod-roles.sql`
   rather than by adding a line to `01-databases.sql`.
3. **Placeholders count as done** and are reported as `NOT BUILT`. The
   alternative is to fail, which would block the report every day until
   the reconciler and the product engine are configured.
4. **Read the ledger's database as a reader** until the RPCs exist. The
   login, a member of `mizan_ledger_reader`, is created per environment and
   not by this change.
5. **Seal is required by default.** `-skip-seal` is for a ledger without
   OpenBao, and the outcome says that the seal is not signed.
6. **Statements carry no IBAN and no holder name.** The ledger has neither,
   and the customers service is not called here. Files are
   `<month>-<account>.json/.txt`, the same names `cmd/statements` uses.
7. **The audit reason is free text** written by staff. It is stored as
   typed. Like every audit detail, it must not carry customer PII.
8. **"Every calendar day is a business day"** (`EveryDay`), because that is
   how the ledger opens days. A holiday calendar would plug in through
   `Calendar`.
