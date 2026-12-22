# Operations console (P6.4)

The web console that staff use. It talks only to the staff API
(`docs/design/staff-api.md`), through Kong, with the person's own Keycloak
token. Code: `console/`. Static serving: `deploy/console/`. Task #52.

```
browser ── https://staff.localhost:8443 ──> Kong ──┬─ "/" "/app.js" ...  ──http──> console (nginx, static)
  OIDC code + PKCE                                  └─ "/api/mizan.staff.v1.StaffService/<rpc>"
  token in memory only                                  gRPC-Web ──grpc-web plugin──> gRPC (mTLS as "console") ──> staffapi
   │
   └── https://localhost:8543 (Keycloak realm mizan-staff: login with password + TOTP, token, logout)
```

## What is built, and what is not

| Screen | Staff API RPCs | State |
|---|---|---|
| Sign-in, sign-out, acting person and role in the header | (Keycloak) | Built |
| Customer lookup: masked profile, KYC, accounts, limits | GetCustomer, GetKycStatus, GetCustomerLimits | Built |
| Sanctions screening queue; confirm (freeze) or request dismissal; approve a dismissal | ListScreeningCases, ResolveScreeningMatch, ApproveScreeningDismissal | Built |
| Payments to check for a suspended customer (open or confirmed case; shown after a confirm): outbound payments from 15 minutes before the case opened that may have left (issue #169, payments.md decision 66) | ListPayments | Built |
| Change request (maker), from the customer screen; only the kinds the role may make | RequestCustomerChange | Built |
| Approvals queue (checker): approve or reject | ListCustomerChanges, ApproveCustomerChange, RejectCustomerChange | Built |
| Payment lookup; a customer's payments | GetPayment, ListPayments | Built |
| Ledger account and its entries | GetAccount, ListEntries | Built |
| AML alert queue (status filter, "assigned to me", paging) | ListAlerts | Built |
| Alert case view: what the rule saw, evidence ids, window, history; assign to me, close (reason code), escalate | GetAlert, AssignAlert, CloseAlert, EscalateAlert | Built |
| The triage agent's draft in the case view: recommendation, risk, confidence, rationale points with their evidence, references; marked when the alert has changed since; "No agent draft" when there is none | GetTriageDraft | Built |
| STR drafting from an escalated alert | ListStrs, DraftStr | Built |
| STR screen: queue by state, report view, approve / reject (reason), withdraw (reason), export the goAML XML as a file | ListStrs, GetStr, ApproveStr, RejectStr, WithdrawStr, ExportStr | Built |

**AML screens** (`src/ui/views/aml.ts`). Who sees what follows the staff
API's table: analysts, compliance officers and supervisors work alerts;
operations sees no AML screen (tipping-off). STRs are for the compliance
role; an analyst drafts them and sees and withdraws only their own (the
staff API filters, the screen does not). Supervisors see no STR.

- **No PII**: alerts and reports carry ids, amounts, codes and times. The
  customer ids are pseudonymous; nothing here shows a name.
- **Drafting** is a plain form: a typology code (`A-Z0-9_`, prefilled from
  the rule) and a textarea for the narrative, `maxlength` 3000, with a
  character count. The console checks the AML service's rules first (1 to
  3000 characters, no control characters but newline and tab) and says
  why before anything is sent; the AML service checks again. No
  "don't name the customer" lint: the label asks for ids and amounts, and
  the narrative is the analyst's responsibility.
- **The narrative and the agent's draft are shown as text** (a `<pre>` for
  the narrative, a list for the draft's points), never as markup (`h()`
  only makes text nodes; the browser tests feed a narrative and a draft
  point with `<img onerror>` and `<script>`).
