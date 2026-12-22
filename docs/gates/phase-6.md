# Phase 6 gate: Console and Kong

**Gate verdict: NOT PASSED, with every criterion in this document met.** Kong,
Keycloak, the staff API, the console with its AML screens and the agent's
draft, the routing of Kong's staff traffic through the staff API, browser
tests against the real stack and the `p6-staff-roles` harness scenario are
merged, and `make up` starts the edge with the staff API and the console.
The last open criterion, a compliance officer approving a report on the real
stack, is met by `make console-e2e` (PR #210). The verdict stays NOT PASSED
only because the plan ends each gate with the owner's review of the phase,
which has not happened. Issue #54 (P6.6) is open.

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code, test names,
`deploy/kong/kong.yml` and the runbook were read on that commit. `make prove`
on it: [output](README.md#make-prove-on-develop-at-23d48ae). CI's proof
harness job passed on the same tree (PR #194's final run), with
`p6-staff-roles` PASS. `make edge-check` (`72 passed, 0 failed`),
`make console-e2e` and `make demo-full` passed on GitHub's Linux runners on
the same tree (`stack.yml`, PR #194), and run nightly on develop ([how these were checked](README.md#how-these-were-checked)).

PRs #210 to #213 came later: `make console-e2e`, `make edge-check` and
`make demo-full` passed again on PR #211's final run, and `make edge-check`
has 73 checks since PR #213.

Tasks: P6.1 to P6.6 (issues #49 to #54). Runbook:
[edge.md](../runbooks/edge.md). Design: [staff-api.md](../design/staff-api.md).

## The demo, as the plan states it

Log in as a compliance officer, approve a report; call the public API through
Kong with a client key and a customer token.

On `develop` both halves run against the real stack, in `stack.yml`:

- **A compliance officer approves a report:** `make console-e2e`
  (`console/test/stack/str.spec.ts`, PR #210). The analyst drafts a report on
  the alert `make smoke` raises and is refused when approving it; the
  compliance officer approves and exports it. The officer's place in the
  register and the reporting entity id are demo data `make up` sets
  (PR #212).
- **The public API through Kong:** `make demo-full` (`deploy/smoke/demo.go`,
  section 6) against the real customers and payments services, and
  `make edge-check` against an echo server.

## Gate criteria

ADR-008 phase 6 evidence: negative API tests (no auth, rate limit, malformed,
no stack trace); maker-checker in the browser.

| Criterion | Status | Evidence |
|---|---|---|
| Kong DB-less: routes, client keys, customer JWT, rate limits, request limits, no internal errors leaked (P6.1) | MET on develop (PR #124), checked by script | `deploy/kong/kong.yml`; `make edge-check` (`deploy/kong/check.sh`, 73 checks since PR #213) covers no credentials, wrong key, forged and expired tokens, `alg: none`, header forgery, 413 on a 100 KB body, per-consumer rate limit, no `Server` or `X-Kong-*` header. Its backends are the echo server, not customers and payments. `ci.yml` does not run it; `stack.yml` does (PR #194), after a fresh `make up` with customers and payments stopped: `72 passed, 0 failed` on GitHub's Linux runners on `23d48ae`'s tree, nightly on develop |
| Keycloak for staff, roles for analyst, compliance officer, operations, supervisor (P6.2) | MET on develop (PR #124) | `deploy/keycloak/mizan-staff-realm.json`; `make edge-check` staff-plane checks (in `stack.yml`) (password without TOTP refused, token lifetime, analyst refused a customer-change approval, wrong audience and issuer refused) |
| Staff API: re-verifies the staff token, role table, audited (P6.3) | MET on develop (PRs #137, #151, #174, #175, #183) | `internal/staffapi`: `TestVerifyRefuses`, `TestRefusedTokensAndSpoofing`, `TestPolicyCoversEveryRPC`, `TestRoleMatrix`, `TestOnlyKongsIdentityMayCall`, `TestAuditLineHasNoPII`, `TestStrReadsAreOwnUnlessCompliance`, `TestStrAuditHasNoNarrativeOrReport`, `TestDialReconnectsAfterRestart`. It fronts 27 RPCs (`internal/staffapi/policy.go`): 10 customers staff RPCs, two payments reads, two ledger reads, six AML alert RPCs (including `GetTriageDraft`) and seven STR RPCs. The backends accept `staffapi` on those rows (`mtlsmatrix` `TestStaffAPIRows`). `cmd/staffapi` is in compose (profile `edge`), started by `make up`. Operational freezes and manual postings are not fronted because no backend offers them ([staff-api.md](../design/staff-api.md), "Fronted and not built") |
| Harness scenario for phase 6: the staff API's role table | MET on develop (PR #181) | `p6-staff-roles` (`internal/prove/gate_p6.go`), run by `make prove` and by CI's proof harness job (PASS, 33/33 checks, control caught, on `23d48ae`'s tree, PR #194): the staff API as `cmd/staffapi` wires it, in front of the real customers, payments and ledger services. It covers the 14 customers, payments and ledger RPCs (70 role and RPC calls), judged from each call's audit line; its control is a policy letting analysts approve customer changes. The 13 AML and STR rows are not in the scenario; `TestRoleMatrix` covers them against stub backends. Kong, Keycloak and the console are not in it, and the token key is one the harness makes, standing in for Keycloak's |
| Console: login, alert queue, case view with the agent's draft, approvals queue (P6.4) | MET on develop (PRs #148, #151, #188) | `console/src` (`auth/oidc.ts`, `auth/pkce.ts`, `api/aml.ts`). Browser tests against a mock backend in `console/test/e2e/console.spec.ts`, run in CI by `make console-test`: "login redirects to Keycloak with PKCE S256, then tokens stay out of the URL and storage", "analyst: alert queue, evidence, no agent draft, assign, escalate, draft an STR, sees only own reports", "the agent's draft: shown as text, marked stale, and only read". Issue #52 closed. Since PR #201 compose runs the AML triage worker on the fake model, so on `make up` the case view has a fake-model draft to show; `make console-e2e` opens it on the real stack (PR #210) |
| Staff traffic routed through the staff API in Kong, compose, Makefile | MET on develop (PR #174) | `deploy/kong/kong.yml`: the `staffapi` service (upstream `staffapi-as-console`) and the console's static files; the customers and payments staff RPCs have no route on the staff host. Checked by `make edge-check` and `make console-e2e`, both in `stack.yml` since PR #194 (passed on `23d48ae`'s tree). Issue #136 closed; the gRPC-Web `body_filter` is kept pending the architect's decision (runbook) |
| End-to-end smoke test: one browser test (P6.5) | MET on develop (PRs #185, #194) | `make console-e2e` (`console/test/stack/run.sh`, `main-path.spec.ts`): "main staff path: maker requests, analyst reads and is refused approval, supervisor approves", in Chromium against Kong, Keycloak's login pages, the staff API, customers, payments and the ledger. Issue #53 closed. `ci.yml`'s console job runs `make console-test` (mock backend); `stack.yml` runs `make console-e2e`, which passed on GitHub's Linux runners on `23d48ae`'s tree (PR #194; nightly) |
| Maker-checker in the browser | MET on develop (PRs #148, #185) | Against the mock in CI: "maker-checker: operations requests, a supervisor approves; nobody approves their own request" (`console/test/e2e/console.spec.ts`). Against the real stack: the `make console-e2e` test above, in `stack.yml` |
| A customer cannot read another customer's record through Kong | MET on develop (PRs #160, #184) | Customers scopes every customer-actor RPC to the caller's own record (phase 2; issue #123 closed). Through Kong against the real services: `make demo-full` (`deploy/smoke/demo.go`) fails unless Beta's token is refused Alpha's record and payments; in `stack.yml` it passed on `23d48ae`'s tree with `NotFound CUSTOMER_NOT_FOUND` and `PermissionDenied CUSTOMER_MISMATCH`. `make edge-check` uses an echo backend |
| Backends verify the forwarded token themselves | MET on develop (PR #202) | Every backend Kong routes to verifies the token: the staff API the staff token; customers and payments the customer token (`internal/platform/usertoken`: RS256, pinned key, issuer, audience required, expiry, lifetime at most 15 minutes). An `onboarding` or `api` caller must send a valid token and an actor of exactly `customer:<its sub>`; no certificate asserts a customer actor without a matching token. Payments forwards the token to customers (`internal/payments/customersclient`). Tests: `internal/platform/usertoken` `TestVerifyRefuses`, `TestVerifyAudience`, `TestCheckActor`; `internal/customers/service` and `internal/payments/service` `TestCertIdentityVerifiesTheCustomerToken`; `internal/payments/customersclient` `TestCustomerTokenForwarded`; `cmd/customers` and `cmd/payments` `TestConfigCustomerToken`. The prove harness mints tokens (`internal/prove/services.go`). Residual: the ledger, which Kong does not route to, takes the actor payments sends on the `payments` certificate's authority ([edge.md](../runbooks/edge.md), "The customer token, checked twice") |
| Demo: a compliance officer approves a report | MET on develop (PRs #210, #212) | `make console-e2e`, `console/test/stack/str.spec.ts`, "suspicious transaction report: analyst drafts and is refused approval, compliance officer approves and exports": Chromium against Kong, Keycloak, the staff API and the AML service. The exported XML is well-formed, matches the recorded SHA-256 and holds this report's transactions. Passed on GitHub's Linux runners on PR #210's branch (`stack.yml`). Control, run by hand: with the officer revoked, approval is refused (`NOT_COMPLIANCE_OFFICER`). The file is not checked against the goAML schema (phase 5) |
| README says what is true | MET on this branch (PR #115 and this change) | PR #115 put the status table on `develop`, but on `23d48ae` its phase 6 rows still said customers and payments trust Kong's headers and that CI runs neither `make edge-check` nor `make console-e2e`. This change corrects those rows |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed; about 1.5 GB of memory for Kong and Keycloak):

```bash
make secrets certs
make edge-up
make edge-check      # stop customers and payments first (see the runbook)
make down
make console-test    # console unit and browser tests against the mock
make console-e2e     # maker-checker and the STR path against the real stack
go test -race ./internal/staffapi/... ./internal/mtlsmatrix/... ./internal/platform/usertoken/...
go test -race -run 'TestCertIdentityVerifiesTheCustomerToken|TestMetadataIdentityCustomerToken|TestCustomerTokenForwarded' \
  ./internal/customers/service/ ./internal/payments/service/ ./internal/payments/customersclient/
make prove           # p6-staff-roles
make up && make demo-full   # section 6: Beta's token refused Alpha's data through Kong
```

In CI, `.github/workflows/stack.yml` runs `make edge-check`, `make console-e2e`
and `make demo-full`, each on its own runner (Actions, stack, Run workflow).

`make edge-check` talks to a small echo server, not to the real customers and
payments services (see the runbook).

## What is simulated

- The backends behind Kong in `make edge-check` are `deploy/kong/echo`, a test
  fixture. It shows what an upstream receives. It is not customers or payments.
- The console's CI browser tests run against `console/test/e2e/mock-server.ts`,
  not the staff API.
- The customer token issuer is a key in `.secrets/` and a script
  (`deploy/kong/customer-token.sh`); Kong, customers and payments pin its
  public key. A bank would have a customer identity
  service with device binding and step-up.
- Keycloak runs on an H2 file database in a tmpfs, re-imported at every start,
  with TLS from the local development CA.
- Rate limits are per Kong node; all staff share one bucket.
- One listener serves both the customer and staff planes locally.

## Known gaps and open decisions

- The owner's review of the phase is the only open item.
- `make console-e2e` does not reject or withdraw a report, close an alert or
  open the screening queue. The AML service's own refusal of a drafter who
  approves is covered by its integration tests and `make prove`, not in the
  browser, where the staff API's role table refuses first.
- The ledger takes the customer actor on the `payments` certificate's word;
  it does not see the token.
- `stack.yml` runs nightly and by hand only once it is on `main`; until
  then it has run only on PR #194.
- Kong's grpc-web plugin drops `grpc-status-details-bin`. The Lua
  `body_filter` that put it back is gone (PR #191): the staff API also puts
  the reason in `grpc-message`, and `make edge-check` checks it over native
  gRPC and over gRPC-Web on HTTP/1.1 and HTTP/2 (72 passed in `stack.yml` on
  `23d48ae`'s tree).
- Kong pins Keycloak's public key and does not fetch a JWKS (OSS Kong has no
  OIDC plugin).
- Issue #54 (P6.6) is still open.
