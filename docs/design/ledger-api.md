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

Every rule the database enforces (ML001 to ML017) becomes a gRPC status, with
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
}
```

Every money request carries `idempotency_key`, `code`, `description`,
`external_ref` and `counterparty_ref`. Balances on hot internal accounts lag
by up to one worker cycle; `GetAccount` returns `balance_as_of` so callers
can see that.

Day close, hold expiry and the hot-account worker are **not** RPCs. They run
inside the ledger binary as background workers (P1.7 and P1.8).
