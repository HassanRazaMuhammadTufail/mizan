# Phase 6 gate: Console and Kong

**Gate verdict: NOT PASSED.** Kong, Keycloak, the staff API, the console with
its AML screens and the agent's draft, the routing of Kong's staff traffic
through the staff API, a browser test against the real stack and the
`p6-staff-roles` harness scenario are all merged, and `make up` starts the
edge with the staff API and the console. What keeps the gate open: customers
and payments still trust the identity headers Kong sets instead of verifying
the forwarded token themselves (PARTIAL), and the README is in review (PR
#115, open). Kong and Keycloak are checked by `make edge-check` and the
console's real-stack path by `make console-e2e`; CI runs neither. Issue #54
(P6.6) is still open.

Last verified: 2026-12-21, against `develop` at `4f8592f`. Code, test names
and the runbook were read on that commit. `make prove` was run on it:
`VERDICT: PASS` ([output](README.md#make-prove-on-develop-at-4f8592f)). `make up && make smoke` was run on the same tree and printed
`smoke run: OK` and `smoke verify: OK`. `make edge-check`, `make console-e2e`
and `make demo-full` were not re-run for this document. Results for open pull
requests are as their descriptions report them.

Tasks: P6.1 to P6.6 (issues #49 to #54). Runbook:
[edge.md](../runbooks/edge.md). Design: [staff-api.md](../design/staff-api.md).

## The demo, as the plan states it

Log in as a compliance officer, approve a report; call the public API through
Kong with a client key and a customer token.

On `develop` the first half runs in the browser only against a mock backend:
`console/test/e2e/console.spec.ts`, "compliance: the drafter is never offered
approve; another officer approves and exports the XML as a file", run in CI by
`make console-test`. The real-stack browser test (`make console-e2e`) covers
the customer maker-checker path, not the AML or STR screens. The second half
runs against the real customers and payments services in `make demo-full`
(`deploy/smoke/demo.go`, section 6), and against an echo server in
`make edge-check`.

## Gate criteria

ADR-008 phase 6 evidence: negative API tests (no auth, rate limit, malformed,
no stack trace); maker-checker in the browser.

| Criterion | Status | Evidence |
|---|---|---|
| Kong DB-less: routes, client keys, customer JWT, rate limits, request limits, no internal errors leaked (P6.1) | MET on develop (PR #124), checked by script | `deploy/kong/kong.yml`; `make edge-check` (`deploy/kong/check.sh`, 72 checks per the runbook) covers no credentials, wrong key, forged and expired tokens, `alg: none`, header forgery, 413 on a 100 KB body, per-consumer rate limit, no `Server` or `X-Kong-*` header. Its backends are the echo server, not customers and payments. CI (`.github/workflows/ci.yml`) does not run `make edge-check` |
| Keycloak for staff, roles for analyst, compliance officer, operations, supervisor (P6.2) | MET on develop (PR #124) | `deploy/keycloak/mizan-staff-realm.json`; `make edge-check` staff-plane checks (password without TOTP refused, token lifetime, analyst refused a customer-change approval, wrong audience and issuer refused) |
| Staff API: re-verifies the staff token, role table, audited (P6.3) | MET on develop (PRs #137, #151, #174, #175, #183) | `internal/staffapi`: `TestVerifyRefuses`, `TestRefusedTokensAndSpoofing`, `TestPolicyCoversEveryRPC`, `TestRoleMatrix`, `TestOnlyKongsIdentityMayCall`, `TestAuditLineHasNoPII`, `TestStrReadsAreOwnUnlessCompliance`, `TestStrAuditHasNoNarrativeOrReport`, `TestDialReconnectsAfterRestart`. It fronts 27 RPCs (`internal/staffapi/policy.go`): 10 customers staff RPCs, two payments reads, two ledger reads, six AML alert RPCs (including `GetTriageDraft`) and seven STR RPCs. The backends accept `staffapi` on those rows (`mtlsmatrix` `TestStaffAPIRows`). `cmd/staffapi` is in compose (profile `edge`), started by `make up`. Operational freezes and manual postings are not fronted because no backend offers them ([staff-api.md](../design/staff-api.md), "Fronted and not built") |
| Harness scenario for phase 6: the staff API's role table | MET on develop (PR #181) | `p6-staff-roles` (`internal/prove/gate_p6.go`), run by `make prove` and by CI's proof harness job: the staff API as `cmd/staffapi` wires it, in front of the real customers, payments and ledger services. It covers the 14 customers, payments and ledger RPCs (70 role and RPC calls), judged from each call's audit line; the PR description reports 33/33 checks and the control caught (a policy letting analysts approve customer changes). The 13 AML and STR rows are not in the scenario; `TestRoleMatrix` covers them against stub backends. Kong, Keycloak and the console are not in it, and the token key is one the harness makes, standing in for Keycloak's |
| Console: login, alert queue, case view with the agent's draft, approvals queue (P6.4) | MET on develop (PRs #148, #151, #188) | `console/src` (`auth/oidc.ts`, `auth/pkce.ts`, `api/aml.ts`). Browser tests against a mock backend in `console/test/e2e/console.spec.ts`, run in CI by `make console-test`: "login redirects to Keycloak with PKCE S256, then tokens stay out of the URL and storage", "analyst: alert queue, evidence, no agent draft, assign, escalate, draft an STR, sees only own reports", "the agent's draft: shown as text, marked stale, and only read". Issue #52 closed. The AML triage worker is not in compose, so on `make up` the case view has no draft to show |
| Staff traffic routed through the staff API in Kong, compose, Makefile | MET on develop (PR #174) | `deploy/kong/kong.yml`: the `staffapi` service (upstream `staffapi-as-console`) and the console's static files; the customers and payments staff RPCs have no route on the staff host. Checked by `make edge-check` and `make console-e2e`, neither in CI. Issue #136 closed; the gRPC-Web `body_filter` is kept pending the architect's decision (runbook) |
| End-to-end smoke test: one browser test (P6.5) | MET on develop (PR #185), not in CI | `make console-e2e` (`console/test/stack/run.sh`, `main-path.spec.ts`): "main staff path: maker requests, analyst reads and is refused approval, supervisor approves", in Chromium against Kong, Keycloak's login pages, the staff API, customers, payments and the ledger. Issue #53 closed. CI's console job runs `make console-test` (mock backend), not `make console-e2e` |
| Maker-checker in the browser | MET on develop (PRs #148, #185) | Against the mock in CI: "maker-checker: operations requests, a supervisor approves; nobody approves their own request" (`console/test/e2e/console.spec.ts`). Against the real stack, not in CI: the `make console-e2e` test above |
| A customer cannot read another customer's record through Kong | MET on develop (PRs #160, #184) | Customers scopes every customer-actor RPC to the caller's own record (phase 2; issue #123 closed). Through Kong against the real services: `make demo-full` (`deploy/smoke/demo.go`) fails unless Beta's token is refused Alpha's record and payments. Not run for this document and not in CI; `make edge-check` uses an echo backend |
| Backends verify the forwarded token themselves | PARTIAL | The staff API verifies the staff token itself. Customers and payments trust the identity headers Kong sets, behind mTLS; the runbook lists this under "Demo-grade, on purpose" |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still introduces its phase list with "Everything below is planned" |

## Reproduce

On `develop` (Docker needed; about 1.5 GB of memory for Kong and Keycloak):

```bash
make secrets certs
make edge-up
make edge-check      # stop customers and payments first (see the runbook)
make down
make console-test    # console unit and browser tests against the mock
make console-e2e     # the main staff path against the real stack
go test -race ./internal/staffapi/... ./internal/mtlsmatrix/...
make prove           # p6-staff-roles
```

`make edge-check` talks to a small echo server, not to the real customers and
payments services (see the runbook).

## What is simulated

- The backends behind Kong in `make edge-check` are `deploy/kong/echo`, a test
  fixture. It shows what an upstream receives. It is not customers or payments.
- The console's CI browser tests run against `console/test/e2e/mock-server.ts`,
  not the staff API.
- The customer token issuer is a key in `.secrets/` and a script
  (`deploy/kong/customer-token.sh`). A bank would have a customer identity
  service with device binding and step-up.
- Keycloak runs on an H2 file database in a tmpfs, re-imported at every start,
  with TLS from the local development CA.
- Rate limits are per Kong node; all staff share one bucket.
- One listener serves both the customer and staff planes locally.

## Known gaps and open decisions

- Customers and payments do not verify the forwarded token themselves.
- CI runs neither `make edge-check` nor `make console-e2e`.
- No browser test approves an STR against the real stack; `make console-e2e`
  does not cover the AML and STR screens.
- Kong's grpc-web plugin drops `grpc-status-details-bin`. The Lua
  `body_filter` that put it back is gone (PR #191): the staff API also puts
  the reason in `grpc-message`, and `make edge-check` checks it over native
  gRPC and over gRPC-Web on HTTP/1.1 and HTTP/2 (72 passed; not in CI).
- Kong pins Keycloak's public key and does not fetch a JWKS (OSS Kong has no
  OIDC plugin).
- Issue #54 (P6.6) is still open.
