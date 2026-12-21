# Runbook: the edge (Kong and Keycloak) in the local stack

How to run the API gateway (Kong) and the staff identity provider (Keycloak),
what each route accepts, how identity reaches the backends, and how to check
it. Everything here is for a developer laptop. It is not a deployment guide.
Tasks P6.1 (#49) and P6.2 (#50).

## What runs

| Container  | What | Host port (127.0.0.1 only) | Memory limit | Measured |
|------------|------|----------------------------|--------------|----------|
| `kong`     | `kong:3.9.5` (pinned by digest), DB-less, one nginx worker | 8443 (gRPC over TLS 1.3) | 384 MB | 107 MiB steady, 132 MiB peak |
| `keycloak` | `quay.io/keycloak/keycloak:26.8.3` (pinned by digest), production mode (`start --optimized`), image built by `deploy/keycloak/Dockerfile` | 8543 (HTTPS, TLS 1.3) | 1 GB | 575 MiB steady, 592 MiB peak |

Both are in the `edge` compose profile, not `core`. `make edge-up` starts them,
`make down` stops them. Neither needs the core stack.

Memory, measured on a 7.6 GiB Docker VM shared with about 30 other containers
(`docker stats` and the container's cgroup `memory.peak` after `make
edge-check`). Keycloak was OOM-killed at start under a 768 MB limit; with the
heap capped (`-Xmx320m`, metaspace 192 MB, code cache 96 MB, direct memory 64
MB) it peaks near 600 MiB, so the limit is 1 GB. Kong with the default worker
count (one per CPU) used almost 1 GB; one worker uses about 110 MiB.

Hardening, as for the other services: read-only root file system (writable
tmpfs only for `/tmp`, Kong's nginx prefix, Keycloak's data), `cap_drop: ALL`,
`no-new-privileges`, the images' non-root users, ports on 127.0.0.1 only, keys
and passwords in files under `.secrets/` and `.certs/`, never in the
environment or the repo.

## Starting and checking

```bash
make secrets certs   # once: keys, passwords, TOTP seeds, certificates (git-ignored)
make edge-up         # renders the config, builds Keycloak, starts both
make edge-check      # 42 checks, below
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
| `customers-as-console` | `customers:9090` | `console` | screening decisions are the console's alone |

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

Backends are found by compose service name. Only the customers service exists
in compose so far and payments is not merged; `make edge-check` stands in for
both (below).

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
| `staff-read` | `staff.localhost` | `CustomerService/` GetCustomer, GetKycStatus, GetCustomerLimits, ListScreeningCases | Keycloak token, any staff role | `console` |
| `staff-screening-resolve` | `staff.localhost` | `CustomerService/ResolveScreeningMatch` | Keycloak token, `compliance-officer` | `console` |
| `staff-screening-approve` | `staff.localhost` | `CustomerService/ApproveScreeningDismissal` | Keycloak token, `compliance-officer` or `supervisor` | `console` |

`RevealCustomerPii` has no route: it stays the console backend's (P6.3), with a
purpose and a case reference.

Plugins, in the order Kong runs them:

| Plugin | Customer routes | Staff routes |
|---|---|---|
| `pre-function` | header hygiene, below | same |
| `correlation-id` | `x-correlation-id`, a UUID Kong generates, echoed to the client | same |
| `jwt` | customer token: RS256, `exp` required, at most 15 minutes of life, `Authorization: Bearer` only (no query or cookie) | Keycloak token: RS256, `exp`, at most 10 minutes |
| `key-auth` | `apikey` header only, removed before the backend | not used |
| `acl` | consumer must be in `api-client` | consumer must be in `staff` |
| `rate-limiting` | 60 per minute per consumer (partner-demo: 5) | 300 per minute (all staff share one consumer) |
| `request-size-limiting` | 64 KB, and nginx's `client_max_body_size 64k` before it | same |
| `post-function` | sets the identity headers, below | checks audience and role, sets the identity headers |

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
   forwarded (`hide_credentials`). The `Authorization` token is forwarded, so a
   backend can verify the person again as ADR-007 asks; none does yet.
4. Kong also sends its own `x-consumer-id`, `x-consumer-username` and
   `x-credential-identifier`, and the usual `x-forwarded-*`. Backends must not
   use them for identity; only `x-mizan-*` counts.

On the staff plane the post-function also requires `typ` = `Bearer`, the
audience `mizan-staff-api`, and one of the route's realm roles; a missing role
is `PERMISSION_DENIED`. These are coarse, per-route roles. The backend still
decides the rest (for example, a dismissal needs a second person).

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
| `mizan-console` | public, authorization code with PKCE (S256), redirect `http://localhost:5173/*` | the operations console (P6.4) |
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

`deploy/kong/check.sh`. Requests are HTTP/2 gRPC from `curl` on the host to
127.0.0.1:8443, so they take the path a client takes. The backends are stood in
for by `deploy/kong/echo`, a small gRPC server built from this repo and run on
the compose network under the names `customers` and `payments`, so Kong
reaches it through its real configuration. It uses the services' own mTLS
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
- Staff plane: Keycloak's JWKS key equals the key Kong pins; a password without
  TOTP is refused by Keycloak; a password-and-TOTP token lives 300 s; it is
  accepted on a staff route with the actor `user:<Keycloak id>` and Kong's
  console certificate, overriding a spoofed actor; an analyst is refused a
  compliance decision (`PERMISSION_DENIED`) but may read; no token, a customer
  token, an expired token, a token signed by another key with the right
  issuer, a token for another audience, and a token living an hour are all
  refused.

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
- Kong pins Keycloak's public key instead of fetching the JWKS.
- Backends do not yet verify the forwarded token themselves. Customers scopes a
  `customer:<sub>` actor to the customer bound to `sub`, and payments resolves
  the subject through customers before its own checks (issue #123).
