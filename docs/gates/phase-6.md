# Phase 6 gate: Console and Kong

**Gate verdict: NOT PASSED.** Kong, Keycloak and the staff API are merged.
Kong and Keycloak are checked by a script that CI does not run. The staff API
fronts 14 customers, payments and ledger RPCs and is not in compose (PR #183,
open, adds it). The
console and its AML screens (#148, #151) and the wiring that routes Kong's
staff traffic through the staff API (#174) are in open pull requests. There is
no browser test. A harness scenario for the staff API's role table is in PR
#181 (open).

Last verified: 2026-12-21, against `develop` at `46225da`. Code, test names
and the runbook were read on that commit. `make prove` on that commit has no
phase 6 scenario, and `make edge-check` was not re-run for this document. Results for
open pull requests are as their descriptions report them.

Tasks: P6.1 to P6.6 (issues #49 to #54). Runbook:
[edge.md](../runbooks/edge.md). Design: [staff-api.md](../design/staff-api.md).

## The demo, as the plan states it

Log in as a compliance officer, approve a report; call the public API through
Kong with a client key and a customer token.

On `develop` there is no console, so the first half cannot run. The second
half runs against an echo server in `make edge-check`, not against the real
customers and payments services.

## Gate criteria

ADR-008 phase 6 evidence: negative API tests (no auth, rate limit, malformed,
no stack trace); maker-checker in the browser.

| Criterion | Status | Evidence |
|---|---|---|
| Kong DB-less: routes, client keys, customer JWT, rate limits, request limits, no internal errors leaked (P6.1) | MET on develop (PR #124), checked by script | `deploy/kong/kong.yml`; `make edge-check` (`deploy/kong/check.sh`, 42 checks per the runbook) covers no credentials, wrong key, forged and expired tokens, `alg: none`, header forgery, 413 on a 100 KB body, per-consumer rate limit, no `Server` or `X-Kong-*` header. CI does not run `make edge-check` |
| Keycloak for staff, roles for analyst, compliance officer, operations, supervisor (P6.2) | MET on develop (PR #124) | `deploy/keycloak/mizan-staff-realm.json`; `make edge-check` staff-plane checks (password without TOTP refused, token lifetime, analyst refused a compliance decision, wrong audience and issuer refused) |
| Staff API: re-verifies the staff token, role table, audited (P6.3) | PARTIAL on develop (PRs #137, #175) | `internal/staffapi`: `TestVerifyRefuses`, `TestRefusedTokensAndSpoofing`, `TestRoleMatrix`, `TestOnlyKongsIdentityMayCall`, `TestAuditLineHasNoPII`, `TestDialReconnectsAfterRestart`. It fronts 14 RPCs: 10 customers staff RPCs, two payments reads, two ledger reads. The backends accept `staffapi` on those rows and on the AML alert and STR RPCs (PR #175; `mtlsmatrix` `TestStaffAPIRows`), but the staff API does not yet front AML (PR #151, open). Operational freezes and manual postings are not fronted. `cmd/staffapi` is not in compose on `develop`; PR #183 (open) adds it to the `edge` profile |
| Harness scenario for phase 6: the staff API's role table | NOT BUILT on develop; MET in PR #181 (open) | PR #181 adds `p6-staff-roles`: the staff API as `cmd/staffapi` wires it, in front of the real customers, payments and ledger services. Its description reports 33/33 checks: all 70 role and RPC calls as [staff-api.md](../design/staff-api.md) says, judged from each call's audit line; refused calls get PERMISSION_DENIED; wrong-key tokens and callers other than Kong refused; maker-checker with SAME_MAKER_AND_CHECKER; a spoofed `x-mizan-actor` refused. Control caught (a policy letting analysts approve customer changes). Kong, Keycloak and the console are not in it, and the token key is one the harness makes, standing in for Keycloak's. Not re-run here |
| Console: login, alert queue, case view with the agent's draft, approvals queue (P6.4) | PARTIAL, PRs #148 and #151 (open) | No console code on `develop`. #148: OIDC PKCE login, customer lookup, screening queue, maker-checker screens, strict CSP. #151: alert queue, escalate, STR draft form, report approval. The case view with the agent's draft depends on the agent (PR #156, open) |
| Staff traffic routed through the staff API in Kong, compose, Makefile | MET in PR #174 (open) | Issue #136 (open). PR #174 depends on #151, which sits on #148. On `develop`, Kong's staff routes still go to customers directly (`deploy/kong/kong.yml`) |
| End-to-end smoke test: one browser test (P6.5) | NOT BUILT | Issue #53 (open). No browser test exists |
| Maker-checker in the browser | NOT BUILT | Depends on P6.5. Maker-checker itself is tested in Go (phase 2, `TestCustomerChanges`) |
| A customer cannot read another customer's record through Kong | MET on develop (PR #160) at the service | Issue #123 closed; customers scopes every customer-actor RPC to the caller's own record (phase 2). Not exercised through Kong by `make edge-check`, which uses an echo backend |
| Backends verify the forwarded token themselves | PARTIAL | The staff API verifies the staff token itself. Customers and payments trust the identity headers Kong sets, behind mTLS; the runbook lists this under demo-grade limits |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 6 as planned |

## Reproduce

On `develop` (Docker needed; about 1.5 GB of memory for Kong and Keycloak):

```bash
make secrets certs
make edge-up
make edge-check
make down
go test -race ./internal/staffapi/... ./internal/mtlsmatrix/...
```

`make edge-check` talks to a small echo server, not to the real customers and
payments services (see the runbook).

## What is simulated

- The backends behind Kong in `make edge-check` are `deploy/kong/echo`, a test
  fixture. It shows what an upstream receives. It is not customers or payments.
- The customer token issuer is a key in `.secrets/` and a script
  (`deploy/kong/customer-token.sh`). A bank would have a customer identity
  service with device binding and step-up.
- Keycloak runs on an H2 file database in a tmpfs, re-imported at every start,
  with TLS from the local development CA.
- Rate limits are per Kong node; all staff share one bucket.
- One listener serves both the customer and staff planes locally.

## Known gaps and open decisions

- #136: staff API wiring (PR #174). PR #174 marks the gRPC-Web `body_filter`
  as an architect decision pending.
- #53: the end-to-end browser test.
- Kong pins Keycloak's public key and does not fetch a JWKS (OSS Kong has no
  OIDC plugin).