- **Separation of duties in the UI**: Approve and Reject are never rendered
  on a report the signed-in person drafted ("You drafted this report;
  another compliance officer must decide it."), and decisions are only
  offered on the report view, so the narrative is on screen when deciding.
  The AML service refuses the drafter anyway (`SEPARATION_OF_DUTIES`).
- **Export** calls ExportStr (a POST), checks the XML's SHA-256 against the
  hash the AML service recorded, and saves it with a `blob:` URL and
  `<a download="str-<id>.xml">` (`src/ui/download.ts`). No id or content in
  a server URL; the CSP is unchanged (a download is not a fetch). A
  mismatching hash is refused and nothing is saved.
- **The agent's draft**: the case view asks `AgentDrafts.draftFor(alertId)`
  (`src/api/aml.ts`); the product build's `StaffDrafts` calls the staff
  API's GetTriageDraft. `NOT_FOUND` / `TRIAGE_DRAFT_NOT_FOUND` is "No agent
  draft for this alert"; any other failure is shown as a refusal, never as
  "no draft". A refused triage (the model's answer failed validation) says
  so with its code. The draft is advice: reading it changes nothing, and the
  buttons that act on the alert are the person's.

Not offered either, as in the staff API: RevealCustomerPii, operational
freezes outside sanctions, manual postings.

## Stack, and why

Plain TypeScript, no UI framework, bundled by esbuild into one ES module
(about 190 KB minified, most of it protobuf descriptors and the protobuf
runtime). Served as static files by unprivileged nginx.

| Package | Why | Where |
|---|---|---|
| `@bufbuild/protobuf`, `@connectrpc/connect`, `@connectrpc/connect-web` | Typed gRPC-Web client generated from the same `.proto` files as the Go code; no hand-written wire code | runtime (3 packages, no other dependencies) |
| `@bufbuild/protoc-gen-es` | Code generation, run through the repo's pinned `buf` | dev |
| `esbuild` | Bundle and minify; also compiles the tests | dev |
| `typescript` | Type check only (`tsc --noEmit`) | dev |
| `@playwright/test` | Browser test | dev |
| `@connectrpc/connect-node` | The browser test's mock gRPC-Web server | dev |
| `@types/node` | Types for tests and scripts | dev |

Why not React or similar: a dozen screens of forms and tables do not need a
virtual DOM, and every dependency is attack surface in a bank's staff tool.
The DOM is built by one helper (`src/ui/dom.ts`) that only creates elements
and text nodes, which is also what makes a strict Trusted Types policy
possible. Why gRPC-Web rather than Connect: Kong 3.9 OSS has a `grpc-web`
plugin that translates to plain gRPC, and the staff API speaks gRPC; the
Connect protocol would need the staff API to serve it as well.

Pinning: `package.json` has exact versions; `package-lock.json` has every
package's `integrity` (sha512). `console/.npmrc` sets `ignore-scripts=true`
(no install scripts run; esbuild's binary comes from its platform package),
`save-exact=true`. No CDN: everything is served from the console's origin.
Generated code is committed under `console/src/gen` (as `gen/` is for Go);
`npm run gen` regenerates it with `buf` v1.76.0 and the lockfile's
`protoc-gen-es`.

## Sign-in

OIDC authorization code flow with PKCE (S256), public client `mizan-console`
in realm `mizan-staff`. No client secret exists in the browser.

1. "Sign in" stores `state`, `nonce` and the PKCE verifier in
   `sessionStorage` (they must survive the redirect; single use, 10-minute
   limit, deleted when the reply is handled) and goes to Keycloak's
   authorization endpoint. Keycloak asks for password and TOTP.
2. Keycloak redirects to `https://staff.localhost:8443/?code=...&state=...`.
   The console removes the query from the address bar and history at once
   (`history.replaceState`), checks `state`, and posts the code with the
   verifier to the token endpoint (`fetch`, `credentials: "omit"`). nginx logs
   `$uri`, not the query, so the code is not in access logs either.
3. It checks the ID token's issuer, audience and nonce, and the access
   token's issuer, `typ: Bearer`, audience `mizan-staff-api`, `azp`, subject
   shape and expiry. It does not verify signatures: the tokens come straight
   from Keycloak over TLS (OIDC Core 3.1.3.7), and the console only reads
   claims to decide what to show. Kong and the staff API verify every token.

Tokens (access, ID, refresh) live in one JavaScript object. Never in
`localStorage`, `sessionStorage`, cookies or URLs; a unit test checks the
source for `localStorage`, `document.cookie` and that `sessionStorage` holds
only the pending login and the sign-out reason. A reload loses the tokens;
Keycloak's SSO session then signs the person back in without a prompt while
it lasts.

**5-minute tokens.** The console refreshes the access token one minute
before it expires (refresh token grant; Keycloak rotates refresh tokens,
`revokeRefreshToken: true`). If a call comes back `UNAUTHENTICATED`, it
refreshes once and retries once. If refreshing fails, the session ends and
the person is asked to sign in again. The refresh must return the same
subject.

**Idle timeout.** `idleTimeoutSeconds` in `config.json` (600 by default,
at most 900, the realm's SSO idle timeout). Keyboard, pointer and wheel
input reset it. When it fires, and on "Sign out", the console drops the
tokens and ends the Keycloak session with RP-initiated logout as a form POST
(`id_token_hint` in the body, not in a URL), so "Sign in" afterwards needs the
password and TOTP again.

**Acting person.** The header shows `preferred_username` and the console
roles from the token, on every screen.

## Roles in the UI

`src/roles.ts` mirrors the staff API's role table only to decide what to
show: screens a role cannot use are left out of the navigation, actions are
not rendered, the maker form offers only the kinds the role may request
(`MakerRoles`), and a person never sees Approve on a change they requested or
a dismissal they asked for. None of that is a control: the staff API refuses
any RPC the token's roles do not allow and the customers service refuses a
maker as checker (`SAME_MAKER_AND_CHECKER`). A unit test reads
`internal/staffapi/policy.go` and fails if the console's table drifts.

## Errors

Every failed call shows `Refused (<code>, <ErrorInfo reason>)`, a sentence
for known reasons (`SAME_MAKER_AND_CHECKER`, `CHANGE_REQUEST_EXPIRED`, ...)
and the server's own message, all as text. `UNAUTHENTICATED` ends the
session. The staff API passes the backends' `google.rpc.ErrorInfo` on; Kong
3.9's `grpc-web` plugin drops it (see below), so the staff API also leads
`grpc-message` with the reason (`<REASON>: <message>`) and the console reads
it from there when the details are absent, showing the message without the
prefix.

## Security

- **CSP** (set by nginx, `deploy/console/nginx.conf`, on every response):
  `default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self';
  connect-src 'self' https://localhost:8543; form-action 'self'
  https://localhost:8543; frame-ancestors 'none'; base-uri 'none';
  object-src 'none'; require-trusted-types-for 'script'; trusted-types 'none'`.
  No inline script or style, no eval. `trusted-types 'none'` allows no policy
  at all, so `innerHTML` and the other DOM XSS sinks refuse strings; the
  console never uses them (unit test on the source, and the build refuses a
  bundle containing them). The browser test serves the app with this exact
  header and fails on any CSP or Trusted Types violation.
- Also: `X-Content-Type-Options`, `Referrer-Policy: no-referrer`,
  `X-Frame-Options: DENY`, COOP and CORP `same-origin`, a restrictive
  `Permissions-Policy`, HSTS, `Cache-Control: no-store`. nginx serves five
  files, GET and HEAD only.
- **Escaping**: all text goes into text nodes. The browser test feeds a
  payment reference with `<img onerror>` and `<script>`, and a masked name
  with `<b>`, and checks they appear as text and nothing runs.
- **No PII in URLs or logs**: routes are `#/customers`, `#/changes`, ...;
  ids typed into a lookup stay in memory and go only in request bodies (POST).
  The browser test records every request URL and checks no customer id or
  phone number appears; there is no `console.*` call in `src/` (unit test).
  Change requests show which contact fields change, not the new values.
- **No secrets** in the browser or in `config.json` (issuer, client id, API
  URL, idle timeout).
- Idempotency keys for change requests are fresh `crypto.randomUUID()` values,
  as the staff API asks.
- Confirming a sanctions match (which freezes the customer) takes two clicks.

## Running and testing

```
cd console
npm ci                 # from the lockfile, no install scripts
npm run typecheck      # tsc --noEmit
npm test               # unit tests (node:test): config, PKCE/OIDC, session, client, roles, source rules
npm run build          # dist/
npm run e2e            # Playwright (needs Chromium locally)
test/e2e/run-in-docker.sh   # all of the above in the pinned Playwright image (no host Node or browser needed)
docker build -f deploy/console/Dockerfile -t mizan/console:dev .   # from the repo root
```

The browser test runs against `test/e2e/mock-server.ts`, a test double that
serves `dist/` with the real CSP, stands in for Keycloak (checks client id,
redirect URI, `state`, and the PKCE S256 verifier against the challenge) and
implements StaffService over gRPC-Web with the staff API's role table and the
customers service's maker-checker and state rules. It covers: login
redirect and PKCE, nothing in the URL or web storage after login, a forged
`state`, role-gated actions per role, the full maker-checker flow including a
person holding two roles, refused errors with their reason, `UNAUTHENTICATED`
ending the session, token refresh (the mock revokes the old token, so the
next call proves the new one is used), idle timeout with Keycloak logout,
escaping, and the AML screens (implemented in the mock with the AML
service's rules: alert states, live STR, the compliance officer register,
separation of duties, deterministic export): role-gated AML navigation, an
analyst assigning, escalating and drafting and seeing only their own
reports, the drafter never offered Approve, a second officer approving and
downloading the XML (hash checked against the mock's record), a narrative
with markup shown as text, and an AML refusal (`ALERT_HAS_LIVE_STR`) with
its reason. Screenshots go to
`console/test-results/` (git-ignored).

`make console-e2e` runs two more specs (`test/stack/`) against the real stack
instead of the mock: a customer change from maker to checker, and a
suspicious transaction report from alert, evidence and the agent's draft to
an analyst's draft, a compliance officer's approval and the exported XML.
What they check and what they leave out is in `docs/runbooks/edge.md`, "The
console against the real stack".

## Wiring it into the stack

Done in #136 (`docs/runbooks/edge.md` has the routes, the checks and a run
against the real stack). What the console needed, outside `console/` and
`deploy/console/`:

1. **Kong**: a gRPC-Web route to the staff API and a route to the static
   server, both on `staff.localhost`, and `grpc-web` in `KONG_PLUGINS`. The
   API route uses the `/api` prefix because Kong matches a gRPC-Web POST
   against `grpcs` routes on the same path and then refuses it (HTTP/1.1, not
   `application/grpc`); Kong 3.9's router (ATC) has no look-ahead, so the
   prefix is removed in the pre-function and the `grpc-web` plugin passes the
   rewritten path (`pass_stripped_path`).
2. **Kong `grpc-web` drops error details.** The plugin writes only
   `grpc-status` and `grpc-message` into the gRPC-Web trailer frame;
   `grpc-status-details-bin` reaches the client only as an HTTP trailer,
   which browsers cannot read. The staff API therefore also puts the
   ErrorInfo reason at the start of `grpc-message` (`<REASON>: <message>`,
   [staff-api.md](staff-api.md), "Errors"), and `toUiError` reads it from
   there when the details are absent. (Until the architect's decision in
   #136 a Kong post-function `body_filter` rebuilt the frame with the
   details; it is gone.)
3. **Keycloak**: the `mizan-console` client's redirect and web origins move
   from `http://localhost:5173` to `https://staff.localhost:8443`.
4. **Compose**: a `console` service (this image) on the edge profile.
5. **CI**: a job running `console/test/e2e/run-in-docker.sh`, and a check
   that `console/src/gen` is current.

The exact changes are in the P6.4 pull request description.
