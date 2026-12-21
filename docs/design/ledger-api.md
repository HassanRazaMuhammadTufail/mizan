# Ledger API v1

**Status:** accepted 2026-12-20, all five recommendations · task P1.4

The ledger's gRPC contract, `proto/mizan/ledger/v1`. Only other services call
it, over mutual TLS. Kong never exposes it. Five decisions shape it; each has
a recommendation and its trade-off.

## Decision 1: one RPC per kind of transaction, or one generic RPC

The schema has four kinds: `posted`, `pending` (a hold), `post_pending` (settle
a hold, fully or partly) and `void_pending` (release a hold).

- **A. Generic** `PostTransaction(kind, code, entries[], pending_id, ...)`,
  like TigerBeetle's flags. One RPC, but every caller must know which fields
  go with which kind, and the errors for one kind leak into all.
- **B. One RPC per kind (recommended):** `Post`, `CreateHold`, `SettleHold`,
  `VoidHold`. Each request carries only the fields its kind allows (a void has
  no entries; a settle names the hold and the amount), so wrong combinations
  cannot even be expressed. It's four thin wrappers over the same database path.

## Decision 2: replays

Same `idempotency_key` from the same service:

- **Same request:** return the original result, marked `replayed = true`, and
  write nothing.
- **Different request:** refuse with `ALREADY_EXISTS`, reason
  `IDEMPOTENCY_KEY_REUSED`. The schema already stores `request_hash`.
  **Recommended:** a SHA-256 of the request's canonical protobuf encoding,
  with the key and trace fields left out.

## Decision 3: how money is written

- **Recommended:** `int64 amount_minor` plus a `string currency` (ISO 4217) on
  every entry, matching the schema exactly. A shared `Money` message would mean
  nothing new here; `google.type.Money` splits amounts into units and nanos,
  which invites rounding.

## Decision 4: errors

Every rule the database enforces (ML001 to ML023) becomes a gRPC status, with
a `google.rpc.ErrorInfo` whose `reason` names the rule and whose domain is
`ledger.mizan`. Callers branch on `reason`, never on message text.

| Rule | gRPC code | Reason |
|---|---|---|
| Insufficient funds, over a limit | FAILED_PRECONDITION | `INSUFFICIENT_FUNDS` |
| Account frozen, debit-blocked or closed | FAILED_PRECONDITION | `ACCOUNT_NOT_ACTIVE` |
| Hold expired, already resolved, not a hold | FAILED_PRECONDITION | `HOLD_NOT_OPEN` |
| Unbalanced, wrong currency, too few entries | INVALID_ARGUMENT | `UNBALANCED` / `CURRENCY_MISMATCH` |
| Code not allowed for this service, kind or account class | PERMISSION_DENIED | `CODE_NOT_ALLOWED` |
| Unknown account or hold | NOT_FOUND | `ACCOUNT_NOT_FOUND` / `HOLD_NOT_FOUND` |
| Business day closing | UNAVAILABLE | `DAY_CLOSING` (safe to retry with the same key) |
| Same person approving their own change | PERMISSION_DENIED | `SAME_MAKER_AND_CHECKER` |
| Closing a date after the open day | FAILED_PRECONDITION | `DAY_NOT_OPEN` |
| A business day the ledger never opened | NOT_FOUND | `BUSINESS_DAY_NOT_FOUND` |
| Approving a cancelled or expired change | FAILED_PRECONDITION | `CHANGE_CANCELLED` / `CHANGE_EXPIRED` |
| Cancelling another service's change | PERMISSION_DENIED | `NOT_REQUESTER` |

## Decision 5: who is calling

- **The service** comes from the client certificate's name (mTLS, task P1.10),
  never from the request. The ledger sets it as `mizan.service`.
- **The person or job** comes from the `x-mizan-actor` metadata header (for
  example `customer:<id>`, `staff:<id>` or `system:eod`), which the calling
  service sets.
- **Recommended for now:** the ledger trusts the actor its authenticated
  caller asserts. In phase 6, staff actions carry a signed Keycloak token, and
  the ledger verifies it for maker-checker approvals, so a compromised service
  cannot forge an approver.

## The service, in short

```proto
service LedgerService {
  // Accounts
  rpc OpenAccount(OpenAccountRequest) returns (Account);
  rpc GetAccount(GetAccountRequest) returns (Account);          // balances: posted, pending, available
  rpc ListEntries(ListEntriesRequest) returns (ListEntriesResponse); // paged, newest first

  // Money
  rpc Post(PostRequest) returns (Transaction);                  // kind posted
  rpc CreateHold(CreateHoldRequest) returns (Transaction);      // kind pending, with expires_at
  rpc SettleHold(SettleHoldRequest) returns (Transaction);      // full or partial amount
  rpc VoidHold(VoidHoldRequest) returns (Transaction);
  rpc Reverse(ReverseRequest) returns (Transaction);            // mirror of a posted transaction

  // Account changes: freezes, limits (maker-checker)
  rpc RequestAccountChange(RequestAccountChangeRequest) returns (AccountChange);
  rpc ApproveAccountChange(ApproveAccountChangeRequest) returns (AccountChange);
  rpc CancelAccountChange(CancelAccountChangeRequest) returns (AccountChange);  // requester's service only

  // Business days and the account list (end of day)
  rpc GetBusinessDay(GetBusinessDayRequest) returns (BusinessDay);     // the open day, or a date
  rpc CloseBusinessDay(CloseBusinessDayRequest) returns (BusinessDay); // only the named open day
  rpc ListAccounts(ListAccountsRequest) returns (ListAccountsResponse); // no balances, paged by id
}
```

