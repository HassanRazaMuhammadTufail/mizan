# Staff API (P6.3)

The staff API is the operations console's backend. It sits behind Kong's
staff plane (`staff.localhost`) and in front of the customers, payments,
ledger and AML services. Contract: `proto/mizan/staff/v1/staff.proto`. Code:
`internal/staffapi`, `cmd/staffapi`. Task #51.

```
console (P6.4) --Keycloak token--> Kong (staff plane) --mTLS as "console"--> staffapi --mTLS as "staffapi"--> customers / payments / ledger / aml
                                    checks token, coarse role,                re-verifies token,          x-mizan-actor: user:<sub>
                                    strips x-mizan-*, sets actor              role table per RPC
```

## Why a separate service

Until #136, Kong routed staff calls straight to the customers service's
console RPCs with the `console` client certificate. That had three gaps the
staff API closes:

1. **Nobody behind Kong verifies the person.** ADR-007 says every service
   that acts on a person's token verifies it again. Backends trust
   `x-mizan-actor` because the caller's certificate may assert it; if Kong's
   `console` key leaks, anyone can act as any member of staff. The staff API
   verifies the token itself and takes the person only from it.
2. **Roles are coarse.** Kong's Lua checks one role list per route. The staff
   API has one row per RPC, plus a per-kind maker rule for change requests.
3. **One front door for staff.** Payments and ledger reads need a backend
   that can call them; Kong would need a route and an upstream identity for
   each. The staff API is that one place, with one audit line per call.

## Authentication, in order

Every unary call passes through `Guard.Unary` before any handler runs:

| Step | Refusal |
|---|---|
| The RPC has a row in the role table | `PERMISSION_DENIED` |
| The caller's verified client certificate names an allowed service (`STAFF_ALLOWED_CALLERS`, default `console`, Kong's staff identity) | no cert: TLS handshake fails; other service: `PERMISSION_DENIED` |
| Exactly one `authorization: Bearer <token>` | `UNAUTHENTICATED` |
| The token verifies (below) | `UNAUTHENTICATED` |
| If `x-mizan-actor` is present, it is exactly `user:<token sub>` | `UNAUTHENTICATED` |
| At least one of the token's realm roles is in the RPC's row | `PERMISSION_DENIED` |

Streaming calls are refused (there are none). There is no gRPC health or
reflection service: health is on the HTTP port (`/healthz`, `/readyz`).
Requests are limited to 64 KB, as at Kong.

Token verification (`Verifier.Verify`), standard library only, no JWKS fetch:

- compact JWS, at most 8 KB, unpadded base64url only;
- header `alg` exactly `RS256` (so `none`, `HS256` with the public key as
  secret, and every other algorithm are refused); no `jku`, `jwk`, `x5u`,
  `x5c` or `crit`;
- RSA PKCS#1 v1.5 SHA-256 signature against the pinned realm key
  (`STAFF_TOKEN_KEY_FILE`, the same `.secrets/keycloak_realm_rsa.pub` Kong
  pins), at least 2048 bits; the payload is only parsed after the signature
  checks;
- `iss` exactly `STAFF_TOKEN_ISSUER`; `aud` (string or array) contains
  `mizan-staff-api`; `typ` is `Bearer` (an access token, not an ID or refresh
  token);
- `exp` and `iat` present; not expired; not issued in the future; `nbf` if
  present; `exp - iat` at most 5 minutes (`STAFF_TOKEN_MAX_LIFETIME`, at most
  15m), so a correctly signed but long-lived token is refused; 30 s leeway
  for clock skew;
- `sub` matches `[A-Za-z0-9_.-]{1,64}`, the shape backends accept in
  `user:<id>`.

Why not trust Kong's check: Kong's `jwt` plugin and Lua already check most
of this. Doing it again is the point (defence in depth, ADR-007): the staff
API's own check is what makes a leaked `console` key insufficient.

## Role table

Deny by default. `StaffPolicy()` in `internal/staffapi/policy.go`; the test
`TestRoleMatrix` has the same table written out separately and calls every
RPC with every role (and with `default-roles-mizan-staff`, which grants
nothing).

