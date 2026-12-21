# Phase 6 gate: Console and Kong

**Gate verdict: NOT PASSED.** Kong and Keycloak are merged and checked by a
script that is not part of CI. The staff API, the console and the AML screens
are in open pull requests (#137, #148, #151), and the wiring that routes staff
traffic through the staff API is not written (issue #136). There is no
browser test.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, the
runbook and pull request text; nothing was re-run for this document.

Tasks: P6.1 to P6.6 (issues #49 to #54). Runbook:
[edge.md](../runbooks/edge.md).

## The demo, as the plan states it

Log in as a compliance officer, approve a report; call the public API through
Kong with a client key and a customer token.

## Gate criteria

ADR-008 phase 6 evidence: negative API tests (no auth, rate limit, malformed,
no stack trace); maker-checker in the browser.

| Criterion | Status | Evidence |
|---|---|---|
| Kong DB-less: routes, client keys, customer JWT, rate limits, request limits, no internal errors leaked (P6.1) | MET on develop (PR #124), checked by script | `deploy/kong/kong.yml`; `make edge-check` (`deploy/kong/check.sh`) covers no credentials, wrong key, forged and expired tokens, `alg: none`, header forgery, 413 on a 100 KB body, per-consumer rate limit, no `Server` or `X-Kong-*` header. `make edge-check` is not run in CI |
| Keycloak for staff, roles for analyst, compliance officer, operations, supervisor (P6.2) | MET on develop (PR #124) | `deploy/keycloak/mizan-staff-realm.json`; `make edge-check` staff-plane checks (password without TOTP refused, token lifetime, analyst refused a compliance decision, wrong audience and issuer refused) |
| Staff API: alerts, cases, approvals, freezes (P6.3) | PARTIAL, PR #137 (open) | PR text: fronts 10 customers staff RPCs, two payments reads and two ledger reads; it re-verifies the token itself. AML alerts, STR approval, operational freezes and manual postings are not fronted |
| Console: login, alert queue, case view with the agent's draft, approvals queue (P6.4) | PARTIAL, PRs #148 and #151 (open) | #148: OIDC PKCE login, customer lookup, screening queue, maker-checker screens, strict CSP. #151: alert queue, escalate, STR draft form, report approval. The case view with the agent's draft is not built; the agent worker is itself open (PR #156) |
| Staff traffic routed through the staff API in Kong, compose, Makefile, CI | NOT BUILT | Issue #136 (open). #148's text says the console is not running in the stack |
| End-to-end smoke test: one browser test (P6.5) | NOT BUILT | Issue #53 (open). No browser test exists |
| Maker-checker in the browser | NOT BUILT | Depends on P6.5 |
| Customers refuses a customer actor reading another customer's record | NOT BUILT | Issue #123. Through Kong, an authenticated customer can read another customer's record |
| Backends verify the forwarded token themselves | NOT BUILT | The runbook lists it under demo-grade limits. The staff API (PR #137, open) verifies the token; customers and payments do not |
| README and pages say what is true | NOT BUILT | The README still lists phase 6 as planned |

## Reproduce

On `develop` (Docker needed; about 1.5 GB of memory for Kong and Keycloak):

```bash
make secrets certs
make edge-up
make edge-check
make down
```

`make edge-check` runs 42 checks (the runbook's count). It talks to a small echo server, not to the real
customers and payments services (see the runbook).

## What is simulated

- The backends behind Kong in `make edge-check` are `deploy/kong/echo`, a test
  fixture. It shows what an upstream receives. It is not customers or payments.
- The customer token issuer is a key in `.secrets/` and a script
  (`deploy/kong/customer-token.sh`). A bank would have a customer identity
  service with device binding and step-up.
- Keycloak runs on an in-memory H2 database, re-imported at every start, with
  TLS from the local development CA.
- Rate limits are per Kong node; all staff share one bucket.
- One listener serves both the customer and staff planes locally.

## Known gaps and open decisions

- #136: wiring for the staff API (Kong route, Keycloak, compose, Makefile, CI).
- #123: customer actor isolation.
- #53: the end-to-end browser test.
- Kong pins Keycloak's public key and does not fetch a JWKS (OSS Kong has no
  OIDC plugin).
- The console is plain TypeScript with a small set of pinned dependencies
  (PR #148). Per that PR's text it is not running in the stack, because the
  wiring (#136) is not written.
