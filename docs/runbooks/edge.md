# Runbook: the edge (Kong and Keycloak) in the local stack

How to run the API gateway (Kong) and the staff identity provider (Keycloak),
what each route accepts, how identity reaches the backends, and how to check
it. Everything here is for a developer laptop. It is not a deployment guide.
Tasks P6.1 (#49) and P6.2 (#50); the staff API and console wiring is #136.

## What runs

| Container  | What | Host port (127.0.0.1 only) | Memory limit | Measured |
|------------|------|----------------------------|--------------|----------|
| `kong`     | `kong:3.9.5` (pinned by digest), DB-less, one nginx worker | 8443 (gRPC over TLS 1.3) | 384 MB | 107 MiB steady, 132 MiB peak |
| `keycloak` | `quay.io/keycloak/keycloak:26.8.3` (pinned by digest), production mode (`start --optimized`), image built by `deploy/keycloak/Dockerfile` | 8543 (HTTPS, TLS 1.3) | 1 GB | 575 MiB steady, 592 MiB peak |
| `staffapi` | the staff API (`docs/design/staff-api.md`), the repo `Dockerfile` with `SERVICE=staffapi` (distroless, uid 65532) | 8185 (health only, `/readyz`); gRPC 9090 on the compose network only | 64 MB | 11 MiB |
| `console` | the operations console (`docs/design/console.md`): unprivileged nginx serving `console/`'s build, `deploy/console/Dockerfile` | none: reached only through Kong | 32 MB | 3 MiB steady, 7.4 MiB peak |

All four are in the `edge` compose profile, not `core`. `make edge-up` starts
them, `make down` stops them. Kong, Keycloak and the console need nothing
from the core stack; the staff API starts without its backends (it dials
them when a call comes) but answers `UNAVAILABLE` until customers, payments
and the ledger run (`make up`), and for AML until the AML service is in
compose.

Memory, measured on a 7.6 GiB Docker VM shared with about 30 other containers
(`docker stats` and the container's cgroup `memory.peak` after `make
edge-check`). Keycloak was OOM-killed at start under a 768 MB limit; with the
heap capped (`-Xmx320m`, metaspace 192 MB, code cache 96 MB, direct memory 64
MB) it peaks near 600 MiB, so the limit is 1 GB. Kong with the default worker
count (one per CPU) used almost 1 GB; one worker uses about 110 MiB.

The staff API and console rows were measured with `docker stats` after
`make edge-check` and a browser session (below). The staff API's image has no
shell, so it has no compose healthcheck: `make edge-up` waits for its
`/readyz` from the host, as `make up` does for the other services. The
console has one (`wget` of `/config.json` inside the container).

Hardening, as for the other services: read-only root file system (writable
tmpfs only for `/tmp`, Kong's nginx prefix, Keycloak's data), `cap_drop: ALL`,
`no-new-privileges`, the images' non-root users, ports on 127.0.0.1 only, keys
and passwords in files under `.secrets/` and `.certs/`, never in the
environment or the repo.

## Starting and checking

```bash
make secrets certs   # once: keys, passwords, TOTP seeds, certificates (git-ignored)
make edge-up         # renders the config, builds Keycloak, the staff API and the console, starts all four
make edge-check      # 72 checks, below (stop customers and payments first, see there)
make down            # stops everything (V=1 also deletes volumes)
```

`make edge-config` renders two git-ignored files (0600) from templates in the
repo, with `deploy/kong/render.sh`:

| Template (committed) | Rendered (`.secrets/`) | Filled in |
|---|---|---|
| `deploy/kong/kong.yml` | `kong.yml` | API client keys, the customer token issuer's and Keycloak realm's public keys, the three upstream client certificates and keys |
| `deploy/keycloak/mizan-staff-realm.json` | `keycloak-realm.json` | staff passwords, TOTP seeds, the realm's RSA signing key, the edge-check client's secret |

Kong reads its file at start. There is no Admin API (`admin_listen = off`), so
a change means `make edge-up` again, which recreates Kong. Keycloak's database
is the dev-file (H2) database on a tmpfs: every start imports the realm afresh,
so the realm is code, and sessions and TOTP use do not survive a restart.

## How Kong reaches the backends

There is no grpc-gateway, so there is no REST: clients speak gRPC to Kong
(`grpcs` routes on an HTTP/2 TLS listener) and Kong speaks gRPC to the backend
over mutual TLS. Kong presents a different client certificate for each
backend role, and each backend's `authz.go` decides what that identity may
call:

| Upstream (kong.yml) | Backend | Kong presents | Why |
|---|---|---|---|
| `customers-as-onboarding` | `customers:9090` | `onboarding` | customers lets `onboarding` create customers and submit KYC |
| `payments-as-api` | `payments:9090` | `api` | payments lets `api` move money as a customer (`customer:<sub>` actor, resolved to the customer by customers; `x-mizan-client-id`) |
| `staffapi-as-console` | `staffapi:9090` | `console` | the staff API accepts only `console` (`STAFF_ALLOWED_CALLERS`); every staff call goes through it |
| (service `console-static`) | `console:8080` | nothing: plain HTTP | the console's public static files; no tokens pass here |

Kong no longer reaches customers (or any other service) as `console` for
staff: the staff API does, as `staffapi`, after verifying the person's token
again and checking its role table per RPC (`docs/design/staff-api.md`).
The backends allow `staffapi` on their staff RPCs (#175).

Kong verifies the backend in turn: TLS 1.3, chain to the local CA, and the
certificate must carry the backend's name (`customers`, `payments`). Two Kong
3.9 OSS limits shaped how:

- A service may carry `client_certificate` and `tls_verify` only for `https`,
  not `grpcs`. The client certificate is therefore set on an upstream entity
  (`host_header` keeps the backend's real name as :authority and SNI), and
  verification is set for all gRPC traffic in nginx
  (`KONG_NGINX_PROXY_GRPC_SSL_VERIFY`, `_TRUSTED_CERTIFICATE`, `_PROTOCOLS`).
  `make edge-check` serves a CA-signed `payments` certificate under the name
  `customers` and Kong refuses it (`upstream SSL certificate does not match
  "customers"` in Kong's log).
- Kong keys its upstream keepalive pool on address, port, SNI and the
  *service's* client certificate, not the upstream's. With pooling on, a
  connection opened to customers as `onboarding` was reused for a staff call
  that must go as `console`; `make edge-check` caught it. Upstream keepalive is
  therefore off (`KONG_UPSTREAM_KEEPALIVE_POOL_SIZE=0`): one TLS handshake per
  request. A real deployment would fix it differently (one Kong service per
  identity with the certificate on the service, once Kong supports that for
  gRPC, or a separate gateway per plane).

Backends are found by compose service name. `make edge-check` stands in for
customers and payments with an echo server (below).

The staff API dials each backend once and reconnects with gRPC's default
backoff (up to 2 minutes between tries). After a backend container is
recreated (a new address), staff calls to it can fail `UNAVAILABLE` for up to
that long; restarting `staffapi` reconnects at once. Seen in the real-stack
run; a shorter `MaxDelay` in `staffapi.Dial` would fix it (not changed here).

## Route table

Two planes on one listener, told apart by the :authority the client sends
(`grpcurl -authority`, or `curl --resolve api.localhost:8443:127.0.0.1`).
Kong's certificate (`.certs/kong.crt`) names `localhost`, `api.localhost`,
`staff.localhost` and `kong`. Paths are exact (anchored regexes); anything
else is `NOT_FOUND` ("no Route matched").

| Route | Host | gRPC methods | Credentials | Upstream identity |
|---|---|---|---|---|
| `customers-onboarding` | `api.localhost` | `mizan.customers.v1.CustomerService/` CreateCustomer, GetCustomer, SubmitKyc, GetKycStatus, GetCustomerLimits | API key + customer JWT | `onboarding` |
| `payments-api` | `api.localhost` | `mizan.payments.v1.PaymentService/` CreateInternalTransfer, GetPayment, ListPayments | API key + customer JWT | `api` |
| `staff-api` | `staff.localhost` | `mizan.staff.v1.StaffService/<any method>` (gRPC) | Keycloak token, any staff role (the staff API decides per RPC) | `console` to `staffapi` |
| `staff-api-grpc-web` | `staff.localhost` | `POST /api/mizan.staff.v1.StaffService/<method>` (gRPC-Web, for the console in a browser) | the same | `console` to `staffapi` |
| `console-static` | `staff.localhost` | `GET`/`HEAD` of `/`, `/index.html`, `/app.js`, `/app.css`, `/config.json` | none (public files) | plain HTTP to `console` |

No staff route reaches customers, payments, ledger or AML directly: their
methods on `staff.localhost` are `NOT_FOUND`. `RevealCustomerPii` has no route
anywhere.

**gRPC-Web.** The console calls the staff API with gRPC-Web on the same
origin as its files (`https://staff.localhost:8443`), so no CORS is needed.
The route needs the `/api` prefix: Kong's router matches a gRPC-Web POST
(`application/grpc-web+proto`) against a `grpcs` route on the same path and
then refuses it, and the router has no look-ahead. The pre-function removes
the prefix (`kong.service.request.set_path`), and the `grpc-web` plugin
(`pass_stripped_path`) sends the rewritten path upstream as plain gRPC.
`grpc-web` is in `KONG_PLUGINS`.

**Error reasons over gRPC-Web.** A refusal from the staff API is always
*trailers-only* (grpc-go sends no headers before an error), and Kong passes
`grpc-status` and `grpc-message` to the browser as response headers
(HTTP/1.1 and HTTP/2, `content-length: 0`). Kong 3.9's plugin drops
`grpc-status-details-bin` from the trailer frame it writes when a response
has a body, so the staff API does not rely on the details reaching the
browser: it puts the ErrorInfo reason at the start of `grpc-message`
(`SAME_MAKER_AND_CHECKER: the approver made the request`, see
`docs/design/staff-api.md`, "Errors"), and the console reads it from there.
`make edge-check` checks that the message leads with the reason, over native
gRPC and over gRPC-Web. There is no Lua `body_filter` on the route (it was
removed by the architect's decision in #136). Kong also logs `output on closed stream` for each
trailers-only gRPC-Web answer over HTTP/2: the plugin appends its trailer
frame after the stream has ended. Harmless (the client already has the
status), but noisy.

**The OIDC callback** is `GET /?code=...&state=...` through Kong. Kong's
access log uses its own format (`KONG_NGINX_HTTP_LOG_FORMAT`, the path
without the query), as the console's nginx does, so the code is in no log;
the check proves it.

Plugins, in the order Kong runs them:

| Plugin | Customer routes | Staff routes |
|---|---|---|
| `pre-function` | header hygiene, below | same |
| `correlation-id` | `x-correlation-id`, a UUID Kong generates, echoed to the client | same |
| `jwt` | customer token: RS256, `exp` required, at most 15 minutes of life, `Authorization: Bearer` only (no query or cookie) | Keycloak token: RS256, `exp`, at most 10 minutes (the staff API then allows 5) |
| `key-auth` | `apikey` header only, removed before the backend | not used |
| `acl` | consumer must be in `api-client` | consumer must be in `staff` |
| `rate-limiting` | 60 per minute per consumer (partner-demo: 5) | 300 per minute (all staff share one consumer) |
| `request-size-limiting` | 64 KB, and nginx's `client_max_body_size 64k` before it | same |
| `grpc-web` | not used | the gRPC-Web route only: translates to gRPC |
| `post-function` | sets the identity headers, below | checks audience and that the token has some staff role, sets the identity headers |

## Consumer model

| Consumer | Credential | Group | What it is |
|---|---|---|---|
| `mobile-app` | API key (`.secrets/kong_key_mobile_app`) | `api-client` | an API client (app); its username is the client id the backends see |
| `partner-demo` | API key (`.secrets/kong_key_partner_demo`) | `api-client` | a second client with a 5/minute limit, to show limits are per consumer |
| `customer-idp` | JWT issuer `mizan-customer-idp-demo`, RS256 public key | none | the customer token issuer |
| `keycloak-staff` | JWT issuer `https://localhost:8543/realms/mizan-staff`, the realm's RS256 public key | `staff` | Keycloak |

A customer request needs both an API key (which app) and a customer token
(which customer). The jwt plugin finds the issuer by the token's `iss`, then
key-auth sets the consumer to the app; the acl plugin then requires an app.
The post-function also requires the token's `iss` to be the customer issuer,
because Kong's jwt plugin would otherwise accept a valid Keycloak token on a
customer route (the check proves it is refused). Neither issuer consumer has
an API key, and the `staff` group belongs only to Keycloak, so a customer token
on a staff route is refused by the acl.

Customer tokens: Mizan builds no customer identity service. A demo issuer key
(`.secrets/customer_idp_rsa.key`) signs them:

```bash
TOKEN=$(deploy/kong/customer-token.sh login-0001)        # 5 minutes
```

The token's `sub` is the person's **login subject**, not a customer id: the
person signs in before they have a customer record. Kong forwards it as
`customer:<sub>`; customers binds it to the customer created by the first
`CreateCustomer` under that token and is the only service that maps one to
the other. Payments (and any later backend) asks customers
(`ResolveCustomerActor`) which customer the subject is, and never reads the
actor as a customer id (issue #123, `docs/design/customers.md` "Customer
actors"). So a demo customer must onboard with the same subject they later
pay with; a subject that never onboarded gets `NOT_FOUND`.

## Header rules (the security crux)

Backends take the person from `x-mizan-actor` and, for payments, the API client
from `x-mizan-client-id`, because the caller's certificate says it may assert
them. Kong is the caller for customer and staff traffic, so Kong must never
pass on what a client wrote:

1. **Strip first.** Before authentication, the pre-function removes every
   request header named `x-mizan-*`, `x-consumer-*`, `x-credential-*`,
   `x-anonymous-*`, `x-authenticated-*` and `x-correlation-id`. A request with
   more than 100 headers is refused rather than partly checked.
2. **Set from what Kong verified.** After authentication, the post-function
   sets (replacing, never appending):

   | Header | Customer routes | Staff routes |
   |---|---|---|
   | `x-mizan-actor` | `customer:<sub of the customer token>` (the login subject, not a customer id) | `user:<sub of the Keycloak token>` (the Keycloak user id) |
   | `x-mizan-client-id` | the key-auth consumer (`mobile-app`) | the token's `azp` (the OIDC client) |

   The values must match the backends' patterns
   (`[A-Za-z0-9_.-]{1,64}`), or the request is refused with 401.
3. **Nothing else claims identity.** `x-mizan-service` is never set (the
   backend takes the service from Kong's certificate). The API key is not
   forwarded (`hide_credentials`). The `Authorization` token is forwarded
   (the jwt plugin leaves it in place), and the backend verifies the person
   again as ADR-007 asks: the staff API on the staff plane, customers and
   payments on the customer plane, including the audience Kong cannot check
   (below).
4. Kong also sends its own `x-consumer-id`, `x-consumer-username` and
   `x-credential-identifier`, and the usual `x-forwarded-*`. Backends must not
   use them for identity; only `x-mizan-*` counts.

On the staff plane the post-function also requires `typ` = `Bearer`, the
audience `mizan-staff-api`, and at least one staff realm role (`analyst`,
`compliance-officer`, `operations`, `supervisor`); none is
`PERMISSION_DENIED`. Which role may call which RPC is the staff API's
decision (its role table), and the services still decide the rest (for
example, a dismissal needs a second person). The staff API verifies the
token again itself and refuses an `x-mizan-actor` that is not
`user:<token sub>`; it forwards neither the token nor Kong's
`x-mizan-client-id` to the services, only the actor and Kong's correlation
id.

## The customer token, checked twice

Kong is not the only check on the customer plane. Before phase 10 customers
and payments believed `x-mizan-actor: customer:<sub>` from whoever held a
client certificate the policy allowed: anything that obtained Kong's
`onboarding` or `api` certificate, the harness's `prove` one, or the
`payments` one could act as any customer. Now no certificate asserts a
customer actor on its word. Both services verify the customer's token
themselves (`internal/platform/usertoken`):

- **Kong** verifies the signature (pinned key), the issuer (`iss`) and the
  expiry (`exp`, at most 15 minutes ahead). Its jwt plugin cannot check
  `aud`.
- **customers and payments** verify all of that again and also the audience:
  RS256 only, signed by the pinned key, `iss` = `CUSTOMER_TOKEN_ISSUER`,
  `aud` contains `CUSTOMER_TOKEN_AUDIENCE`, not expired (30 s leeway), `iat`
  present and `exp - iat` at most 15 minutes.

| Caller certificate | Service | What is required |
|---|---|---|
| `onboarding` | customers | every call: a valid customer token in `authorization: Bearer`, and `x-mizan-actor` exactly `customer:<its sub>` |
| `api` | payments | the same |
| any other (`payments`, `prove`, `staffapi`, `console`, `aml`, `recon`, `eod`...) | either | a `customer:<sub>` actor only with a valid customer token whose `sub` matches; `user:` and `system:` actors need no token |

Payments forwards the token of the customer request it serves to customers
with the customer actor (`internal/payments/customersclient`). Work with no
live request (recovery, rail callbacks and returns) runs as `system:` actors
and sends no token.

Refusals are `UNAUTHENTICATED` with ErrorInfo reason `IDENTITY_MISSING`, the
services' existing reason for an identity they cannot accept, decided before
any handler reads or writes. The message gives the reason in a word or two
(`expired`, `signature`, `issuer`, `audience`, `actor does not match the
token`), never a claim value. Through Kong a customer sees them only for a
token Kong accepts but the services do not: one without the right `aud`.

Configuration (both services; `compose.yaml` sets the first three):

| Variable | Value |
|---|---|
| `CUSTOMER_TOKEN_ISSUER` | `mizan-customer-idp-demo` (required under mutual TLS) |
| `CUSTOMER_TOKEN_AUDIENCE` | `mizan-customer-api` (required under mutual TLS); every customer token must carry it |
| `CUSTOMER_TOKEN_KEY_FILE` | `/run/secrets/customer_idp_rsa_pub`, from `.secrets/customer_idp_rsa.pub`, the file Kong pins (required under mutual TLS) |
| `CUSTOMER_TOKEN_MAX_LIFETIME` | optional, default and ceiling 15m (Kong's `maximum_expiration`) |

Every minter sets the audience: `deploy/kong/customer-token.sh`, the edge
check, the smoke and demo (`deploy/smoke/edge.go`) and the proof harness.

The services refuse to start without the issuer, audience and key under
mutual TLS (fail closed), rather than start and log a warning: a deployment
that forgets them would otherwise run with the old trust. The cost is that
every environment must provision the customer issuer's public key to
customers and payments as well as to Kong, and a key rotation now changes
three places (no JWKS fetch, as for staff).

The key is pinned, not fetched. A token Kong accepts but the services refuse
is a configuration mismatch (different key file, issuer or audience): calls
through Kong then fail with `UNAUTHENTICATED` from the service.

The ledger is not part of this: it takes the actor payments sends on the
`payments` certificate's authority, after payments verified the token.

Responses carry no `Server`, `Via` or `X-Kong-*` header. Kong's own errors are
generic (`Unauthorized`, `Unavailable`, "The upstream server is timing out",
nginx's plain 413 page) and name no host, address or software version.
Backends' own gRPC errors pass through unchanged.

## Keycloak realm `mizan-staff`

| Setting | Value |
|---|---|
| Roles | `analyst`, `compliance-officer`, `operations`, `supervisor` |
| Users | `analyst1`, `compliance1`, `ops1`, `supervisor1`, one role each (no one holds two, for separation of duties); fixed ids `0198b000-0000-7000-8000-00000000000{1..4}`, so the actor is stable across restarts |
| Passwords | generated by `make secrets` (`.secrets/keycloak_<user>_password`), policy: 14 characters minimum, not the username |
| MFA | TOTP required: each demo user has an imported TOTP credential (seed in `.secrets/keycloak_<user>_totp`; add it to an authenticator app as the raw secret, SHA-1, 6 digits, 30 s). Keycloak asks for the code in the browser login and in the password grant. "Configure OTP" is a default required action, so any user added later must enrol at first login. |
| Tokens | access token 5 minutes, SSO idle 15 minutes, SSO max 8 hours, refresh tokens single use, offline sessions effectively off, codes 60 s |
| Login | brute-force protection (5 failures), no registration, no password reset, no "remember me", HTTPS required |
| Signing key | RS256, a 2048-bit key generated by `make secrets` (`.secrets/keycloak_realm_rsa.key`) and imported with the realm, so Kong can pin its public key. `make edge-check` compares it with the key Keycloak publishes in its JWKS. |
| Admin | none: there is no master-realm admin user. Change the realm JSON and restart. |

Clients:

| Client | Kind | For |
|---|---|---|
| `mizan-console` | public, authorization code with PKCE (S256); redirect, web origin and post-logout redirect exactly `https://staff.localhost:8443/` (no wildcard) | the operations console (P6.4) |
| `mizan-staff-api` | bearer-only; the audience of staff tokens | the staff API (P6.3) |
| `mizan-edge-check` | confidential, password grant only, secret in `.secrets/` | `make edge-check` only. A real deployment would not have it. |

Both `mizan-console` and `mizan-edge-check` add the `mizan-staff-api` audience
to their access tokens.

A staff token from the command line (the check does the same):

```bash
TOTP=...   # the current code for compliance1's seed
curl -s --cacert .certs/ca.crt https://localhost:8543/realms/mizan-staff/protocol/openid-connect/token \
  -d grant_type=password -d client_id=mizan-edge-check \
  --data-urlencode client_secret="$(cat .secrets/keycloak_edge_check_secret)" \
  -d username=compliance1 --data-urlencode password="$(cat .secrets/keycloak_compliance1_password)" \
  -d totp="$TOTP"
```

Kong validates staff tokens without calling Keycloak: the jwt plugin (Kong OSS
has no OIDC plugin and does not fetch a JWKS) checks the signature against the
pinned public key and the issuer `https://localhost:8543/realms/mizan-staff`
(`KC_HOSTNAME`; set `KEYCLOAK_PORT` for both or neither). Rotating the realm
key means a new key in `.secrets/`, `make edge-up`, and Kong and Keycloak
restart together.

## make edge-check

`deploy/kong/check.sh`. Requests are HTTP/2 gRPC (and gRPC-Web, and plain
HTTPS for the console's files) from `curl` on the host to 127.0.0.1:8443, so
they take the path a client takes. The backends are stood in for by
`deploy/kong/echo`, a small gRPC server built from this repo and run on the
compose network under the names `customers` and `payments`, so Kong (customer
plane) and the real staff API (staff plane) reach it through their real
configuration. So the real customers and payments must not be running (the
check refuses to start if they are): after `make up`, run
`docker compose --profile core stop customers payments && make edge-up`
(Kong caches the addresses it resolved, so it is recreated) before
`make edge-check`. It uses the services' own mTLS
server configuration (`internal/platform/mtls`: TLS 1.3, client certificate
required) and answers every method with the client certificate it saw and
every header it received. That is the only way to prove what an upstream
receives; the real services do not echo headers. It is a test fixture and
never runs in the stack. The check removes it when it ends.

What it proves:

- Upstream: with no backend, Kong's error names nothing internal; a backend
  with a CA-signed certificate for the wrong name is refused before any
  request reaches it.
- Customer plane: no credentials, token without key, key without token, wrong
  key, a token signed by another key, an expired token, a token living longer
  than 15 minutes, an `alg: none` token, and a genuine staff token are all
  refused; staff-only RPCs have no route.
- Header hygiene: a request carrying two `x-mizan-actor` values, a forged
  `x-mizan-client-id`, `x-mizan-service`, `x-consumer-username` and
  `x-correlation-id` reaches the backend with exactly one actor from the
  token, the consumer as client id, no `x-mizan-service`, Kong's own
  correlation id, no API key, and Kong's onboarding (customers) or api
  (payments) certificate. No `Server`/`Via`/`X-Kong-*` header comes back.
- Limits: a 100 KB request gets 413; partner-demo is cut off after 5 calls a
  minute while mobile-app is not.
- Staff plane: Keycloak's JWKS key equals the key Kong and the staff API pin;
  a password without TOTP is refused by Keycloak; a password-and-TOTP token
  lives 300 s. The customers and payments staff RPCs have no route on the
  staff host any more. A compliance officer's call reaches the staff API
  (its audit line: actor from the token, the role that granted it, Kong's
  correlation id, no token), and the staff API calls customers with its own
  `staffapi` certificate and the actor `user:<Keycloak id>`, overriding a
  spoofed actor and client id. The staff API's role table decides: an analyst
  is refused ApproveCustomerChange (supervisor only) before any backend call,
  operations is refused the sanctions queue. A backend's refusal comes back
  with its `ErrorInfo` reason leading `grpc-message`. Refused at Kong: no token, a customer token
  (with or without an API key), an expired token, a token signed by another
  key with the right issuer, a token for another audience, a token living an
  hour, a realm token with no staff role; refused by the staff API: a token
  living 8 minutes (Kong allows 10). Straight to the staff API on the compose
  network: another service's certificate is refused, and no certificate fails
  the handshake.
- gRPC-Web (`/api`): a call works over HTTP/1.1 and HTTP/2; a backend's
  refusal and its reason reach the client; the staff API's own refusal too;
  a customer token is refused; `/api` reaches no other service.
- Console files: `/` carries the console's CSP (Trusted Types) and no
  `Server`/`Via`/`X-Kong-*`; the five files load; anything else, a POST, and
  the customer host get 404; an OIDC callback's `code` is in neither Kong's
  nor the console's log.

## The console against the real stack

`make console-e2e` (#53) runs two Playwright tests of the console against
the real stack: Kong, Keycloak's own login pages, the staff API, customers,
payments, the ledger and the AML service, with no mock server
(`console/test/stack/`). One follows a customer change from maker to checker
(`main-path.spec.ts`), the other a suspicious transaction report from alert
to export (`str.spec.ts`). It needs only Docker and leaves nothing running:

1. `make up` as compose project `mizane2e`, with
   `console/test/stack/compose.yaml` layered on through `COMPOSE_FILE`: its
   own image names (`mizane2e/*:dev`, so `mizan/*:dev` is never retagged),
   no published port for Postgres, OpenBao, Kong or Keycloak, and the other
   host ports moved (health 18080-18189, the ledger's gRPC 19090, Kafka
   19093), so they do not clash with a `make up` stack's.
2. `make smoke` on that network (`make smoke` now joins
   `${COMPOSE_PROJECT_NAME:-mizan}_default`); the first customer it creates
   (KYC verified, funded, an internal transfer and an outbound payment) is
   the one `main-path.spec.ts` looks up. The structuring alert smoke causes
   (transfers, payments' outbox, Kafka, the AML rules) is the one
   `str.spec.ts` works; run.sh takes its id from smoke's output.
3. Two settings `make up` alone does not have, without which nobody can
   approve or export a report: `compliance1` is inserted into
   `aml.compliance_officers` as `mizan_aml_owner` (the operator's step in
   `docs/design/aml.md`, "Who may approve"), and the overlay gives the AML
   service a made-up reporting entity id (`GOAML_RENTITY_ID=1001`).
4. The specs in the pinned Playwright image on the compose network. Inside
   that container 127.0.0.1:8443 is forwarded to `kong:8443` and
   127.0.0.1:8543 to `keycloak:8443`, so the browser sees the same URLs as
   on a laptop and the console image's `config.json` and CSP are used
   unchanged. Chromium trusts only the local CA's, Kong's and Keycloak's
   keys (`--ignore-certificate-errors-spki-list`), not every certificate.
   Only the four users' password and TOTP files from `.secrets/` are
   mounted.
5. `down -v` for the project, pass or fail (`KEEP=1` keeps the stack).

People sign in through Keycloak's form: password, then a TOTP code computed
from the seed. Keycloak refuses a code used twice, so someone who signs in
again waits for the next 30-second step.

The maker-checker test:

- `ops1` (maker) looks up the customer and requests a single-payment limit
  override; the request shows as pending, "you", with no Approve button, and
  the limit is unchanged.
- `analyst1` has no approvals queue, finds the customer (masked profile,
  the AED account, KYC verified), is offered neither the change requests nor
  the maker form, and lists the customer's payments (the internal transfer
  and the outbound payment). The approve call is then sent anyway from the
  same page with the analyst's own token: Kong passes it and the staff API's
  role table refuses it (`grpc-status` 7, `permission denied`).
- `supervisor1` (checker) sees the request still pending, made by `ops1`'s
  actor, approves it, finds it under "approved", and the customer's limits
  show 1,234.00 AED overridden.

The suspicious transaction report test:

- `ops1` has no AML screens in the menu or by address, and `ListAlerts` and
  `GetAlert` sent anyway with its own token are refused (`grpc-status` 7).
- `analyst1` opens the alert from the queue, sees its evidence and the triage
  worker's draft as text (the fake model's, the stack's default), assigns the
  alert, escalates it and drafts the report. The analyst is offered Withdraw
  but not Approve, Reject or Export; `ApproveStr` and `ExportStr` sent anyway
  with the drafter's own token are refused by the staff API's role table.
- `compliance1` finds the report still a draft, with the same narrative and
  evidence, approves it and exports it. The downloaded file is well-formed
  XML, its SHA-256 is the one the AML service recorded, and its reference,
  reason, indicator, transactions and client number are this report's.
- After a page reload and a new token, the report is still "exported" with
  that one export recorded.

In both, no CSP or Trusted Types violation and no page error on the way; each
person signs out through Keycloak.

Earlier, for #136, a one-off script did a similar run from the Docker host's
network with `ignoreHTTPSErrors`; it found that sign-out needed
`form-action 'self' https://localhost:8543` in the console's CSP (Keycloak
answers the logout POST with a redirect, and Chromium applies `form-action`
to it).

Not covered by `make console-e2e`: rejecting or withdrawing a report, closing
an alert, the screening queue, and the AML service's own refusals
(`SEPARATION_OF_DUTIES`, `NOT_COMPLIANCE_OFFICER`). The analyst's approval is
refused by the role table before it reaches the AML service, and the realm has
only one compliance officer, so no one there both drafts and may approve; the
AML integration tests and `make prove` cover those refusals. The file is
checked for form and content, not against the goAML schema, and it is not
filed anywhere.

## Demo-grade, on purpose

- The customer token issuer is a key in `.secrets/`; a bank has a customer
  identity service with device binding and step-up.
- Keycloak runs on an H2 file database in a tmpfs, reimported at every start,
  with no admin user, and TLS from the local development CA. Production would use
  Postgres, a cluster, an admin path and an HSM-held realm key.
- The `mizan-edge-check` client allows the password grant (with TOTP) for the
  check; staff sign in through the console's browser flow.
- Rate limits are in-process (`policy: local`), one Kong node; staff share one
  bucket.
- One listener serves both planes on the laptop. Staff traffic would come
  through a separate, internal gateway.
- Kong reaches the console's static server over plain HTTP on the compose
  network (public files, no tokens). Say if TLS is wanted for consistency.
- Kong pins Keycloak's public key instead of fetching the JWKS.
- The customer-plane backends (customers, payments) and the staff API verify
  the forwarded token themselves against a pinned key (no JWKS). Payments
  forwards the customer's token to customers; the ledger takes the actor
  from the calling service's certificate. Customers scopes a `customer:<sub>`
  actor to the customer bound to `sub`, and payments resolves the subject
  through customers before its own checks (issue #123).