| RPC | Backend | analyst | compliance-officer | operations | supervisor |
|---|---|:-:|:-:|:-:|:-:|
| GetCustomer (masked) | customers | x | x | x | x |
| GetKycStatus | customers | x | x | x | x |
| GetCustomerLimits | customers | x | x | x | x |
| ListScreeningCases (sanctions queue) | customers | x | x | - | x |
| ResolveScreeningMatch (confirm = freeze) | customers | - | x | - | - |
| ApproveScreeningDismissal | customers | - | x | - | x |
| RequestCustomerChange (maker) | customers | - | x* | x* | - |
| ApproveCustomerChange (checker) | customers | - | - | - | x |
| RejectCustomerChange (checker) | customers | - | - | - | x |
| ListCustomerChanges (approvals queue) | customers | - | x | x | x |
| GetPayment | payments | x | x | x | x |
| ListPayments | payments | x | x | x | x |
| GetAccount (balance, status) | ledger | x | x | x | x |
| ListEntries | ledger | x | x | x | x |
| ListAlerts (AML alert queue) | aml | x | x | - | x |
| GetAlert (with history) | aml | x | x | - | x |
| AssignAlert | aml | x | x | - | x |
| CloseAlert (reason code) | aml | x | x | - | x |
| EscalateAlert | aml | x | x | - | x |
| GetTriageDraft (the agent's advisory draft) | aml | x | x | - | x |
| DraftStr | aml | x | x | - | - |
| GetStr | aml | x+ | x | - | - |
| ListStrs | aml | x+ | x | - | - |
| ApproveStr | aml | - | x | - | - |
| RejectStr (reason code) | aml | - | x | - | - |
| WithdrawStr (reason code) | aml | x | x | - | - |
| ExportStr (goAML XML) | aml | - | x | - | - |

\* by kind (`MakerRoles`): operations requests limit overrides, tier changes
and contact changes; compliance requests freeze lifts and EDD clears. Only a
supervisor approves or rejects, so every change takes two people in two
roles. The customers service separately refuses the maker as checker
(`SAME_MAKER_AND_CHECKER`), which matters because nothing stops one Keycloak
user from holding two roles in a future realm.

\+ only the STRs the person drafted (`StrReaders`, below).

Choices worth a second look:

- Operations cannot see the sanctions queue (tipping-off risk; it has no
  decision to make there). (Kong's old `staff-read` route let every staff
  role list screening cases; it is gone since #136.)
- Compliance cannot approve customer changes, only a supervisor can. The
  approval RPC carries only a change id, so a per-kind checker rule would
  need a lookup the customers contract does not offer (no GetCustomerChange).
- Analysts read payments and ledger entries (investigations). Nobody gets
  RevealCustomerPii (below).
- Operations has no AML row (tipping-off: it talks to customers and has no
  AML decision to make). Supervisors work the alert queue (assign, close,
  escalate) but see no STR (ADR-007: reports are the compliance role's).

## AML alerts and STRs

The AML RPCs pass `mizan.aml.v1` messages through unchanged: ids, amounts,
codes and times, never names. The AML service is the one that enforces the
STR workflow (`docs/design/aml.md`, "STR cases"); the staff API adds the
role check in front of it, so the STR decisions are checked twice:

- **Approve, reject, export**: the `compliance-officer` role here; the AML
  service then refuses the drafter (`SEPARATION_OF_DUTIES`) and anyone not
  in its register `aml.compliance_officers` (`NOT_COMPLIANCE_OFFICER`). The
  register is kept by hand in step with Keycloak, so a person with the
  role but not in the register is refused there, and the reverse here.
- **Draft**: analysts and compliance officers. **Withdraw**: the same; the
  AML service lets only the drafter withdraw a draft, and only a registered
  compliance officer withdraw an approved report.
- **Reading STRs (`StrReaders`)**: ADR-007 keeps reports to the compliance
  role, but the analyst who drafted one needs to see it (and withdraw it).
  So a caller without `compliance-officer` gets from ListStrs only the cases
  they drafted, and from GetStr of someone else's case the same
  `NOT_FOUND` / `aml.mizan` / `STR_NOT_FOUND` as for a case that does not
  exist (the audit line has `refusal: str drafted by someone else`). The
  filter runs on the AML service's page of at most 200, so an analyst may
  not see an old draft of theirs behind 200 newer ones; the AML contract
  has no `drafted_by` filter.
- **The narrative** (DraftStr) and **the XML** (ExportStr) are never logged:
  the audit line has the alert or STR id only
  (`TestStrAuditHasNoNarrativeOrReport`).
- **The triage agent's draft** (GetTriageDraft, P5.4) is passed on as the
  AML service returns it, its `stale` flag included. "No draft yet" keeps
  the AML service's `NOT_FOUND` / `TRIAGE_DRAFT_NOT_FOUND`, which the console
  shows as "No agent draft"; any other refusal is shown as a refusal. The
  AML service audits the read (`TestTriageDraftIsPassedOn`).

## Calling the backends

Each handler calls one backend RPC with a fresh outgoing metadata set:
`x-mizan-actor: user:<sub>` and Kong's `x-correlation-id` (if it is a short
`[A-Za-z0-9-]` value). Nothing else from the incoming call is forwarded, the
token included; when backends start verifying tokens themselves, forwarding
`authorization` is a one-line change in `Server.outgoing`. Each call has a
10 s deadline (`BACKEND_TIMEOUT`).

The staff API presents its own certificate, CN `staffapi`, to every backend.

Backend errors: a refusal (`INVALID_ARGUMENT`, `NOT_FOUND`,
`FAILED_PRECONDITION`, `PERMISSION_DENIED`, `ALREADY_EXISTS`...) is passed on
with its message and `google.rpc.ErrorInfo`, so the console can branch on the
reason (for example `SAME_MAKER_AND_CHECKER`; through Kong the reason
arrives in the message, below). `UNAUTHENTICATED`, `UNKNOWN`,
`INTERNAL` and `DATA_LOSS` become `INTERNAL "internal error"`: they mean the
staff API is misconfigured, not that the person erred. `UNAVAILABLE`,
`DEADLINE_EXCEEDED` and `CANCELED` keep their code with a generic message
(no host names).

### Errors: the reason in `grpc-message`

Every error the staff API returns that carries a `google.rpc.ErrorInfo`
(passed on from a backend, or its own, such as `STR_NOT_FOUND`) also carries
the reason at the start of the status message, in one fixed form:

```
grpc-message: <REASON>: <message>      (or just <REASON> if the message is empty)
```

`<REASON>` is the ErrorInfo `reason`, matching `^[A-Z][A-Z0-9_]{0,63}$`,
followed by a colon and one space. A reason that does not match is not
copied; a message that already starts with `<REASON>: ` is left alone. The
details stay on the status for gRPC callers. One interceptor
(`reasonInMessage` in `internal/staffapi/server.go`, outermost in the chain)
does it for every RPC; the audit line still sees the error as the handler
returned it.

Why: Kong 3.9's `grpc-web` plugin drops `grpc-status-details-bin` from the
trailer frame it writes, so a browser never sees the details. The console
(`toUiError` in `console/src/api/client.ts`) reads the reason from the
details when they are there and otherwise from the message, and shows the
message without the prefix. This replaced a Lua `body_filter` on Kong's
gRPC-Web route that rebuilt the trailer frame.

Nothing new reaches the browser: the reason is a code (ErrorInfo metadata is
never copied), and the message is the one that was already sent.

Idempotency keys of `RequestCustomerChange` are scoped by calling service in
the customers service, and every person now calls as `staffapi`. Customers
also checks that a replay comes from the same actor, so two people using the
same key get `IDEMPOTENCY_KEY_REUSED`, never each other's request. The
console should use fresh UUIDs.

## Audit

One JSON line per call (`"msg":"staff call"`), success or refusal, through
the platform logger (which masks sensitive keys as a safety net):

| Field | Value |
|---|---|
| `rpc` | full method name |
| `code` | gRPC code returned |
| `actor` | `user:<sub>` (only when the token verified) |
| `roles`, `granted_by` | all realm roles in the token; the ones that allowed this RPC |
| `client_id` | the token's `azp` |
| `target` | `customer_id`, `case_id`, `change_id`, `payment_id`, `account_id`, `alert_id`, `str_id`, whichever the request has (ids only, at most 64 characters) |
| `correlation_id` | Kong's |
| `refusal` | why it was refused, e.g. `token: expired`, `x-mizan-actor does not match the token`, `no role allows this rpc` (WARN level) |
| `duration_ms` | |

Never logged: request bodies (contact details, limit amounts, reason codes,
STR narratives), responses (masked names, the goAML XML), the token. `TestAuditLineHasNoPII` sends a contact
change with a full mobile number and email and checks neither appears, nor
the token or its signature.

## Fronted and not built

Fronted: everything in the role table, all existing backend RPCs on develop
that the `console` identity (or a read-only identity) is meant to use.

Not built, because no backend offers it on develop:

- **Account freezes outside sanctions**: a freeze happens today only through
  `ResolveScreeningMatch` (CONFIRM) and is lifted through a `FREEZE_LIFT`
  change request, both fronted. The ledger's `RequestAccountChange` /
  `ApproveAccountChange` are the customers service's alone, and an ad-hoc
  operational freeze is not modelled.
- **Manual postings and reversals with maker-checker** (ADR-007 table): the
  ledger's `Post` / `Reverse` have no maker-checker for people.
- **RevealCustomerPii**: deliberately left out of this version. It needs a
  purpose and a case reference from the console, a role decision (probably
  compliance only), and a decision on whether full PII may transit a BFF at
  all. The customers service audits every reveal.

## Running it

```
STAFF_TOKEN_ISSUER=https://localhost:8543/realms/mizan-staff
STAFF_TOKEN_KEY_FILE=/run/secrets/keycloak_realm_rsa.pub
CUSTOMERS_ADDR=customers:9090 PAYMENTS_ADDR=payments:9090 LEDGER_ADDR=ledger:9090 AML_ADDR=aml:9090
TLS_CERT_FILE=/certs/staffapi.crt TLS_KEY_FILE=/certs/staffapi.key TLS_CA_FILE=/certs/ca.crt
```

The full list is in `cmd/staffapi/main.go`. In the stack (#136): the compose
service `staffapi` (profile `edge`, `make edge-up`), the `staffapi`
certificate from `make certs`, and Kong's staff plane, which routes every
`mizan.staff.v1.StaffService` call (gRPC, and gRPC-Web under `/api` for the
console) to `staffapi:9090` as `console` and nothing to the services
directly (`docs/runbooks/edge.md`). `make edge-check` proves the path.

The services allow `staffapi` next to `console` on the rows it fronts
(#175; GetTriageDraft with #156):

| Service | Rows that allow `staffapi` |
|---|---|
| customers | GetCustomer, GetKycStatus, GetCustomerLimits, ListScreeningCases, ResolveScreeningMatch, ApproveScreeningDismissal, Request/Approve/Reject/ListCustomerChanges (not RevealCustomerPii) |
| payments | GetPayment, ListPayments |
| ledger | GetAccount, ListEntries |
| aml | ListAlerts, GetAlert, AssignAlert, CloseAlert, EscalateAlert, GetTriageDraft, and the seven STR RPCs |

`make console-e2e` (#53) drives the main staff path through this service in
Chromium against the real stack: GetCustomer, GetKycStatus,
GetCustomerLimits, ListCustomerChanges, RequestCustomerChange (operations),
ListPayments (analyst), ApproveCustomerChange (supervisor), and
ApproveCustomerChange refused by the role table for an analyst
(`PERMISSION_DENIED`, `permission denied`). A second test drives the AML
calls: ListAlerts, GetAlert, GetTriageDraft, AssignAlert, EscalateAlert,
DraftStr, ListStrs and GetStr (analyst), ApproveStr and ExportStr
(compliance), and the refusals of ListAlerts and GetAlert for operations and
of ApproveStr and ExportStr for the analyst who drafted. See
`docs/runbooks/edge.md`.