Every money request carries `idempotency_key`, `code`, `description`,
`external_ref` and `counterparty_ref`. Balances on hot internal accounts lag
by up to one worker cycle; `GetAccount` returns `balance_as_of` so callers
can see that.

Hold expiry and the hot-account worker are **not** RPCs. They run inside the
ledger binary as background workers (P1.7 and P1.8). The day close is both: a
worker on a schedule, and `CloseBusinessDay` for a deployment where the
end-of-day orchestrator owns the close (run the ledger with a manual
schedule there).

## Additions: business day, account list, cancelling changes

Issues #126 and #121; migration `00003_day_close_and_change_expiry.sql`. All
additive: no field, RPC or enum value changed meaning.

**`GetBusinessDay(business_date?)`** returns the open day when the date is
unset: status, opened and closed times, whether the seal is signed, and
`unresolved_expired_holds`, the holds past `expires_at` and still unresolved
(as of the close for a closed day, as of now for the open one, by the
condition `expire_holds()` uses). An unknown date is `BUSINESS_DAY_NOT_FOUND`.

**`CloseBusinessDay(business_date)`** must name the day. `close_business_day()`
closes whatever day is open, so a dateless close racing the ledger's own
cut-off could close D+1. The new `ledger.close_business_date(d)` decides
under the exclusive business-day lock: d open, close it; d closed, return it
(idempotent); d after the open day, `DAY_NOT_OPEN` (ML018); never opened,
`BUSINESS_DAY_NOT_FOUND` (ML019). The day-close worker's `closeIfStillOpen`
now calls the same function (`store.CloseBusinessDate`), so the RPC and the
worker share one decision. The service also refuses a date after today in
Asia/Dubai (`INVALID_REQUEST`) before reaching the database: on the evening of
D, after D's cut-off, D+1 is open and must not be closed early. If a sealer is
set (`Service.SetSealer`), the seal is signed before the call returns;
otherwise, or if signing fails, the day-close job signs it on its next tick and
the response says `seal_signed = false`. The close is audited under the
caller's identity (`eod/system:eod`).

**`ListAccounts(account_class?, active_through?, page)`** returns accounts in
id order with id, code, type, class, currency, customer id, product, status
and reason. Balances are not read. `active_through` keeps accounts with an
entry dated on or before that day. The page token is bound to the filters.

**Cancelling and expiring changes.** `account_change_requests` gains
`expires_at`, by default seven days after the request by the ledger clock
(requests waiting when 00003 runs expire seven days after it). Cancelling
adds a row to the append-only `account_change_cancellations` (who, why,
when). Neither updates a request row. An approval is refused for a cancelled
(ML020) or expired (ML021) request by `approve_account_change` and by a
trigger on the approvals table, which catches any insert. Cancel and approve
both lock the request row first, so when they race exactly one wins. Only the
service that filed the request may cancel it (ML022), with any actor,
including a system one: customers cancels when its own lift is rejected or
expires. Cancelling twice returns the first cancellation; an expired request
can still be cancelled; an approved one cannot (ML023,
`CHANGE_ALREADY_APPROVED`). `AccountChange` now carries `state` (pending,
applied, cancelled, expired), `expires_at` and the cancellation. Expiry is
computed when read: there is no sweep.

**Policy.** A new service `eod` (certificate in `scripts/certs.sh`) may call
`GetBusinessDay`, `CloseBusinessDay` and `ListAccounts` only. `product` and
`statements` may call `GetBusinessDay`, `statements` also `ListAccounts`, and
`customers` `CancelAccountChange`. The table is in
`internal/ledger/service/authz.go`.

Later, reconciliation (issue #141): a service `recon` may call
`GetAccount`, `ListEntries`, `GetBusinessDay`, `Post` and `Reverse` only.
The database allows it one code, `recon_suspense` (migration 00005), posted,
on settlement and suspense accounts; the same migration opens
`suspense:recon:AED`. See docs/design/reconciliation.md.

### Decisions for review

1. **The close decision lives in the database** (`close_business_date`), not
   in Go, so every closer, present and future, gets the same rule under the
   same lock.
2. **"Future" is judged by the service's clock in Asia/Dubai**, not the
   database's. With the demo `Every` schedule the open day can run ahead of
   the calendar; such a day cannot be closed through the RPC.
3. **Seven days** is the default expiry, matching nothing in particular;
   customers' own request expiry is the natural value to align with. There is
   no per-request expiry field in the API yet.
4. **Signing failure does not fail the close.** The day is closed either way,
   and the orchestrator's seal step checks `seal_signed`.
5. **`cmd/ledger` calls `SetSealer`** with the same OpenBao sealer as the
   day-close job. Without OpenBao there is no sealer: the RPC answers
   `seal_signed=false` and nothing signs the seal.
6. **Hand-written SQL for 00003 objects** in `internal/ledger/store/days.go`:
   `sqlc.yaml` reads only 00001 for the ledger. Pointing it at
   `migrations/ledger` would move those queries into sqlc.
